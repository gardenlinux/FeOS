#!/usr/bin/env python3
"""Prints the tables of runs of hack/loadgen/run.sh: per run, then pooled per
series when there are several. A directory is a run (it holds meta.json) or
holds runs, at any depth.

usage: analyze.py <run-or-dir>... [--timeline] [--json FILE]

Per run: create until Ready by rate step (ms; median, p95, p99, max, with
n), the step's throughput and backlog, the controller's queue depth and its
slope; the population's delete until gone and the creates sent meanwhile;
the churn's throughput; the controller's worker (reconciles a second,
reconcile time, the share of the time its one worker was busy, queue wait)
and the CPU of the controller, the API server, etcd and the fake nodes;
the worker's time per placement by the sandboxes in the cluster, from the
controller's log; --timeline adds the queue over time. A create counts as
Ready only up to 5 minutes (HORIZON) after the load's end. --json writes the numbers compare.py
reads.
"""
import csv, json, math, os, statistics as st, sys


def pct(xs, p):
    xs = sorted(xs)
    if not xs:
        return float('nan')
    k = (len(xs) - 1) * p
    lo, hi = math.floor(k), math.ceil(k)
    return xs[lo] + (xs[hi] - xs[lo]) * (k - lo)


def dist(xs):
    """n, median, p95, p99, max of a list, or None."""
    if not xs:
        return None
    return {'n': len(xs), 'median': st.median(xs), 'p95': pct(xs, .95), 'p99': pct(xs, .99), 'max': max(xs),
            'mean': st.mean(xs)}


def fmt(v, nd=0):
    if v is None or (isinstance(v, float) and math.isnan(v)):
        return '-'
    return f'{v:.{nd}f}'


def find_runs(paths):
    out = []
    for p in paths:
        if os.path.isfile(os.path.join(p, 'meta.json')):
            out.append(p)
            continue
        for d, subdirs, files in sorted(os.walk(p)):
            subdirs.sort()
            if 'meta.json' in files:
                out.append(d)
    return out


class Run:
    def __init__(self, d):
        self.dir = d
        self.meta = json.load(open(os.path.join(d, 'meta.json')))
        self.series = self.meta.get('series') or os.path.basename(d)
        self.rows = []
        with open(os.path.join(d, 'sandboxes.csv')) as f:
            for r in csv.DictReader(f):
                for k in ('create_sent', 'create_done', 'ready', 'paused', 'delete_sent', 'delete_done', 'gone'):
                    r[k] = int(r[k]) if r[k] else None
                r['step'] = int(r['step'])
                r['rate'] = float(r['rate'])
                self.rows.append(r)
        self.samples = []
        with open(os.path.join(d, 'metrics.jsonl')) as f:
            for line in f:
                if line.strip():
                    self.samples.append(json.loads(line))
        # The controller's placements, from its log: when each sandbox was
        # placed on a node.
        self.placed = []
        log = os.path.join(d, 'controller.log')
        if os.path.exists(log):
            for line in open(log, errors='replace'):
                if '"msg":"sandbox placed"' not in line:
                    continue
                try:
                    self.placed.append(parse_time(json.loads(line)['time']))
                except (ValueError, KeyError):
                    pass
            self.placed.sort()
        self.commit = ''
        if os.path.exists(os.path.join(d, 'commit')):
            self.commit = open(os.path.join(d, 'commit')).readline().strip()[:10]
        self.ctrl_args = ''
        if os.path.exists(os.path.join(d, 'ctrl-args')):
            self.ctrl_args = open(os.path.join(d, 'ctrl-args')).read().strip()
        T = self.meta['t']
        self.t0 = T.get('load_start', T['start'])
        self.end = T['end']
        self.load_end = T.get('load_end', self.end)
        self.load = [r for r in self.rows if r['kind'] == 'load']
        # Runs wait for the load to settle as long as their series says; a
        # create Ready later than HORIZON after the load's end counts as never
        # Ready, so runs that waited longer compare with the others.
        for r in self.load:
            if r['ready'] and r['ready'] > self.load_end + HORIZON * 10 ** 9:
                r['ready'] = None
        self.pop = [r for r in self.rows if r['kind'] == 'pop']
        self.out = {}  # the numbers compare.py reads: name -> list of values, or a number

    # -- the samples --

    def sample_at(self, t):
        best = None
        for s in self.samples:
            if best is None or abs(s['t'] - t) < abs(best['t'] - t):
                best = s
        return best

    def window(self, a, b):
        """The first and last sample in [a, b] with metrics."""
        xs = [s for s in self.samples if a <= s['t'] <= b + 1.5e9 and 'm' in s]
        if len(xs) < 2:
            return None, None
        return xs[0], xs[-1]

    def m(self, s, k):
        return s.get('m', {}).get(k, 0.0)

    def slope(self, a, b, f):
        """Least squares slope of f(sample) per second over [a, b]."""
        pts = [((s['t'] - a) / 1e9, f(s)) for s in self.samples if a <= s['t'] <= b and 'm' in s]
        if len(pts) < 3:
            return float('nan')
        mx = st.mean(p[0] for p in pts)
        my = st.mean(p[1] for p in pts)
        den = sum((p[0] - mx) ** 2 for p in pts)
        return sum((p[0] - mx) * (p[1] - my) for p in pts) / den if den else float('nan')


