#!/usr/bin/env python3
"""Joins startupbench's runs with the controller's logs (both replicas),
the door's call records, the sandboxes' events and feosd's log, and prints
per-step statistics in ms. It matches the controller's and feosd's log
messages by their text: when one changes, its pattern here changes too.

usage: analyze.py <dir> [out.json]
       analyze.py <runs.jsonl> <ctrl.log> <feosd.log> <events.json> [out.json]

<dir> is what run.sh writes: runs.jsonl, ctrl.log, feosd.log, events.json.
"""
import json, os, re, sys, math, statistics as st
from datetime import datetime, timezone

if len(sys.argv) >= 2 and os.path.isdir(sys.argv[1]):
    d = sys.argv[1]
    runs_f, ctrl_f, node_f, ev_f = (os.path.join(d, f) for f in ('runs.jsonl', 'ctrl.log', 'feosd.log', 'events.json'))
    out_f = sys.argv[2] if len(sys.argv) > 2 else None
elif len(sys.argv) >= 5:
    runs_f, ctrl_f, node_f, ev_f = sys.argv[1:5]
    out_f = sys.argv[5] if len(sys.argv) > 5 else None
else:
    sys.exit(__doc__)
CLK_TCK = 100


def ns_of(ts):
    m = re.match(r'(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d+))?Z', ts)
    base = int(datetime.strptime(m.group(1), '%Y-%m-%dT%H:%M:%S').replace(tzinfo=timezone.utc).timestamp())
    return base * 10**9 + int((m.group(2) or '0').ljust(9, '0')[:9])


runs = [json.loads(l) for l in open(runs_f) if l.startswith('{')]
by_name = {r['name']: r for r in runs}
by_pod = {r['podID']: r for r in runs if r.get('podID')}

# controller: the leader's reconcile lines, and both replicas' door records
ctrl, calls = {}, {}
for line in open(ctrl_f):
    try:
        j = json.loads(line[line.index('{'):])
    except Exception:
        continue
    n = j.get('name') or j.get('sandbox')
    if n not in by_name:
        continue
    t = ns_of(j['time'])
    key = {'sandbox placed': 'ctrl_placed', 'sandbox creating': 'ctrl_creating',
           'sandbox running': 'ctrl_running'}.get(j.get('msg'))
    if key:
        ctrl.setdefault(n, {}).setdefault(key, t)
    if j.get('kind') == 'call':
        calls.setdefault(n, []).append((t, j.get('durationMs', 0)))

# events: eventTime in µs, of the controller's clock
evs = {}
for e in json.load(open(ev_f))['items']:
    n = e['involvedObject']['name']
    if n in by_name and e.get('eventTime'):
        evs.setdefault(n, {}).setdefault('ev_' + e['reason'], ns_of(e['eventTime']))

node = {}
pats = [('node_created', r'Pods: (\w+) created'),
        ('node_disk', r'Disks: (\w+) has a new disk'),
        ('node_createvm', r'VmWorker \((\w+)\): Starting creation process'),
        ('node_fc_started', r'FirecrackerAdapter \((\w+)\): Started Firecracker'),
        ('node_vm_running', r'Updating status for VM (\w+) to Running'),
        ('node_attached', r'Guests \((\w+)\): Guest attached'),
        ('node_pushed', r'Guests \((\w+)\): Pushed the time'),
        ('node_feid', r"Pods: (\w+)'s containers have FeID"),
        ('node_running', r'Pods: (\w+) is POD_STATE_RUNNING')]
baked = {}
for line in open(node_f):
    ts, _, rest = line.partition(' ')
    for key, p in pats:
        m = re.search(p, rest)
        if m and m.group(1) in by_pod:
            node.setdefault(m.group(1), {}).setdefault(key, ns_of(ts))
    m = re.search(r'Disks: (\w+) has a new disk( on layer)?', rest)
    if m:
        baked[m.group(1)] = bool(m.group(2))

ok, skipped = [], []
for r in runs:
    if r.get('warmup') or r.get('err'):
        skipped.append((r['name'], 'warmup' if r.get('warmup') else r['err']))
        continue
    t = dict(r['t'])
    t.update(ctrl.get(r['name'], {}))
    t.update(evs.get(r['name'], {}))
    t.update(node.get(r['podID'], {}))
    e = r['exec']
    for i, x in enumerate(e[:3]):
        t[f'exec{i+1}_sent'] = x['sent']
        t[f'exec{i+1}_done'] = x['done']
        if x.get('firstByte'):
            t[f'exec{i+1}_firstbyte'] = x['firstByte']
        if x.get('guestNs'):
            t[f'exec{i+1}_guest'] = x['guestNs']
    x = e[0]
    if x.get('guestNs') and x.get('guestUptime'):
        t['guest_kernel_t0'] = x['guestNs'] - int(x['guestUptime'] * 1e9)
        if x.get('pid1Ticks'):
            t['guest_pid1_start'] = t['guest_kernel_t0'] + x['pid1Ticks'] * 10**9 // CLK_TCK
    cs = sorted(calls.get(r['name'], []))
    if cs:
        end, dur = cs[0]
        t['door_call_end'] = end
        t['door_call_start'] = end - dur * 10**6
    need = ['create_sent', 'seen_ready', 'node_created', 'node_running', 'exec1_guest', 'ctrl_running']
    miss = [k for k in need if k not in t]
    if miss:
        skipped.append((r['name'], 'missing ' + ','.join(miss)))
        continue
    ok.append((r, t))


