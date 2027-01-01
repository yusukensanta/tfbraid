# Roadmap

What each release adds, and the work that leads to it. Every version has a
[milestone](https://github.com/yusukensanta/tfbraid/milestones), and every line
below that is not done links to its issue. What is built today is listed at the
start of [docs/DESIGN.md](docs/DESIGN.md).

The order follows the principle of the design: blocking is the exception, and
the safety nets are verification first and reconciliation second. So after the
first release comes what makes conflicts on real resources visible (v0.2.0),
then what finds and repairs what was missed (v0.3.0), then rollback (v0.4.0).

Until 1.0, a minor version may change options, report fields, and the format of
the coordinator. From 1.0 on they are kept compatible ([#29](https://github.com/yusukensanta/tfbraid/issues/29)).

| Version | You can | State |
|---|---|---|
| [v0.1.0](#v010-first-release) | plan, apply, land, and recover changes in parallel; conflicts by address, symbol, and file | in v0.1.0 |
| [v0.2.0](#v020-conflicts-on-real-resources) | rely on conflicts being found on real objects, such as two rules of one security group | built for AWS; in v0.1.0 |
| [v0.3.0](#v030-reconciliation-and-measurement) | find, attribute, and repair drift; see block, conflict, and drift repair rates | reconcile is in v0.1.0, the rates in v0.2.0, strict mode in v0.3.0 |
| [v0.4.0](#v040-rollback) | roll a transaction back | in v0.1.0 |
| [v0.5.0](#v050-workflow-and-configuration) | configure by file, approve in the pull request, merge and land in the same run; start faster | the config file is in v0.1.0, the faster start of the action in v0.2.0, the approval and the merge in v0.5.0 |
| [v0.6.0](#v060-one-answer-everywhere-and-more-of-the-action) | keep the coordinator in GCS or Azure Blob; recover, roll back, and land a rollback from the action; get the same answer from every command, with a next action for every finding that blocks | the coordinators in GCS and Azure Blob are in v0.5.0; the rest is in v0.6.0, with the merge after an approval by a comment, which ran on GitHub in a trial |
| [v0.7.0](#v070-more-clouds-and-a-coordinator-in-postgres) | use rules for GCP and Azure and a coordinator in Postgres; get a finding for two refusals that were plain errors, a time in a next action, and the resource types without a rule in the report | in v0.7.0; the rules for GCP and Azure were tried on no real account, and the coordinator in Postgres on no managed service. What is open is in v0.7.1 and v0.8.0 |
| [v0.7.1](#v071-what-v070-left) | get a report from the action when it refuses; an apply without an approval that answers with a digest; approvals and merges after a comment that hold in more cases | planned |
| [v0.8.0](#v080-observation) | observe what plans read and refuse writes to what others hold; traces; let `coordinator: auto` follow the backends `gcs` and `azurerm` | planned |
| [v1.0.0](#v100-stable) | upgrade without changes to workflows, reports, or the coordinator | planned |

## v0.1.0: First release

Changes that neither touch nor depend on the same things are planned, applied,
landed, and recovered in parallel against one state.

Work went on past this list while the trial on a real account was prepared, so
the release v0.1.0 carries much of v0.2.0 to v0.5.0 below as well
([notes](docs/releases/v0.1.0.md)). The versions stay as the order in which the
parts were planned, and as the list of what each part still lacks. So a release
can carry parts of several of them: what is in one is in its notes, such as
those of [v0.2.0](docs/releases/v0.2.0.md),
[v0.3.0](docs/releases/v0.3.0.md), [v0.3.1](docs/releases/v0.3.1.md),
[v0.3.2](docs/releases/v0.3.2.md), [v0.3.3](docs/releases/v0.3.3.md),
[v0.4.0](docs/releases/v0.4.0.md), [v0.4.1](docs/releases/v0.4.1.md),
[v0.5.0](docs/releases/v0.5.0.md), [v0.6.0](docs/releases/v0.6.0.md), and
[v0.7.0](docs/releases/v0.7.0.md).

Built:
- [x] Footprints from plan differences and configuration symbols; whole-state
      claims for what is not analysed
- [x] Reservation with fairness, leases, and approval by plan digest
- [x] Coordinators: SQLite for one machine, S3 for CI
- [x] `tfbraid plan`, `apply`, `land`, `status`, and `recover`, with JSON reports
      and text for pull request comments
- [x] GitHub Action, built from source
- [x] Release workflow: binaries and an image without an engine
- [x] Tests on Terraform 1.6 and its three newest minors, 1.15 to 1.17 today,
      and on OpenTofu 1.6 and 1.11 to 1.13, random pairs of
      changes checked against the engine, and an end-to-end test with the AWS
      provider against an emulator
- [x] A crash at every state transition, with a real process killed
      ([#15](https://github.com/yusukensanta/tfbraid/issues/15))

Left before the tag:
- [x] Try the whole flow on a real AWS account ([#14](https://github.com/yusukensanta/tfbraid/issues/14)): two runs,
      recorded in docs/validation
- [x] A change that the base branch also plans can be left out of a transaction
      ([#66](https://github.com/yusukensanta/tfbraid/issues/66))
- [x] Keep what only the private state knows when a push is refused, where the
      user allows it ([#71](https://github.com/yusukensanta/tfbraid/issues/71))
- [ ] Require the `check` job in the ruleset of main ([#16](https://github.com/yusukensanta/tfbraid/issues/16))
- [x] Make the release and check what only a tag runs ([#17](https://github.com/yusukensanta/tfbraid/issues/17)):
      [v0.1.0](https://github.com/yusukensanta/tfbraid/releases/tag/v0.1.0), 24 December 2026

## v0.2.0: Conflicts on real resources

Two changes to one real object under different addresses are found before
either applies: two rules of one security group, two attachments to one role,
two creates of one bucket name. This is verification layer 1 of the design, and
it closes the gap in guarantee G3.

- [x] Policy file: classes of shared resources, natural keys, rollback classes.
      Read and checked; the next item makes use of it
      ([#50](https://github.com/yusukensanta/tfbraid/issues/50))
- [x] Claim the real objects that a change writes ([#51](https://github.com/yusukensanta/tfbraid/issues/51))
- [x] The policy for AWS core types ([#52](https://github.com/yusukensanta/tfbraid/issues/52))
- [x] Provisioners and external programs as one exclusive domain
      ([#53](https://github.com/yusukensanta/tfbraid/issues/53))
- [x] Rollback classes from the policy ([#54](https://github.com/yusukensanta/tfbraid/issues/54))
- [x] The registry forgets finished transactions: those that hold nothing and
      ended more than 24 hours ago leave it when a reservation is granted, and
      the history keeps them ([#81](https://github.com/yusukensanta/tfbraid/issues/81))
- [x] Policy format and keys: what the first rules could not say
      ([#67](https://github.com/yusukensanta/tfbraid/issues/67)). What the keys still
      do not say is a list in DESIGN.md 13.5
- [x] Compare predicted real IDs with the calls the provider makes
      ([#55](https://github.com/yusukensanta/tfbraid/issues/55))
- [x] One key for a parent that is named by its name in one place and by its ARN
      in another ([#157](https://github.com/yusukensanta/tfbraid/issues/157))
- [x] Database clusters and search domains that share their names
      ([#158](https://github.com/yusukensanta/tfbraid/issues/158))
- [x] Recover: find objects in doubt by natural key, import by other IDs
      ([#56](https://github.com/yusukensanta/tfbraid/issues/56))
- [x] Import IDs in the built-in rules for AWS ([#76](https://github.com/yusukensanta/tfbraid/issues/76))

## v0.3.0: Reconciliation and measurement

What verification missed is found, attributed to a transaction or to an outside
change, and repaired in the state. The rates that say whether aggressive
parallelism is paying off are measured. Guarantee G5 depends on this release.

- [x] Plan again when the refresh changes a value that was read
      ([#19](https://github.com/yusukensanta/tfbraid/issues/19))
- [x] Write what a transaction wrote, with digests, to the log
      ([#20](https://github.com/yusukensanta/tfbraid/issues/20))
- [x] Recover: update the recorded writes; bind them to the epoch
      ([#62](https://github.com/yusukensanta/tfbraid/issues/62))
- [x] `tfbraid reconcile` ([#21](https://github.com/yusukensanta/tfbraid/issues/21))
- [x] Reconcile: apply the base branch, settle outputs, record what metrics need
      ([#68](https://github.com/yusukensanta/tfbraid/issues/68))
- [x] Block rate, conflict rate, drift repair rate; `tfbraid export`
      ([#22](https://github.com/yusukensanta/tfbraid/issues/22))
- [x] A base commit that is older than a landing is refused, and `land`
      records the commit ([#85](https://github.com/yusukensanta/tfbraid/issues/85))
- [x] Recover does not take a creation for not begun on the silence of the
      journal ([#89](https://github.com/yusukensanta/tfbraid/issues/89))
- [x] An apply of a pull request that is merged already says whether the state
      has its change ([#97](https://github.com/yusukensanta/tfbraid/issues/97))
- [x] Recover settles a replacement, and a creation with a start and no end,
      by the state ([#98](https://github.com/yusukensanta/tfbraid/issues/98))
- [x] Recover after a retry that died, and replacements of a retry
      ([#100](https://github.com/yusukensanta/tfbraid/issues/100))
- [x] A null collection that reads back empty is not drift from outside
      ([#103](https://github.com/yusukensanta/tfbraid/issues/103))
- [x] The report of an apply that gave up waiting names the status of the
      design ([#104](https://github.com/yusukensanta/tfbraid/issues/104))
- [x] An apply whose engine died during a creation is left to recover
      ([#106](https://github.com/yusukensanta/tfbraid/issues/106))
- [x] An object that a plan moves is committed under both addresses
      ([#108](https://github.com/yusukensanta/tfbraid/issues/108))
- [x] A failed creation whose object the engine's state lacks although the
      engine ended by itself: a state that could not be written, a provider
      that was killed, an interrupt that came twice
      ([#117](https://github.com/yusukensanta/tfbraid/issues/117))
- [x] A pull request cannot choose the state that it is applied to
      ([#116](https://github.com/yusukensanta/tfbraid/issues/116))
- [x] `land` asks git whether the base branch has the change
      ([#90](https://github.com/yusukensanta/tfbraid/issues/90))
- [x] The history of an S3 coordinator is read without listing every event
      ([#88](https://github.com/yusukensanta/tfbraid/issues/88))
- [x] A plan where the state has an object of a provider that the
      configuration does not use
      ([#121](https://github.com/yusukensanta/tfbraid/issues/121))
- [x] The retry of a partial apply does not wait for who waits for it
      ([#129](https://github.com/yusukensanta/tfbraid/pull/129))
- [x] A change of alias is read through the new provider and reaches the state
      ([#126](https://github.com/yusukensanta/tfbraid/issues/126))
- [x] Recover keeps the entry of an object that a change of the settings of a
      provider moves out of sight
      ([#143](https://github.com/yusukensanta/tfbraid/issues/143))
- [x] A change of the settings of a provider that comes only through a local, a
      variable, or a module argument, in a plan and in reconcile
      ([#152](https://github.com/yusukensanta/tfbraid/issues/152))
- [x] A later change of a resource whose provider moved without an apply
      ([#162](https://github.com/yusukensanta/tfbraid/issues/162))
- [x] Reading again gets the values that a plan gets
      ([#155](https://github.com/yusukensanta/tfbraid/issues/155))
- [x] Strict mode when the drift repair rate passes the threshold
      ([#23](https://github.com/yusukensanta/tfbraid/issues/23))
- [x] Copy refreshed data source instances at commit ([#24](https://github.com/yusukensanta/tfbraid/issues/24))

## v0.4.0: Rollback

A transaction is reverted by another transaction, which reports what depends on
it and proves what was restored.

- [x] `tfbraid rollback` ([#18](https://github.com/yusukensanta/tfbraid/issues/18))

## v0.5.0: Workflow and configuration

Less to set up and less to wait for in CI.

- [x] `.tfbraid/config.yaml`, read from the base branch ([#33](https://github.com/yusukensanta/tfbraid/issues/33))
- [x] Merge the pull request after the apply, and land, in the GitHub Action
      ([#34](https://github.com/yusukensanta/tfbraid/issues/34))
- [x] An approval flow for the GitHub Action ([#36](https://github.com/yusukensanta/tfbraid/issues/36))
- [x] Nobody who pushed to a pull request approves it ([#185](https://github.com/yusukensanta/tfbraid/issues/185))
- [x] Approve by a comment ([#151](https://github.com/yusukensanta/tfbraid/issues/151))
- [x] Action: download the release binary instead of building
      ([#38](https://github.com/yusukensanta/tfbraid/issues/38))
- Not planned: a cache of the plan of the base branch. Measured, it would save
  1 to 2 seconds of about 20 on four processors and 3 to 8 of 22 to 32 on two,
  and a hit could be wrong without a sign
  ([#40](https://github.com/yusukensanta/tfbraid/issues/40))
- [x] A command that prints the whole record of one transaction, `tfbraid show`
- [x] Per-agent audit trail: the transactions of one actor
      ([#42](https://github.com/yusukensanta/tfbraid/issues/42))
- [x] The engine of a plan apart from the job, `plan -isolate`, so that the code
      of a change cannot read what its job holds; for an apply it is not
      planned ([#115](https://github.com/yusukensanta/tfbraid/issues/115))
- [x] Other credentials for the engine of a plan than for tfbraid itself
      ([#166](https://github.com/yusukensanta/tfbraid/issues/166))
- [x] No unencrypted state file when a push fails ([#44](https://github.com/yusukensanta/tfbraid/issues/44))
- [x] Checkouts: submodules, export-ignore, inputs outside git ([#45](https://github.com/yusukensanta/tfbraid/issues/45))
- [x] A coordinator per workspace when it is derived ([#59](https://github.com/yusukensanta/tfbraid/issues/59))
- [x] Remember the inputs of a transaction; name them in the config file and the action
      ([#60](https://github.com/yusukensanta/tfbraid/issues/60))
- [x] Checkouts: apply the filters of git and fetch Git LFS files ([#61](https://github.com/yusukensanta/tfbraid/issues/61))
- [x] Action: take the engine from the config file ([#63](https://github.com/yusukensanta/tfbraid/issues/63))

## v0.6.0: One answer everywhere, and more of the action

What a check of the whole repository found is corrected: where two parts
answered one thing in two ways, they answer alike now. The action recovers and
rolls back. The coordinators in GCS and Azure Blob came with v0.5.0.

- [x] GCS coordinator, tried with emulators only ([#35](https://github.com/yusukensanta/tfbraid/issues/35))
- [x] Azure Blob coordinator, tried with an emulator only ([#37](https://github.com/yusukensanta/tfbraid/issues/37))
- [x] What the check of the whole repository found and what can wait ([#217](https://github.com/yusukensanta/tfbraid/issues/217)).
      Built: a transaction that is QUARANTINED is answered alike by apply,
      rollback, and land (`blocked`, `IN_DOUBT`, next action `recover`), and a
      landing by pull request beside one ends `needs_attention`; every finding
      that blocks has a next action, `ask_human` for `UNSUPPORTED`; `-wait` and
      `-lease` take days; `export` has `whole_state`; no coordinator is derived
      for a `state_store` block, or in a checkout that tracks `.terraform`;
      `reconcile -apply` keeps the state where `keep_state` says, and has no
      `-wait`, by decision; a job for a pull request reads its settings from
      the base of the pull request in every command; only a person switches
      strict mode off, and a bot that starts a workflow is recorded as an
      agent; in the action, every call to GitHub has a time limit, a comment
      that is too long is cut, and a refused approval has the output `refusal`
- [x] Settings of AWS that the change brings refused without `-isolate` as well ([#232](https://github.com/yusukensanta/tfbraid/issues/232))
- [x] The same options in every command: `land -actor`, `export -json`, both forms of `base` ([#220](https://github.com/yusukensanta/tfbraid/issues/220))
- [x] `recover`, then `rollback`, from the action ([#221](https://github.com/yusukensanta/tfbraid/issues/221)).
      `command: recover` and `command: rollback`, each for one transaction, in
      a run that a person starts; a rollback is planned, and applied by the
      digest of that plan, and lands by its ID (`command: land` with `tx`).
      A landing that the clone cannot check is refused: a rollback of a
      merged change lands from the action only where the commit of the
      rollback was pushed to a branch of origin, which is a job that the
      example offers and does not have, and otherwise at a machine. Neither
      the workflow that lands a rollback nor the job that pushes its commit
      has run on GitHub: both were tested with a repository on disk.
      By design, people bring the revert commit of a change that was merged
      to the base branch, with a pull request, before the rollback lands
- [x] A warning for an input that a command of the action does not use ([#222](https://github.com/yusukensanta/tfbraid/issues/222))
- [x] Merge and land after an approval by a comment ([#223](https://github.com/yusukensanta/tfbraid/issues/223)).
      Built: a line of the comment approves the apply and the merge with
      a method, and the job that merges asks GitHub about the comment
      again. It ran on GitHub in a trial with the method squash
      ([the record](docs/validation/2026-12-assumptions.md#the-merge-after-a-comment-on-github)); the methods merge and rebase after a
      comment, a base branch with rules, and a private repository were
      not tried
- [x] Differences from outside counted in `export` ([#225](https://github.com/yusukensanta/tfbraid/issues/225))
- [x] One path for what apply and rollback both do ([#226](https://github.com/yusukensanta/tfbraid/issues/226)).
      Built: one path for the checkout, the approval, the reservation, and
      what follows it. The one difference that was kept is settled: where the
      plan writes nothing and the state that the engine left cannot be read,
      an apply reports it as a rollback does (`STATE_NOT_COMMITTED`)
- [x] One place that says what is a repository of its own: the action asks the
      binary, `tfbraid check-directory` ([#227](https://github.com/yusukensanta/tfbraid/issues/227))
- [x] One version of Go for binaries, image, and tests ([#228](https://github.com/yusukensanta/tfbraid/issues/228))
- [x] docs/usage.md split into pages ([#229](https://github.com/yusukensanta/tfbraid/issues/229))
- [x] The workflows of trials that ended removed ([#230](https://github.com/yusukensanta/tfbraid/issues/230))

## v0.7.0: More clouds, and a coordinator in Postgres

Rules and a coordinator for what is not AWS, findings where a command ended
with a plain error, and a build whose downloads are all pinned. The rules for
GCP and Azure are checked against the schemas and the plans of the providers,
and on no real project or subscription. What was open when it was released is
in [v0.7.1](#v071-what-v070-left) and [v0.8.0](#v080-observation).

- [x] Postgres coordinator, tried on one machine and with no managed service ([#39](https://github.com/yusukensanta/tfbraid/issues/39))
- [x] Policy for GCP core types ([#41](https://github.com/yusukensanta/tfbraid/issues/41))
- [x] Policy for Azure core types ([#43](https://github.com/yusukensanta/tfbraid/issues/43))
- [x] The commit against GCS and azurerm state backends, with emulators and on no real account ([#46](https://github.com/yusukensanta/tfbraid/issues/46))
- [x] Refusals that are plain errors today as findings with next actions ([#255](https://github.com/yusukensanta/tfbraid/issues/255)).
      Built: `SETTINGS_IN_REPOSITORY` and `BASE_NOT_CLEAR`, from plan, apply,
      rollback, and reconcile
- [x] The resource types without a rule, named in the report of a plan ([#258](https://github.com/yusukensanta/tfbraid/issues/258))
- [x] `apply -wait` does not queue behind a transaction that only recover can move ([#264](https://github.com/yusukensanta/tfbraid/issues/264))
- [x] A next action says when it is worth trying again ([#270](https://github.com/yusukensanta/tfbraid/issues/270))
- [x] ADRs for the settings of a job from the base and for `land -checked` ([#272](https://github.com/yusukensanta/tfbraid/issues/272))
- [x] Of what the checks before v0.6.0 left: the test of recover where the
      backend block cannot be read, and the count of the steps that are made
      once ([#282](https://github.com/yusukensanta/tfbraid/issues/282)). The rest is in v0.7.1
- [x] Every download of the build and of the tests is pinned ([#283](https://github.com/yusukensanta/tfbraid/issues/283))
- [x] The files that the settings of AWS name are taken as the base has them,
      and the command of a `credential_process` is a program outside of the
      checkout while another commit than the base is checked out
- [x] The jobs of the release that build only read, and a job of its own publishes

## v0.7.1: What v0.7.0 left

What v0.7.0 did not get to in what is there already: the action, approvals,
and landings.

- [ ] A report and outputs from the scripts of the action when they refuse ([#256](https://github.com/yusukensanta/tfbraid/issues/256))
- [ ] An apply without an approval plans and answers `blocked` with the digest ([#257](https://github.com/yusukensanta/tfbraid/issues/257))
- [ ] `land -checked` tells whether a change that was rolled back was merged since, also after a squash with the branch deleted ([#261](https://github.com/yusukensanta/tfbraid/issues/261))
- [ ] The tests of the action in less than nine minutes ([#267](https://github.com/yusukensanta/tfbraid/issues/267))
- [ ] An approval is refused where the token of a job pushed to the branch, with ADR 0009 revised ([#271](https://github.com/yusukensanta/tfbraid/issues/271))
- [ ] A merge after a comment checks the approval also where the pull request is merged already ([#278](https://github.com/yusukensanta/tfbraid/issues/278))
- [ ] The rest of what the checks before v0.6.0 left ([#282](https://github.com/yusukensanta/tfbraid/issues/282)): one file for
      what the scripts of the action share, the approval that is stopped while
      the log is closed, the scripts under bash 3.2, and the time of the tests
      of `internal/tx`

## v0.8.0: Observation

Optional, for those who want a second net below prediction: a proxy in the
job that sees the provider's calls. And what needs a trial on real accounts.

- [x] Proxy: record what a plan reads ([#47](https://github.com/yusukensanta/tfbraid/issues/47)): experimental, for four services of AWS; tried against an emulator, not against AWS
- [x] Proxy: refuse writes to what others hold ([#48](https://github.com/yusukensanta/tfbraid/issues/48)): experimental; `observe-writes` reports and `enforce` also refuses, for the calls of S3, IAM, and EC2 that the proxy knows in full, so `enforce` is not a complete guard; not tried against AWS
- [x] OpenTelemetry traces ([#49](https://github.com/yusukensanta/tfbraid/issues/49)): not tried against a real collector
- [ ] `coordinator: auto` for the backends `gcs` and `azurerm`, after a trial on real accounts ([#224](https://github.com/yusukensanta/tfbraid/issues/224))

## v1.0.0: Stable

The open questions of the design are closed, the numbers of a live trial are
in, and the formats are frozen.

- [ ] `apply_on: merge`: apply a change from the base branch after its merge
      ([#184](https://github.com/yusukensanta/tfbraid/issues/184))
- [ ] Moves in the JSON report; a landing with a pending move; the rollback of
      a `moved` block, and of a module call that got `count`; the record of an
      update that was not begun, where only the list of dependencies changed; a
      rollback after a retry that did not begin
      ([#216](https://github.com/yusukensanta/tfbraid/issues/216))
- [ ] The example workflows that no trial covers
      ([#212](https://github.com/yusukensanta/tfbraid/issues/212))
- [ ] One way to name the transaction and the pull request in every command
      ([#259](https://github.com/yusukensanta/tfbraid/issues/259))
- [ ] OpenTofu state encryption ([#25](https://github.com/yusukensanta/tfbraid/issues/25))
- [ ] HCP Terraform as a store for the state alone: refused until somebody asks for it;
      say so in the message and in docs/usage.md ([#26](https://github.com/yusukensanta/tfbraid/issues/26))
- [ ] Commits on large states; batching if needed ([#27](https://github.com/yusukensanta/tfbraid/issues/27))
- [ ] One coordination scope is one state: write the decision and the limit down ([#28](https://github.com/yusukensanta/tfbraid/issues/28))
- [ ] Freeze the formats and promise compatibility ([#29](https://github.com/yusukensanta/tfbraid/issues/29))
- [ ] Footprints measured on public modules ([#30](https://github.com/yusukensanta/tfbraid/issues/30))
- [ ] The thresholds met in a live trial ([#31](https://github.com/yusukensanta/tfbraid/issues/31))
- [ ] Homebrew tap ([#32](https://github.com/yusukensanta/tfbraid/issues/32))

## Not planned

- Replacing Terraform, OpenTofu, or their providers.
- Keeping the state anywhere but in its backend, in its normal format.
- A hosted service, an account, or telemetry that leaves the user's environment.
- Dashboards: `export` gives the numbers to the tools the user has.

## Validation done before the first release

- [x] Terraform and OpenTofu behaviours the design relies on
      (`spikes/assumptions`)
- [x] Model of the conflict rule (`spikes/footprint-model`)
- [x] Conflict function and registry, property-tested over random change groups
- [x] Footprints checked against the engine: random pairs of changes that are
      judged conflict-free are both applied and must converge

Details and what was not checked: [docs/validation/](docs/validation/).