# How long after the load's end a create may become Ready and count, s.
HORIZON = 300


def parse_time(s):
    """An RFC 3339 time with up to nanoseconds as unix ns."""
    import datetime
    s = s.replace('Z', '+00:00')
    main, _, rest = s.partition('.')
    frac, tz = rest, ''
    for sign in '+-':
        if sign in rest:
            frac, tz = rest.split(sign, 1)
            tz = sign + tz
            break
    t = datetime.datetime.fromisoformat(main + tz)
    return int(t.timestamp()) * 10 ** 9 + int((frac + '000000000')[:9]) if frac else int(t.timestamp()) * 10 ** 9


def in_cluster(R, t):
    """Sandboxes that exist at t, by the generator's rows."""
    return sum(1 for r in R.rows if r['create_sent'] and r['create_sent'] <= t and not (r['gone'] and r['gone'] <= t))


def placement_curve(R):
    """The worker's time per placement against the sandboxes in the
    cluster, over 10 s intervals with placements."""
    xs = [s for s in R.samples if 'm' in s]
    if len(R.placed) < 20 or len(xs) < 12:
        return
    bins = {}
    for a, b in zip(xs[::10], xs[10::10]):
        n = sum(1 for t in R.placed if a['t'] < t <= b['t'])
        if n < 3:
            continue
        work = (R.m(b, 'workqueue_work_duration_seconds_sum') + R.m(b, 'workqueue_unfinished_work_seconds')
                - R.m(a, 'workqueue_work_duration_seconds_sum') - R.m(a, 'workqueue_unfinished_work_seconds'))
        busy = work / ((b['t'] - a['t']) / 1e9)
        if busy < 0.9:
            continue  # the worker had time to spare: not its ceiling
        if any(r['delete_sent'] and r['delete_sent'] <= b['t'] and not (r['gone'] and r['gone'] <= a['t']) for r in R.rows):
            continue  # a delete held the worker: not the placements' cost
        k = in_cluster(R, b['t']) // 500 * 500
        bins.setdefault(k, []).append((n / ((b['t'] - a['t']) / 1e9), work / n * 1000))
    if not bins:
        return
    rows = [[f'{k}-{k + 499}', str(len(v)), fmt(st.median(x[0] for x in v), 1), fmt(st.median(x[1] for x in v))]
            for k, v in sorted(bins.items())]
    print('Placements while the worker was busy (10 s intervals with it busy 90 % or more and no delete under way), by the sandboxes in the cluster: '
          'placements a second, and the worker\'s time per placement (ms, every pass of the interval, looks included), '
          'medians over the intervals:\n')
    table(['sandboxes in the cluster', 'intervals', 'placed/s', 'worker ms per placement'], rows)
    for k, v in bins.items():
        R.out[f'placement_ms@{k}'] = st.median(x[1] for x in v)


