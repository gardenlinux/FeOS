#!/usr/bin/env python3
"""The node's side of runs of hack/loadgen/cluster.sh: joins loadgen's rows
(sandboxes.csv, with each sandbox's pod ID and probes) with the
controller's log, the sandboxes' events, feosd's log and the host's
samples (node.jsonl of `loadgen node`), and prints per group of sandboxes
the latencies, the node's steps and the host. It matches feosd's and the
controller's log messages by their text, as
hack/startupbench/analyze.py does: when one changes, its pattern here
changes too.

usage: node.py <run-dir>... [--bucket N] [--timeline] [--json FILE]

Groups: the load's sandboxes by rate step; the population's by the
number of sandboxes on the node when each was created, in buckets of N
(default 50). All times in ms unless they say s; n per cell.

Clocks: the client's (create, Ready, probes, gone), the controller's
(its log, the events' eventTime) and the node's (feosd's log, the guest's
clock, set from the node's) are three machines' with NTP. Each step is
taken within one clock where it can be: the node's steps from feosd's
log alone, the CreatePod call from the controller's alone; create until
the first process runs (the guest's clock against the client's) and
create until CreatePod (the controller's against the client's) cross
clocks.
"""
import csv, json, math, os, re, statistics as st, sys
from datetime import datetime, timezone


def ns_of(ts):
    m = re.match(r'(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d+))?Z', ts)
    base = int(datetime.strptime(m.group(1), '%Y-%m-%dT%H:%M:%S').replace(tzinfo=timezone.utc).timestamp())
    return base * 10**9 + int((m.group(2) or '0').ljust(9, '0')[:9])


def pct(xs, p):
    xs = sorted(xs)
    k = (len(xs) - 1) * p
    lo, hi = math.floor(k), math.ceil(k)
    return xs[lo] + (xs[hi] - xs[lo]) * (k - lo)


def dist(xs):
    if not xs:
        return None
    return {'n': len(xs), 'median': st.median(xs), 'p95': pct(xs, .95), 'p99': pct(xs, .99), 'max': max(xs),
            'mean': st.mean(xs)}


def fmt(v, nd=0):
    if v is None or (isinstance(v, float) and math.isnan(v)):
        return '-'
    return f'{v:,.{nd}f}'


def table(header, rows):
    print('| ' + ' | '.join(header) + ' |')
    print('|' + '|'.join('---' if i == 0 else '---:' for i in range(len(header))) + '|')
    for r in rows:
        print('| ' + ' | '.join(r) + ' |')
    print()


FEOSD = [('node_created', r'Pods: (\w+) created$'),
         ('node_disk', r'Disks: (\w+) has a new disk'),
         ('node_vm_created', r'Updating status for VM (\w+) to Created'),
         ('node_fc_boot', r'FirecrackerAdapter \((\w+)\): Booting with'),
         ('node_fc_started', r'FirecrackerAdapter \((\w+)\): Started Firecracker'),
         ('node_vm_running', r'Updating status for VM (\w+) to Running'),
         ('node_attached', r'Guests \((\w+)\): Guest attached'),
         ('node_pushed', r'Guests \((\w+)\): Pushed the time'),
         ('node_running', r'Pods: (\w+) is POD_STATE_RUNNING'),
         ('node_grace', r"Pods: (\w+)'s containers \w+ did not end within"),
         ('node_fc_killed', r'FirecrackerAdapter \((\w+)\): Killing Firecracker'),
         ('node_authn_end', r"Authn: Ended pod (\w+)'s feos-authn"),
         ('node_deleted', r'Pods: (\w+) deleted$')]
FEOSD_RE = [(k, re.compile(p)) for k, p in FEOSD]
CTRL = {'sandbox placed': 'ctrl_placed', 'sandbox creating': 'ctrl_creating', 'sandbox running': 'ctrl_running',
        'sandbox deleted': 'ctrl_deleted'}

# (label, from, to): the steps, each within one clock where it can be.
LAT = [('create until Ready (client)', 'create_sent', 'ready'),
       ('create until the first process runs (client to guest clock)', 'create_sent', 'exec1_guest'),
       ('create until the first answer is read (client)', 'create_sent', 'exec1_done'),
       ('first exec, round trip (at Ready)', 'exec1_sent', 'exec1_done'),
       ('second exec, round trip', 'exec2_sent', 'exec2_done'),
       ('delete until gone, s', 'delete_sent', 'gone')]
