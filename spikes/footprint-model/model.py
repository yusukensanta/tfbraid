#!/usr/bin/env python3
"""Model check of the conflict rule in DESIGN.md 13.1-13.2 (guarantee G3).

A configuration is a random DAG of resources; each computes a value from its
parents. A transaction redefines some resources and is planned alone against the
shared snapshot. If a group of transactions is judged conflict-free, merging their
writes must equal evaluating the merged configuration, i.e. a clean full plan.

Runs the full rule, then the same rule without read sets to show that the test
can fail. Standard library only.
"""
import itertools, random, sys


def evaluate(parents, table):
    values = []
    for node, ps in enumerate(parents):  # parents always have lower numbers
        values.append(table[node][tuple(values[p] for p in ps)])
    return values


def random_function(rng, n_parents):
    # Few distinct results, so that changes are often absorbed (write skew).
    return {k: rng.choice((0, 0, 1)) for k in itertools.product((0, 1), repeat=n_parents)}


def footprint(parents, before, after, seeds):
    writes = {n for n in range(len(parents)) if before[n] != after[n]}
    evaluated = writes | seeds | {n for n, ps in enumerate(parents) if writes & set(ps)}
    reads = {p for n in evaluated for p in parents[n]}
    return writes | seeds, reads


def run(trials, use_reads, seed=1):
    rng = random.Random(seed)
    disjoint = broken = 0
    for _ in range(trials):
        n = rng.randint(4, 12)
        parents = [rng.sample(range(i), rng.randint(0, min(i, 3))) for i in range(n)]
        table = [random_function(rng, len(ps)) for ps in parents]
        base = evaluate(parents, table)
        txs = []
        for _ in range(rng.randint(2, 4)):
            seeds = set(rng.sample(range(n), rng.randint(1, 2)))
            change = {s: random_function(rng, len(parents[s])) for s in seeds}
            after = evaluate(parents, [change.get(i, t) for i, t in enumerate(table)])
            txs.append((change, after, *footprint(parents, base, after, seeds)))
        if any(a[2] & b[2] or use_reads and (a[2] & b[3] or a[3] & b[2])
               for a, b in itertools.combinations(txs, 2)):
            continue
        disjoint += 1
        merged, config = list(base), list(table)
        for change, after, writes, _ in txs:
            for w in writes:
                merged[w] = after[w]
            for s, f in change.items():
                config[s] = f
        broken += merged != evaluate(parents, config)
    return disjoint, broken


if __name__ == "__main__":
    trials = int(sys.argv[1]) if len(sys.argv) > 1 else 200_000
    ok, bad = run(trials, use_reads=True)
    print(f"full rule:         {ok} conflict-free groups, {bad} with residual changes")
    ok2, bad2 = run(trials, use_reads=False)
    print(f"without read sets: {ok2} conflict-free groups, {bad2} with residual changes")
    sys.exit(bad != 0 or bad2 == 0 or ok == 0)