def hist_quantile(b0, b1, q):
    """A quantile from the delta of two cumulative histograms {le: count}."""
    if not b1:
        return float('nan')
    b0 = b0 or {}
    les = sorted(((float('inf') if k == '+Inf' else float(k)), k) for k in b1)
    counts = [(le, b1[k] - b0.get(k, 0)) for le, k in les]
    total = counts[-1][1] if counts else 0
    if total <= 0:
        return float('nan')
    rank = q * total
    prev_le, prev_c = 0.0, 0.0
    for le, c in counts:
        if c >= rank:
            if math.isinf(le):
                return prev_le
            if c == prev_c:
                return le
            return prev_le + (le - prev_le) * (rank - prev_c) / (c - prev_c)
        prev_le, prev_c = le, c
    return prev_le


def ms(a, b):
    return (b - a) / 1e6


def table(header, rows):
    print('| ' + ' | '.join(header) + ' |')
    print('|' + '|'.join('---' if i == 0 else '---:' for i in range(len(header))) + '|')
    for r in rows:
        print('| ' + ' | '.join(r) + ' |')
    print()


def dist_cells(dd, nd=0, scale=1.0):
    if not dd:
        return ['0', '-', '-', '-', '-']
    return [str(dd['n'])] + [fmt(dd[k] / scale, nd) for k in ('median', 'p95', 'p99', 'max')]


