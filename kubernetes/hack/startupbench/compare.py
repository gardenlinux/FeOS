#!/usr/bin/env python3
"""Compares two series of run.sh step by step: median before and after,
its change, and mean, sd, p95, p99 and max after. Prints a Markdown table.

usage: compare.py <before-dir> <after-dir>
"""
import contextlib, io, math, os, statistics as st, sys

here = os.path.dirname(os.path.abspath(__file__))


def pct(xs, p):
    xs = sorted(xs)
    k = (len(xs) - 1) * p
    lo, hi = math.floor(k), math.ceil(k)
    return xs[lo] + (xs[hi] - xs[lo]) * (k - lo)


def load(d):
    g = {'__name__': 'analyze'}
    argv = sys.argv
    sys.argv = ['analyze.py', d]
    try:
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            exec(open(os.path.join(here, 'analyze.py')).read(), g)
    finally:
        sys.argv = argv
    return [t for _, t in g['ok']]


def d(t, a, b):
    return (t[b] - t[a]) / 1e6


rows = [
    ('Create until the first process runs in the microVM', [('create_sent', 'exec1_guest')]),
    ('Create until the client sees Ready', [('create_sent', 'seen_ready')]),
    ('kube-apiserver: create and status write', [('create_sent', 'create_returned'), ('ctrl_running', 'seen_ready')]),
    ('controller: finalizer, resolve, place, CreatePod, Running',
     [('create_returned', 'seen_finalizer'), ('seen_finalizer', 'seen_resolved'), ('seen_resolved', 'seen_placed'),
      ('seen_placed', 'node_created'), ('node_running', 'ctrl_running')]),
    ('controller: resolve (registry GET)', [('seen_finalizer', 'seen_resolved')]),
    ('feosd: pod created until disk (network and disk)', [('node_created', 'node_disk')]),
    ('feosd: disk until Firecracker started', [('node_disk', 'node_fc_started')]),
    ('feosd: Firecracker started until the VM runs', [('node_fc_started', 'node_vm_running')]),
    ('guest: kernel boot and init until attach', [('node_vm_running', 'node_attached')]),
    ('feosd: time and configuration pushed', [('node_attached', 'node_pushed')]),
    ('guest: container start', [('node_pushed', 'node_running')]),
    ('exec: Ready until the process starts', [('seen_ready', 'exec1_guest')]),
]


def vals(S, ps):
    return [sum(d(t, a, b) for a, b in ps) for t in S if all(a in t and b in t for a, b in ps)]


if len(sys.argv) != 3:
    sys.exit(__doc__)
B, A = load(sys.argv[1]), load(sys.argv[2])
print(f'n: before {len(B)}, after {len(A)}; ms\n')
print('| | median before | median after | change | mean after | sd after | p95 after | p99 after | max after |')
print('|---|---:|---:|---:|---:|---:|---:|---:|---:|')
for label, ps in rows:
    b, a = vals(B, ps), vals(A, ps)
    if not b or not a:
        continue
    print(f'| {label} | {st.median(b):.0f} | {st.median(a):.0f} | {st.median(a) - st.median(b):+.0f} | '
          f'{st.mean(a):.0f} | {st.stdev(a):.0f} | {pct(a, .95):.0f} | {pct(a, .99):.0f} | {max(a):.0f} |')