CHAIN = [('controller', 'create until CreatePod is called (client to controller clock)', 'create_sent', 'ev_Starting'),
         ('controller', 'CreatePod call, the node answering (controller clock)', 'ev_Starting', 'ctrl_creating'),
         ('feosd', 'created until the disk is open', 'node_created', 'node_disk'),
         ('feosd', 'disk until Firecracker runs', 'node_disk', 'node_fc_started'),
         ('feosd', '  of which: VM configured until its start (the wait for the rules)', 'node_vm_created', 'node_fc_boot'),
         ('feosd', 'created until the microVM is started (at least the first write of the rules with it)', 'node_created', 'node_fc_boot'),
         ('feosd', 'Firecracker until InstanceStart', 'node_fc_started', 'node_vm_running'),
         ('guest', 'kernel boot until attach', 'node_vm_running', 'node_attached'),
         ('feosd', 'time and configuration pushed', 'node_attached', 'node_pushed'),
         ('guest', 'container start', 'node_pushed', 'node_running'),
         ('feosd', 'node: created until POD_STATE_RUNNING', 'node_created', 'node_running'),
         ('controller', 'node running until the controller sees it (node to controller clock)', 'node_running', 'ctrl_running'),
         ('feosd', 'delete: grace ended until deleted (+10 s grace before)', 'node_grace', 'node_deleted'),
         ('feosd', '  of which: Firecracker killed until deleted', 'node_fc_killed', 'node_deleted'),
         ('feosd', '  of which: feos-authn ended until deleted (rules written)', 'node_authn_end', 'node_deleted')]


class Run:
    def __init__(self, d, bucket):
        self.dir = d
        self.meta = json.load(open(os.path.join(d, 'meta.json')))
        self.series = self.meta.get('series') or os.path.basename(d)
        self.rows = []
        with open(os.path.join(d, 'sandboxes.csv')) as f:
            for r in csv.DictReader(f):
                t = {}
                for k, v in r.items():
                    if k in ('create_sent', 'create_done', 'ready', 'paused', 'delete_sent', 'delete_done', 'gone',
                             'exec1_sent', 'exec1_guest', 'exec1_done', 'exec2_sent', 'exec2_guest', 'exec2_done') and v:
                        t[k] = int(v)
                r['t'] = t
                self.rows.append(r)
        by_name = {r['name']: r for r in self.rows}
        by_pod = {r['pod']: r for r in self.rows if r.get('pod')}
        for line in open(os.path.join(d, 'ctrl.log'), errors='replace'):
            i = line.find('{')
            if i < 0:
                continue
            try:
                j = json.loads(line[i:])
            except ValueError:
                continue
            r = by_name.get(j.get('name'))
            key = CTRL.get(j.get('msg'))
            if r and key and 'time' in j:
                r['t'].setdefault(key, ns_of(j['time'].replace('+00:00', 'Z')))
        ev = os.path.join(d, 'events.json')
        if os.path.exists(ev):
            for e in json.load(open(ev))['items']:
                r = by_name.get(e['involvedObject'].get('name'))
                if r and e.get('eventTime'):
                    r['t'].setdefault('ev_' + e['reason'], ns_of(e['eventTime']))
        for line in open(os.path.join(d, 'feosd.log'), errors='replace'):
            ts, _, rest = line.partition(' ')
            rest = rest.rstrip('\n')
            if 'Pods:' not in rest and 'Disks:' not in rest and 'Firecracker' not in rest and 'VM ' not in rest \
                    and 'Guests' not in rest and 'Authn' not in rest:
                continue
            for key, rx in FEOSD_RE:
                m = rx.search(rest)
                if m:
                    r = by_pod.get(m.group(1))
                    if r:
                        r['t'].setdefault(key, ns_of(ts))
                    break
        self.samples = []
        nj = os.path.join(d, 'node.jsonl')
        if os.path.exists(nj):
            for line in open(nj):
                try:
                    self.samples.append(json.loads(line))
                except ValueError:
                    pass
        # On the node at each create: sent before it and not gone before it.
        events = []
        for r in self.rows:
            t = r['t']
            if 'create_sent' in t:
                events.append((t['create_sent'], 1, r))
                if 'gone' in t:
                    events.append((t['gone'], -1, None))
        events.sort(key=lambda e: (e[0], -e[1]))
        n = 0
        for _, k, r in events:
            if k == 1:
                r['on_node'] = n
                n += 1
            else:
                n -= 1
        for r in self.rows:
            if r['kind'] == 'load':
                r['group'] = ('load', int(r['step']), float(r['rate']))
            else:
                b = r.get('on_node', 0) // bucket * bucket
                r['group'] = ('pop', b, bucket)

    def groups(self):
        g = {}
        for r in self.rows:
            g.setdefault(r['group'], []).append(r)
        return sorted(g.items(), key=lambda kv: (kv[0][0] != 'pop', kv[0][1]))

    def host(self, a, b):
        """The host between a and b: its CPU, memory, pressure, devices and
        FeOS's processes."""
        xs = [s for s in self.samples if a <= s['t'] <= b]
        if len(xs) < 2:
            return None
        s0, s1 = xs[0], xs[-1]
        dt = (s1['t'] - s0['t']) / 1e9
        psi = lambda k: (s1['psi'].get(k, [0, 0])[1] - s0['psi'].get(k, [0, 0])[1]) / 1e6 / dt * 100
        proc = lambda k: (s1['procs'].get(k, {}).get('cpu', 0) - s0['procs'].get(k, {}).get('cpu', 0)) / dt
        used = [(s['mem']['MemTotal'] - s['mem']['MemAvailable']) / 2**20 for s in xs]
        return {
            'seconds': dt,
            'cpu_busy': (s1['cpuBusy'] - s0['cpuBusy']) / max(1, s1['cpuAll'] - s0['cpuAll']) * 100,
            'load1_max': max(s['load1'] for s in xs),
            'runnable_max': max(s['runnable'] for s in xs),
            'mem_used_gib_max': max(used),
            'psi_cpu_some': psi('cpu.some'), 'psi_cpu_full': psi('cpu.full'),
            'psi_mem_some': psi('memory.some'), 'psi_io_some': psi('io.some'), 'psi_io_full': psi('io.full'),
            'taps_max': max(s['taps'] for s in xs), 'ublk_max': max(s['ublk'] for s in xs),
            'firecracker_max': max(s['procs'].get('firecracker', {}).get('n', 0) for s in xs),
            'conntrack_max': max(s.get('conntrack', 0) for s in xs),
            'feosd_cpu': proc('feosd'), 'diskd_cpu': proc('diskd'), 'firecracker_cpu': proc('firecracker'),
            'authn_cpu': proc('feos-authn'),
            'feosd_fds_max': max(s['procs'].get('feosd', {}).get('fds', 0) for s in xs),
            'feosd_threads_max': max(s['procs'].get('feosd', {}).get('threads', 0) for s in xs),
            'feosd_rss_mib_max': max(s['procs'].get('feosd', {}).get('rss', 0) for s in xs) / 2**20,
            'diskd_rss_mib_max': max(s['procs'].get('diskd', {}).get('rss', 0) for s in xs) / 2**20,
        }