def analyze(R, timeline=False):
    M = R.meta
    T = M['t']
    print(f"## {R.series}: {R.dir}\n")
    dur = (R.load_end - R.t0) / 1e9
    print(f"commit {R.commit or '?'}{', controller ' + R.ctrl_args if R.ctrl_args else ''}; "
          f"load {dur:.0f} s; {len(R.load)} creates in the load, {len(R.pop)} in the population; "
          f"notes: {'; '.join(M.get('notes') or []) or 'none'}\n")

    # The population's bring-up: itself a series of creates at a rate.
    if R.pop:
        target = 'paused' if M.get('popPhase') == 'Paused' else 'ready'
        c2t = [ms(r['create_sent'], r[target]) for r in R.pop if r['create_sent'] and r[target]]
        held = (T.get('pop_held', 0) - T.get('pop_start', 0)) / 1e9
        print(f"Population: {len(R.pop)} at {M.get('popRate')}/s, all {M.get('popPhase')} {held:.1f} s after the first create.\n")
        table(['Population, ms', 'n', 'median', 'p95', 'p99', 'max'],
              [[f'create until {"Paused" if target == "paused" else "Ready"}'] + dist_cells(dist(c2t))])
        R.out['pop_create_to_' + target] = c2t
        R.out['pop_held_s'] = held

    # The population alone: what holding it costs the controller.
    if 'quiet_start' in T:
        q0, q1 = R.window(T['quiet_start'], T['quiet_end'] - 1.5e9)
        if q0:
            dt = (q1['t'] - q0['t']) / 1e9
            d = lambda k: R.m(q1, k) - R.m(q0, k)
            rc = d('controller_runtime_reconcile_time_seconds_count')
            busy = (d('workqueue_work_duration_seconds_sum') + d('workqueue_unfinished_work_seconds')) / dt
            cpu = ((q1.get('procs', {}).get('controller', {}).get('cpu', 0) - q0.get('procs', {}).get('controller', {}).get('cpu', 0)) / dt
                   if 'controller' in q1.get('procs', {}) else d('process_cpu_seconds_total') / dt)
            mean = d('controller_runtime_reconcile_time_seconds_sum') / rc * 1000 if rc else float('nan')
            print(f"The population alone, {dt:.0f} s quiet before the load: {rc / dt:.1f} reconciles a second "
                  f"(a look at each running sandbox every 15 s is {len(R.pop) / 15:.1f}), {mean:.2f} ms each, "
                  f"the worker busy {busy:.2f}, the controller {cpu:.2f} cores.\n")
            R.out.update({'quiet_reconciles_per_s': rc / dt, 'quiet_reconcile_mean_ms': mean, 'quiet_worker_busy': busy,
                          'quiet_ctrl_cpu': cpu})

    # The load's creates, by step.
    if R.load and M.get('steps'):
        rows = []
        for k, s in enumerate(M['steps']):
            rs = [r for r in R.load if r['step'] == k]
            c2r = [ms(r['create_sent'], r['ready']) for r in rs if r['create_sent'] and r['ready']]
            a, b = s['start'], s['end']
            readies = sum(1 for r in R.load if r['ready'] and a <= r['ready'] < b)
            sent_by = sum(1 for r in R.load if r['create_sent'] and r['create_sent'] <= b)
            ready_by = sum(1 for r in R.load if r['ready'] and r['ready'] <= b)
            se = R.sample_at(b)
            depth_end = R.m(se, 'workqueue_depth') if se else float('nan')
            slope = R.slope(a, b, lambda x: R.m(x, 'workqueue_depth'))
            notready = sum(1 for r in rs if not r['ready'])
            rows.append([fmt(s['rate'], 1), str(s['sent'])] + dist_cells(dist(c2r))[1:] +
                        [str(notready), fmt(readies / ((b - a) / 1e9), 1), str(sent_by - ready_by),
                         fmt(depth_end), fmt(slope, 2)])
            R.out[f'create_to_ready@{s["rate"]:g}'] = c2r
            R.out[f'ready_per_s@{s["rate"]:g}'] = readies / ((b - a) / 1e9)
            R.out[f'backlog_end@{s["rate"]:g}'] = sent_by - ready_by
            R.out[f'depth_slope@{s["rate"]:g}'] = slope
        print('Creates of the load by step: create until Ready (ms) of the creates sent in the step; '
              'Ready a second during the step; backlog (sent, not Ready) and queue depth at its end; '
              'the depth\'s slope over the step (items a second).\n')
        table(['rate/s', 'sent', 'median', 'p95', 'p99', 'max', 'never Ready', 'Ready/s', 'backlog at end',
               'depth at end', 'depth slope/s'], rows)
        allc = [ms(r['create_sent'], r['ready']) for r in R.load if r['create_sent'] and r['ready']]
        R.out['create_to_ready'] = allc

    # A population deleted at once, and the creates meanwhile.
    if M.get('popDelete') and R.pop:
        gone = [r['gone'] for r in R.pop if r['gone']]
        dsent = [r['delete_sent'] for r in R.pop if r['delete_sent']]
        last = max(gone) if len(gone) == len(R.pop) else None
        d2g = [(r['gone'] - r['delete_sent']) / 1e9 for r in R.pop if r['gone'] and r['delete_sent']]
        span = (last - min(dsent)) / 1e9 if last and dsent else float('nan')
        print(f"Population deleted at once: {len(gone)} of {len(R.pop)} gone; the last {fmt(span, 1)} s after the deletes were sent.\n")
        table(['Delete until gone, s', 'n', 'median', 'p95', 'p99', 'max'], [['population'] + dist_cells(dist(d2g), 1)])
        R.out['pop_delete_span_s'] = span
        R.out['pop_delete_to_gone_s'] = d2g
        cut = last or R.end
        during = [ms(r['create_sent'], r['ready']) for r in R.load if r['create_sent'] and r['ready'] and r['create_sent'] < cut]
        after = [ms(r['create_sent'], r['ready']) for r in R.load if r['create_sent'] and r['ready'] and r['create_sent'] >= cut]
        never = sum(1 for r in R.load if r['create_sent'] and not r['ready'])
        table(['Creates, create until Ready (ms)', 'n', 'median', 'p95', 'p99', 'max'],
              [['sent while the population was deleted'] + dist_cells(dist(during)),
               ['sent after the last was gone'] + dist_cells(dist(after))])
        if never:
            print(f'{never} creates never Ready.\n')
        R.out['create_to_ready_during_deletes'] = during

    # Deletes of the load (churn).
    dl = [r for r in R.load if r['delete_sent']]
    if dl:
        d2g = [(r['gone'] - r['delete_sent']) / 1e9 for r in dl if r['gone']]
        a, b = R.t0, R.load_end
        secs = (b - a) / 1e9
        gone_in = sum(1 for r in R.load if r['gone'] and a <= r['gone'] <= b)
        ready_in = sum(1 for r in R.load if r['ready'] and a <= r['ready'] <= b)
        sent = sum(1 for r in R.load if r['create_sent'] and r['create_sent'] <= b)
        ready = sum(1 for r in R.load if r['ready'] and r['ready'] <= b)
        gone = sum(1 for r in R.load if r['gone'] and r['gone'] <= b)
        slope = R.slope(a, b, lambda s: s['counts']['sent'] - s['counts']['gone'])
        slope_nr = R.slope(a, b, lambda s: s['counts']['sent'] - s['counts']['ready'])
        print(f"Churn over {secs:.0f} s: {sent} sent, {ready} Ready, {gone} gone; "
              f"through (gone) {gone_in / secs:.3f}/s, Ready {ready_in / secs:.3f}/s; at the end {sent - ready} not yet Ready "
              f"and {ready - gone} deleted or to be deleted, not gone; the backlog (sent, not gone) grew {slope:.2f}/s, "
              f"the one not Ready {slope_nr:.2f}/s.\n")
        table(['Load, s', 'n', 'median', 'p95', 'p99', 'max'], [['delete until gone'] + dist_cells(dist(d2g), 1)])
        R.out['through_per_s'] = gone_in / secs
        R.out['ready_per_s'] = ready_in / secs
        R.out['backlog_slope'] = slope
        R.out['notready_slope'] = slope_nr
        R.out['load_delete_to_gone_s'] = d2g

    # The controller over the load and its end.
    s0, s1 = R.window(R.t0, R.end)
    if s0:
        dt = (s1['t'] - s0['t']) / 1e9
        d = lambda k: R.m(s1, k) - R.m(s0, k)
        rc = d('controller_runtime_reconcile_time_seconds_count')
        rsum = d('controller_runtime_reconcile_time_seconds_sum')
        qc = d('workqueue_queue_duration_seconds_count')
        qsum = d('workqueue_queue_duration_seconds_sum')
        # Work time ends in the sum when an item is done; until then it
        # is the unfinished work's: both together are the worker's time.
        busy = (d('workqueue_work_duration_seconds_sum') + d('workqueue_unfinished_work_seconds')) / dt
        def cpu(name):
            p0, p1 = s0.get('procs', {}), s1.get('procs', {})
            if name == 'controller' and name not in p1:
                # On a cluster: the leader's own metric.
                return d('process_cpu_seconds_total') / dt
            return (p1.get(name, {}).get('cpu', 0) - p0.get(name, {}).get('cpu', 0)) / dt
        nodes = sum(cpu(n) for n in s1.get('procs', {}) if n.startswith('node'))
        mach = (s1['cpuBusy'] - s0['cpuBusy']) / max(1, s1['cpuAll'] - s0['cpuAll'])
        loads = [s['load1'] for s in R.samples if s0['t'] <= s['t'] <= s1['t']]
        depth_max = max(R.m(s, 'workqueue_depth') for s in R.samples if s0['t'] <= s['t'] <= s1['t'] and 'm' in s)
        longest = max(R.m(s, 'workqueue_longest_running_processor_seconds') for s in R.samples if s0['t'] <= s['t'] <= s1['t'] and 'm' in s)
        api = {}
        for k in s1.get('m', {}):
            if k.startswith('rest_client_requests_total/'):
                meth = k.split('/')[1]
                api[meth] = api.get(meth, 0) + d(k) / dt
        # The placement lock: the share of the time held, and per placement
        # (and other booking) the time held and waited.
        pc = d('feos_sandbox_placement_seconds_count/held')
        held, wait = d('feos_sandbox_placement_seconds_sum/held'), d('feos_sandbox_placement_seconds_sum/wait')
        calls_max = max((sum(v for k, v in s.get('m', {}).items() if k.startswith('feos_sandbox_node_calls/'))
                         for s in R.samples if s0['t'] <= s['t'] <= s1['t'] and 'm' in s), default=0)
        print(f"The controller from the load's start to the end ({dt:.0f} s):\n")
        table(['', 'value'], [
            ['placements (and other bookings) a second; placement lock held, share of the time',
             f"{pc / dt:.1f}; {held / dt * 100:.1f} %"],
            ['placement lock per placement: ms held / ms waited',
             f"{fmt(held / pc * 1000 if pc else float('nan'), 3)} / {fmt(wait / pc * 1000 if pc else float('nan'), 3)}"],
            ['conflicts tried again / passes put off on a stale cache / reconcile errors',
             f"{fmt(d('feos_sandbox_conflicts_total'))} / {fmt(d('feos_sandbox_stale_passes_total'))} / "
             f"{fmt(d('controller_runtime_reconcile_errors_total'))}"],
            ['node calls beside the workers, most at once', fmt(calls_max)],
            ['reconciles a second', fmt(rc / dt, 1)],
            ['reconcile time, mean ms', fmt(rsum / rc * 1000 if rc else float('nan'), 1)],
            ['reconcile time, p50 / p99 ms (histogram)',
             fmt(hist_quantile(s0.get('reconcileBuckets'), s1.get('reconcileBuckets'), .5) * 1000, 1) + ' / ' +
             fmt(hist_quantile(s0.get('reconcileBuckets'), s1.get('reconcileBuckets'), .99) * 1000, 0)],
            ['the worker busy (work time a second)', fmt(busy, 2)],
            ['queue wait, mean ms', fmt(qsum / qc * 1000 if qc else float('nan'), 0)],
            ['queue wait, p50 / p99 ms (histogram)',
             fmt(hist_quantile(s0.get('queueBuckets'), s1.get('queueBuckets'), .5) * 1000, 0) + ' / ' +
             fmt(hist_quantile(s0.get('queueBuckets'), s1.get('queueBuckets'), .99) * 1000, 0)],
            ['queue depth, max', fmt(depth_max)],
            ['longest running reconcile seen, s', fmt(longest, 1)],
            ['API requests a second, by verb', ', '.join(f'{k} {v:.1f}' for k, v in sorted(api.items()))],
            ['CPU, cores: controller / API server / etcd / 10 fake nodes',
             f"{cpu('controller'):.2f} / {cpu('apiserver'):.2f} / {cpu('etcd'):.2f} / {nodes:.2f}"],
            ['the machine: CPU busy, load average (1 min) mean / max',
             f"{mach * 100:.0f} % of {R.meta.get('host', {}).get('cpus', '?')} cores, {st.mean(loads):.1f} / {max(loads):.1f}"],
        ])
        R.out.update({'reconciles_per_s': rc / dt, 'reconcile_mean_ms': rsum / rc * 1000 if rc else float('nan'),
                      'worker_busy': busy, 'queue_wait_mean_ms': qsum / qc * 1000 if qc else float('nan'),
                      'depth_max': depth_max, 'longest_running_s': longest, 'ctrl_cpu': cpu('controller'),
                      'apiserver_cpu': cpu('apiserver'), 'machine_busy': mach, 'load1_mean': st.mean(loads),
                      'placements_per_s': pc / dt, 'lock_held_share': held / dt,
                      'lock_held_ms': held / pc * 1000 if pc else float('nan'),
                      'lock_wait_ms': wait / pc * 1000 if pc else float('nan'),
                      'conflicts': d('feos_sandbox_conflicts_total'), 'stale_passes': d('feos_sandbox_stale_passes_total'),
                      'reconcile_errors': d('controller_runtime_reconcile_errors_total'), 'node_calls_max': calls_max})

    placement_curve(R)
    if timeline:
        print_timeline(R)


