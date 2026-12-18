# tfbraid Design Doc

## 1. Background and Problem

Terraform assumes a single state file and serial execution. A state lock prevents
concurrent applies, and a saved plan becomes stale as soon as another change lands.
This was acceptable when humans opened a few pull requests per day. It becomes the
bottleneck when AI agents edit different resources in the same state in parallel:
changes are logically independent, yet delivery is fully serialized, and waiting
time grows with queue length.

Existing TACOS tools (Atlantis, HCP Terraform, Spacelift, env0, Digger) automate
serialization safely. None of them enable parallel plan/apply against one state.
State splitting helps, but granularity is limited by module boundaries and remote
state coupling.

## 2. Goals and Non-Goals

Goals:
- Parallel plan/apply for changes whose impact ranges do not overlap.
- Eventual consistency of state, guaranteed by merge plus reconciliation.
- Rollback per transaction.
- No extra declaration burden: the tf file diff is the declaration.

Non-goals:
- Replacing Terraform or its providers.
- Guaranteeing safety for changes that touch shared resources without blocking.
- Supporting every provider feature from day one.

## 3. Design

### 3.1 Impact range from diff
Parse the PR diff of tf files to find changed resources, modules, and variables.
Close the impact range over the dependency graph (upstream and downstream) using
`terraform graph` and plan JSON (`terraform show -json`).

### 3.2 Virtual state plan
Plan against a virtual state that already includes in-flight parallel changes,
not only the base state. Range-external resources use cached state; refresh is
limited to the impact range.

### 3.3 Dry-run verification
Before any real API call, extract the set of planned API operations and the real
resource IDs they touch. If two in-flight transactions touch the same real
resource, block one of them. Provider calls are observed via proxy where possible;
otherwise inferred from plan JSON.

### 3.4 Partial apply and state merge
Apply only the impact range. Record the result as a per-resource diff in a
transaction log, then three-way merge (base / A / B) into the state at resource
address granularity. Same-address conflicts are surfaced to a human.

### 3.5 Rollback
Each transaction stores its inverse diff. Rollback generates a partial apply that
returns the range to its previous state. Resources whose side effects cannot be
undone are explicitly marked non-rollbackable.

### 3.6 Reconciliation
A periodic full plan detects drift and missed dependencies from partial applies,
and repairs state. Eventual consistency rests on this loop.

### 3.7 Blocking policy
Block (serialize) when impact ranges overlap, shared resources (IAM, VPC, DNS)
are touched, or the dependency closure cannot be computed confidently. Blocking
is the exception; parallel execution is the default. The design leans aggressive,
with dry-run verification as the safety net.

## 4. Hard Problems and Trade-offs

- Dependency closure accuracy: module outputs, data sources, and implicit
  references. Conservative closure reduces parallelism; aggressive closure risks
  incidents. Dry-run verification mitigates but does not eliminate this.
- Provider side effects: real API calls may contend even when state ranges are
  disjoint. Shared real resources must be detected.
- Partial failure: real environment advances while state does not. The
  transaction log enables retry and rollback decisions.
- Terraform internal formats: state and plan JSON are internal specifications;
  version upgrades may break tfbraid. Pin and test per version.

## 5. Alternatives Considered

- State splitting: correct but granularity-limited; complementary, not a substitute.
- Existing TACOS: safe serialization; does not shorten delivery time.
- `-target` partial apply alone: bypasses dependency checks; unsafe without the
  merge, log, and reconciliation layers above.

## 6. Validation Plan

1. Prototype impact-range extraction on a sample repository; measure closure
   accuracy against full plan results.
2. Prototype state three-way merge with synthetic parallel diffs, including
   same-address conflicts.
3. Dry-run observation prototype against one provider (AWS) via proxy.
4. End-to-end trial on a non-production state with two AI-generated PRs touching
   disjoint resources; verify merge, rollback, and reconciliation.

## 7. Open Questions

- How to observe provider API calls reliably across providers?
- What is the minimal transaction log schema for rollback?
- Which shared-resource classes must always block?