def series(rows, a, b, scale=1e6):
    return [(r['t'][b] - r['t'][a]) / scale for r in rows if a in r['t'] and b in r['t']]


def name_of(g):
    if g[0] == 'load':
        return f'load, step {g[1]}, {g[2]:g}/s'
    return f'population {g[1]}-{g[1] + g[2] - 1}'


def analyze(R, timeline, out):
    print(f'## {R.series}: the node\'s side ({R.dir})\n')
    groups = R.groups()
    errs = [r for r in R.rows if r.get('exec_err') or r.get('create_err')]
    never = [r for r in R.rows if 'create_sent' in r['t'] and 'ready' not in r['t'] and not r.get('create_err')]
    print(f"{len(R.rows)} sandboxes; {len(never)} never Ready; {len(errs)} with an error"
          + (f" (first: {(errs[0].get('create_err') or errs[0].get('exec_err'))[:200]})" if errs else '') + '\n')
    names = [name_of(g) for g, _ in groups]
    res = {}
    for label, a, b in LAT:
        cells = []
        for g, rows in groups:
            dd = dist(series(rows, a, b, 1e9 if label.endswith(', s') else 1e6))
            cells.append(dd)
            res.setdefault(name_of(g), {})[label] = dd
        if any(cells):
            pass
    # One table per group: latencies and the node's steps.
    for (g, rows), nm in zip(groups, names):
        on = [r.get('on_node', 0) for r in rows]
        print(f"### {nm}: {len(rows)} sandboxes, on the node at their create {min(on)} to {max(on)}\n")
        trs = []
        for label, a, b in LAT:
            dd = dist(series(rows, a, b, 1e9 if label.endswith(', s') else 1e6))
            if dd:
                nd = 1 if label.endswith(', s') else 0
                trs.append([label, str(dd['n'])] + [fmt(dd[k], nd) for k in ('median', 'p95', 'p99', 'max')])
        for comp, label, a, b in CHAIN:
            dd = dist(series(rows, a, b))
            if dd:
                trs.append([f'{comp}: {label}', str(dd['n'])] + [fmt(dd[k]) for k in ('median', 'p95', 'p99', 'max')])
                res[nm][f'{comp}: {label}'] = dd
        table(['ms', 'n', 'median', 'p95', 'p99', 'max'], trs)
        ts = [r['t']['create_sent'] for r in rows if 'create_sent' in r['t']]
        te = [r['t'].get('exec2_done') or r['t'].get('ready') or r['t']['create_sent'] for r in rows if 'create_sent' in r['t']]
        h = R.host(min(ts), max(te)) if ts else None
        if h:
            print(f"Host over the group's {h['seconds']:.0f} s: CPU {h['cpu_busy']:.1f} % busy, load (1 min) up to {h['load1_max']:.0f}, "
                  f"runnable up to {h['runnable_max']}; memory used up to {h['mem_used_gib_max']:.0f} GiB; "
                  f"pressure (share of the time) cpu some {h['psi_cpu_some']:.1f} %, full {h['psi_cpu_full']:.1f} %, "
                  f"memory some {h['psi_mem_some']:.2f} %, io some {h['psi_io_some']:.2f} %, full {h['psi_io_full']:.2f} %; "
                  f"TAP devices up to {h['taps_max']}, ublk disks {h['ublk_max']}, Firecracker processes {h['firecracker_max']}, "
                  f"conntrack {h['conntrack_max']}; CPU cores: feosd {h['feosd_cpu']:.2f}, diskd {h['diskd_cpu']:.2f}, "
                  f"Firecracker {h['firecracker_cpu']:.1f}, feos-authn {h['authn_cpu']:.2f}; feosd {h['feosd_threads_max']} threads, "
                  f"{h['feosd_fds_max']} files, {h['feosd_rss_mib_max']:.0f} MiB; diskd {h['diskd_rss_mib_max']:.0f} MiB.\n")
            res[nm]['host'] = h
    out[R.dir] = {'series': R.series, 'groups': res}
    if timeline:
        print_timeline(R)