def print_timeline(R):
    xs = [s for s in R.samples if 'm' in s]
    if len(xs) < 2:
        return
    every = max(1, math.ceil(len(xs) / 30))
    pick = xs[::every]
    if pick[-1] is not xs[-1]:
        pick.append(xs[-1])
    rows = []
    for a, b in zip(pick, pick[1:]):
        dt = (b['t'] - a['t']) / 1e9
        d = lambda k: R.m(b, k) - R.m(a, k)
        rc = d('controller_runtime_reconcile_time_seconds_count')
        qc = d('workqueue_queue_duration_seconds_count')
        cpu = ((b.get('procs', {}).get('controller', {}).get('cpu', 0) - a.get('procs', {}).get('controller', {}).get('cpu', 0)) / dt
               if 'controller' in b.get('procs', {}) else d('process_cpu_seconds_total') / dt)
        rows.append([fmt((b['t'] - R.t0) / 1e9), fmt(R.m(b, 'workqueue_depth')), fmt(R.m(b, 'workqueue_longest_running_processor_seconds'), 1),
                     fmt(rc / dt, 1), fmt(d('controller_runtime_reconcile_time_seconds_sum') / rc * 1000 if rc else float('nan'), 1),
                     fmt((d('workqueue_work_duration_seconds_sum') + d('workqueue_unfinished_work_seconds')) / dt, 2),
                     fmt(d('workqueue_queue_duration_seconds_sum') / qc * 1000 if qc else float('nan')), fmt(cpu, 2),
                     str(sum(1 for t in R.placed if a['t'] < t <= b['t'])),
                     str(in_cluster(R, b['t'])), str(b['counts']['ready']), str(b['counts']['gone'])])
    print('Over time (s from the load\'s start; per interval: reconciles a second, their mean ms, the worker busy, mean queue wait ms, '
          'controller CPU cores, placements; at its end: depth, longest running reconcile s, the sandboxes in the cluster, '
          'and of the load\'s Ready and of all gone):\n')
    table(['t', 'depth', 'longest s', 'rec/s', 'rec ms', 'busy', 'wait ms', 'cpu', 'placed', 'sandboxes', 'Ready', 'gone'], rows)


