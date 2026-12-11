#!/usr/bin/env python3
"""Sets two sets of runs of hack/loadgen/run.sh side by side, series by
series: for each number both have, A and B and the change. A distribution
(create until Ready, delete until gone; ms, or s where its name ends in
_s) shows its median, p95, p99 and max over the runs pooled; a number of a
run (throughput, a slope, the worker's busy share) its mean over the runs
and the single values. Prints Markdown tables.

usage: compare.py <runs-A> <runs-B>

Each is a run's directory or one that holds runs (the baseline's root, for
one), at any depth; runs are matched by their series.
"""
import contextlib, importlib.util, io, math, os, statistics as st, sys

sys.dont_write_bytecode = True
here = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location('analyze', os.path.join(here, 'analyze.py'))
an = importlib.util.module_from_spec(spec)
spec.loader.exec_module(an)

# The numbers first that the work plan's bars read.
FIRST = ['create_to_ready', 'create_to_ready@', 'ready_per_s@', 'create_to_ready_during_deletes', 'pop_delete_span_s', 'pop_delete_to_gone_s',
         'through_per_s', 'backlog_slope', 'notready_slope', 'ready_per_s', 'depth_slope@', 'backlog_end@', 'worker_busy',
         'reconciles_per_s', 'reconcile_mean_ms', 'queue_wait_mean_ms', 'depth_max', 'longest_running_s', 'placement_ms@']


def order(k):
    for i, f in enumerate(FIRST):
        if k == f or (f.endswith('@') and k.startswith(f)):
            rate = float(k.split('@')[1]) if '@' in k else 0
            return (i, rate, k)
    return (len(FIRST), 0, k)


def load(path):
    with contextlib.redirect_stdout(io.StringIO()):
        by = an.main([path])
    return {s: an.pooled(s, rs) for s, rs in by.items()}, {s: len(rs) for s, rs in by.items()}


def f(v, nd):
    return an.fmt(v, nd)


def change(a, b):
    if a is None or b is None or (isinstance(a, float) and math.isnan(a)) or (isinstance(b, float) and math.isnan(b)):
        return '-'
    if a == 0:
        return f'{b - a:+.2f}'
    return f'{(b - a) / abs(a) * 100:+.0f} %'


def main(argv):
    if len(argv) != 2:
        sys.exit(__doc__)
    A, na = load(argv[0])
    B, nb = load(argv[1])
    print(f'A: {argv[0]}\nB: {argv[1]}\n')
    for s in sorted(set(A) & set(B)):
        print(f'## {s}: A {na[s]} runs, B {nb[s]} runs\n')
        dists, nums = [], []
        for k in sorted(set(A[s]) & set(B[s]), key=order):
            a, b = A[s][k], B[s][k]
            if a and isinstance(a[0], tuple):
                va, vb = [x[1] for x in a], [x[1] for x in b]
                ma = st.mean(va) if va else None
                mb = st.mean(vb) if vb else None
                nums.append([k, f(ma, 2), f(mb, 2), change(ma, mb), ' / '.join(f(x, 2) for x in va), ' / '.join(f(x, 2) for x in vb)])
            else:
                da, db = an.dist(a), an.dist(b)
                if not da or not db:
                    continue
                nd = 1 if k.endswith('_s') else 0
                dists.append([k, f'{da["n"]} / {db["n"]}'] +
                             [f'{f(da[q], nd)} / {f(db[q], nd)}' for q in ('median', 'p95', 'p99', 'max')] +
                             [change(da['median'], db['median']), change(da['p99'], db['p99'])])
        if dists:
            an.table(['distribution (A / B)', 'n', 'median', 'p95', 'p99', 'max', 'median change', 'p99 change'], dists)
        if nums:
            an.table(['number', 'A mean', 'B mean', 'change', 'A runs', 'B runs'], nums)
    only = sorted(set(A) ^ set(B))
    if only:
        print('In one of them only: ' + ', '.join(only))


if __name__ == '__main__':
    main(sys.argv[1:])