def print_timeline(R):
    xs = R.samples
    if len(xs) < 3:
        return
    every = max(1, math.ceil(len(xs) / 40))
    pick = xs[::every]
    rows = []
    for a, b in zip(pick, pick[1:]):
        h = R.host(a['t'], b['t'])
        if not h:
            continue
        created = [r for r in R.rows if a['t'] <= r['t'].get('node_created', 0) < b['t']]
        steps = [(r['t']['node_running'] - r['t']['node_created']) / 1e6 for r in created if 'node_running' in r['t']]
        rpc = [(r['t']['ctrl_creating'] - r['t']['ev_Starting']) / 1e6 for r in R.rows
               if 'ev_Starting' in r['t'] and 'ctrl_creating' in r['t'] and a['t'] <= r['t']['ev_Starting'] < b['t']]
        dels = [(r['t']['node_deleted'] - r['t']['node_authn_end']) / 1e6 for r in R.rows
                if 'node_authn_end' in r['t'] and 'node_deleted' in r['t'] and a['t'] <= r['t']['node_deleted'] < b['t']]
        rows.append([fmt((b['t'] - R.meta['t']['start']) / 1e9), str(b['taps']), str(len(created)),
                     fmt(st.median(steps)) if steps else '-', fmt(st.median(rpc)) if rpc else '-',
                     fmt(st.median(dels)) if dels else '-',
                     fmt(h['cpu_busy'], 1), fmt(h['psi_cpu_some'], 1), fmt(h['mem_used_gib_max']),
                     fmt(h['feosd_cpu'], 2), fmt(h['diskd_cpu'], 2), str(h['feosd_fds_max'])])
    print('Over time (s from the run\'s start; TAP devices at the end; per interval: pods created on the node, their median created '
          'until POD_STATE_RUNNING, the median CreatePod call, the median feos-authn ended until deleted, CPU busy %, cpu pressure some %, '
          'memory used GiB, feosd and diskd cores, feosd\'s files):\n')
    table(['t', 'taps', 'created', 'node ms', 'CreatePod ms', 'delete tail ms', 'cpu %', 'psi cpu %', 'mem GiB', 'feosd', 'diskd', 'fds'], rows)


def main(argv):
    bucket = 50
    if '--bucket' in argv:
        bucket = int(argv[argv.index('--bucket') + 1])
        argv = [a for i, a in enumerate(argv) if not (a == '--bucket' or (i > 0 and argv[i - 1] == '--bucket'))]
    js = None
    if '--json' in argv:
        js = argv[argv.index('--json') + 1]
        argv = [a for i, a in enumerate(argv) if not (a == '--json' or (i > 0 and argv[i - 1] == '--json'))]
    timeline = '--timeline' in argv
    paths = [a for a in argv if not a.startswith('--')]
    if not paths:
        sys.exit(__doc__)
    out = {}
    for p in paths:
        analyze(Run(p, bucket), timeline, out)
    if js:
        json.dump(out, open(js, 'w'), indent=1)


if __name__ == '__main__':
    main(sys.argv[1:])