def pct(xs, p):
    xs = sorted(xs)
    k = (len(xs) - 1) * p
    lo, hi = math.floor(k), math.ceil(k)
    return xs[lo] + (xs[hi] - xs[lo]) * (k - lo)


def stats(xs):
    n = len(xs)
    return dict(n=n, mean=st.mean(xs), sd=st.stdev(xs) if n > 1 else 0.0, median=st.median(xs), min=min(xs),
                p90=pct(xs, .90), p95=pct(xs, .95), p99=pct(xs, .99), max=max(xs))


# The chain from create to the first command's process, each step from
# where the one before ended; they add up to the total.
chain = [
    ('kube-apiserver', 'Create (POST, admission, etcd)', 'create_sent', 'create_returned'),
    ('controller', 'Watch event, finalizer written', 'create_returned', 'seen_finalizer'),
    ('controller', 'Resolve: template, registry manifest GET, status', 'seen_finalizer', 'seen_resolved'),
    ('controller', 'Place: node chosen, status', 'seen_resolved', 'seen_placed'),
    ('controller', 'CreatePod: credentials, pull token, bake lookup, gRPC', 'seen_placed', 'node_created'),
    ('feosd', 'Disk from the baked layer (+ network)', 'node_created', 'node_disk'),
    ('feosd', 'VM record, jail, Firecracker process', 'node_disk', 'node_fc_started'),
    ('feosd', 'Firecracker configured, InstanceStart', 'node_fc_started', 'node_vm_running'),
    ('guest', 'Kernel boot until /init, guest setup, attach', 'node_vm_running', 'node_attached'),
    ('feosd', 'Time and configuration pushed', 'node_attached', 'node_pushed'),
    ('guest', 'Container start (FeID socket, main)', 'node_pushed', 'node_running'),
    ('controller', 'Node event to status Running', 'node_running', 'ctrl_running'),
    ('kube-apiserver', 'Status write until the client sees Ready', 'ctrl_running', 'seen_ready'),
    ('door', 'Exec: client to door, auth, access review, wake', 'seen_ready', 'door_call_start'),
    ('guest', 'Exec: door to node to guest, process starts', 'door_call_start', 'exec1_guest'),
]
# finer looks inside a step, not part of the sum
detail = [
    ('guest', 'VM running until the guest kernel\'s clock starts', 'node_vm_running', 'guest_kernel_t0'),
    ('guest', 'Guest kernel clock start until attach', 'guest_kernel_t0', 'node_attached'),
    ('guest', 'Guest kernel start until the container\'s PID 1', 'guest_kernel_t0', 'guest_pid1_start'),
    ('guest', 'Config pushed until the container\'s PID 1 (10 ms ticks)', 'node_pushed', 'guest_pid1_start'),
    ('guest', 'Container\'s PID 1 until POD_STATE_RUNNING', 'guest_pid1_start', 'node_running'),
    ('controller', 'CreatePod call (event Starting until node has the pod)', 'ev_Starting', 'node_created'),
    ('controller', 'Placed until CreatePod is called', 'seen_placed', 'ev_Starting'),
    ('door', 'Exec request sent until process starts (door + node + guest)', 'exec1_sent', 'exec1_guest'),
    ('door', 'Exec: process start until the answer is read', 'exec1_guest', 'exec1_done'),
]
totals = [
    ('Create until Ready seen', 'create_sent', 'seen_ready'),
    ('Create until the first process runs in the microVM', 'create_sent', 'exec1_guest'),
    ('Create until the first answer is read', 'create_sent', 'exec1_done'),
    ('Node part: CreatePod until POD_STATE_RUNNING', 'node_created', 'node_running'),
    ('First exec, round trip', 'exec1_sent', 'exec1_done'),
    ('Second exec, round trip', 'exec2_sent', 'exec2_done'),
    ('Third exec, round trip', 'exec3_sent', 'exec3_done'),
    ('Second exec: sent until process starts', 'exec2_sent', 'exec2_guest'),
]


def series(a, b):
    return [(t[b] - t[a]) / 1e6 for _, t in ok if a in t and b in t]