def pooled(series, runs):
    """The numbers of several runs of one series together: lists joined,
    numbers as their mean and the single values."""
    out = {}
    for R in runs:
        for k, v in R.out.items():
            if isinstance(v, list):
                out.setdefault(k, []).extend(v)
            else:
                out.setdefault(k, []).append(('scalar', v))
    return out


def print_pooled(series, runs):
    P = pooled(series, runs)
    print(f"## {series}: {len(runs)} runs pooled\n")
    rows = []
    for k in sorted(P):
        v = P[k]
        if v and isinstance(v[0], tuple):
            vals = [x[1] for x in v]
            rows.append([k, 'runs ' + str(len(vals)), 'mean ' + fmt(st.mean(vals), 2), ' / '.join(fmt(x, 2) for x in vals), '', ''])
        else:
            dd = dist(v)
            rows.append([k] + dist_cells(dd, 1 if k.endswith('_s') else 0))
    table(['number', 'n', 'median (mean for a number)', 'p95 (the single runs)', 'p99', 'max'], rows)


def main(argv):
    timeline = '--timeline' in argv
    js = None
    if '--json' in argv:
        js = argv[argv.index('--json') + 1]
        argv = [a for a in argv if a != js]
    paths = [a for a in argv if not a.startswith('--')]
    if not paths:
        sys.exit(__doc__)
    runs = [Run(d) for d in find_runs(paths)]
    if not runs:
        sys.exit('no runs (no meta.json) under ' + ' '.join(paths))
    by = {}
    for R in runs:
        analyze(R, timeline=timeline or len(runs) == 1)
        by.setdefault(R.series, []).append(R)
    for s, rs in by.items():
        if len(rs) > 1:
            print_pooled(s, rs)
    if js:
        json.dump({s: [{'dir': R.dir, 'out': R.out} for R in rs] for s, rs in by.items()}, open(js, 'w'), indent=1)
    return by


if __name__ == '__main__':
    main(sys.argv[1:])