out = {'runs': len(runs), 'used': len(ok), 'skipped': skipped, 'chain': [], 'detail': [], 'totals': []}
tot = stats(series('create_sent', 'exec1_guest'))
for comp, label, a, b in chain:
    xs = series(a, b)
    if xs:
        s = stats(xs)
        s.update(component=comp, label=label, share=s['mean'] / tot['mean'])
        out['chain'].append(s)
for comp, label, a, b in detail:
    xs = series(a, b)
    if xs:
        out['detail'].append(dict(stats(xs), component=comp, label=label))
for label, a, b in totals:
    xs = series(a, b)
    if xs:
        out['totals'].append(dict(stats(xs), label=label))
by_comp = {}
for _, t in ok:
    per = {}
    for comp, _, a, b in chain:
        if a in t and b in t:
            per[comp] = per.get(comp, 0) + (t[b] - t[a]) / 1e6
    for c, v in per.items():
        by_comp.setdefault(c, []).append(v)
out['components'] = [dict(stats(v), component=c, share=st.mean(v) / tot['mean']) for c, v in by_comp.items()]

# clock and consistency checks
chk = {}
def rng(name, xs):
    if xs:
        chk[name] = dict(min=min(xs), median=st.median(xs), max=max(xs), n=len(xs))
rng('guest exec1 after sent (ms, >0)', [(t['exec1_guest'] - t['exec1_sent']) / 1e6 for _, t in ok])
rng('guest exec1 before done (ms, >0)', [(t['exec1_done'] - t['exec1_guest']) / 1e6 for _, t in ok])
rng('guest exec2 after sent (ms, >0)', [(t['exec2_guest'] - t['exec2_sent']) / 1e6 for _, t in ok if 'exec2_guest' in t])
rng('guest exec2 before done (ms, >0)', [(t['exec2_done'] - t['exec2_guest']) / 1e6 for _, t in ok if 'exec2_guest' in t])
rng('node created after event Starting (ctrl clock, ms, >0)', [(t['node_created'] - t['ev_Starting']) / 1e6 for _, t in ok if 'ev_Starting' in t])
rng('ctrl creating after node created (ms, >0)', [(t['ctrl_creating'] - t['node_created']) / 1e6 for _, t in ok if 'ctrl_creating' in t])
rng('guest kernel t0 after VM running (ms)', [(t['guest_kernel_t0'] - t['node_vm_running']) / 1e6 for _, t in ok if 'guest_kernel_t0' in t])
rng('door call start after exec sent (ms, >0)', [(t['door_call_start'] - t['exec1_sent']) / 1e6 for _, t in ok if 'door_call_start' in t])
out['checks'] = chk
out['baked'] = {'on_layer': sum(1 for r, _ in ok if baked.get(r['podID'])), 'of': len(ok)}
out['reused_conn'] = sum(1 for r, _ in ok if r['exec'][0].get('reused'))
out['pid1'] = sorted({r['exec'][0].get('pid1Comm', '') for r, _ in ok})
out['ready_msgs'] = [r.get('readyMsg') for r, _ in ok][:5]
hist = [(t['exec1_guest'] - t['exec1_sent']) / 1e6 for _, t in ok]
out['exec1_slow'] = sum(1 for x in hist if x > 200)

if out_f:
    json.dump(out, open(out_f, 'w'), indent=1)

f = lambda s: (f"{s['mean']:7.1f} {s['median']:7.1f} {s['sd']:6.1f} {s['min']:7.1f} {s['p90']:7.1f} "
               f"{s['p95']:7.1f} {s['p99']:7.1f} {s['max']:7.1f}")
hdr = f"{'':62s} {'mean':>7s} {'median':>7s} {'sd':>6s} {'min':>7s} {'p90':>7s} {'p95':>7s} {'p99':>7s} {'max':>7s}"
print(f"runs {out['runs']}, used {out['used']}, baked {out['baked']}, reused conn {out['reused_conn']}, pid1 {out['pid1']}, exec1>200ms {out['exec1_slow']}")
print(hdr + '  share')
for s in out['chain']:
    print(f"{s['component'][:10]:10s} {s['label'][:51]:51s} {f(s)}  {100*s['share']:5.1f}%")
print('\nby component')
for s in out['components']:
    print(f"{s['component']:62s} {f(s)}  {100*s['share']:5.1f}%")
print('\ndetail')
for s in out['detail']:
    print(f"{s['component'][:10]:10s} {s['label'][:51]:51s} {f(s)}")
print('\ntotals')
for s in out['totals']:
    print(f"{s['label'][:62]:62s} {f(s)}")
print('\nchecks')
for k, v in chk.items():
    print(f"  {k}: {v}")
for n, why in skipped:
    print('skipped', n, why, file=sys.stderr)
