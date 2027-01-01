# Measuring, and finding out what happened

Part of [Using tfbraid](../usage.md). The rates that `tfbraid export` prints, where the evidence of a change is, and traces that show where its time went.

## Measuring

```bash
tfbraid export                                 # JSON, the last 28 days; -json says the same
tfbraid export -since 72h -format prometheus   # text for Prometheus
```

This prints, from the log of the coordinator, how often changes were in each
other's way:

| Rate | Share of |
|---|---|
| block | the applies that waited for another transaction or were refused for one |
| conflict | the applies whose plan was invalidated after it was made: another transaction landed first, or the plan no longer had the approved digest |
| drift repair | the transactions that landed and that `tfbraid reconcile` later found [at fault](rollback-and-reconcile.md#strict-mode) for a difference |

Each comes with its numerator and denominator, and is `null` in JSON and absent
for Prometheus when there was nothing to count. The three are over ordinary
changes; `kinds` has the same for rollbacks and for repairs, with the number of
runs by how they ended and by the kind of who asked, and how long they waited,
planned, and applied, and `mode` (for Prometheus `tfbraid_strict_mode`, 0 or 1)
says whether [strict mode](rollback-and-reconcile.md#strict-mode) is on now ([example](../spec/examples/export.json),
[schema](../spec/export.schema.json)). It prints no resource name, pull request,
person, or ID.

For each kind, `whole_state` is the share of the runs whose transaction holds
the whole state: nothing said what its change can touch, so nothing else ran
beside it. It has its numerator and denominator like a rate; for Prometheus
these are `tfbraid_attempts_whole_state`, the number of such runs, and
`tfbraid_whole_state_ratio`. A share that grows says that more changes run
alone, and the plan of such a change says why it takes everything.

`reconcile` has the differences that the runs of `tfbraid reconcile` in the
window put down to [`outside`](rollback-and-reconcile.md#reconcile): `runs` has each run with its time
and its number, the oldest first, and `outside` is their sum. For Prometheus
these are `tfbraid_reconcile_runs`, the number of runs, and
`tfbraid_reconcile_differences_outside`, the sum; the single runs are in the
JSON only. The number is in no rate, and the switch to
[strict mode](rollback-and-reconcile.md#strict-mode) does not use it.

What to know when you read the numbers:

- An apply counts when it asks for its reservation or is refused for its
  digest. One whose plan fails or changes nothing does not count. A retried job
  counts each time, and one that was killed is missing.
- An apply whose attempt the coordinator did not take is missing, too, and the
  export cannot know of it. The apply itself is not affected. Its log has a
  line that begins with `tfbraid: warning: this run is missing in the
  measurements` and names the kind and the outcome of the run: look for it in
  the logs of your jobs if the numbers seem too small.
- Applies are counted from the version of tfbraid on that records them.
- `whole_state` is read from the transaction of a run, as the log has it. A
  run that was refused before it reserved anything leaves no transaction, so
  it counts as holding nothing, whatever it asked for: the share is of the
  runs that got their reservation and held everything, over all runs. A
  retry counts with what its transaction holds from the attempts before,
  also where the transaction changed its status last before the window.
  The log keeps the footprint of a transaction as it is now, and not what it
  held at the time of each run. So a transaction that took the whole state
  in a later attempt counts with every run of it, and a run on a transaction
  that has landed counts with what that one held, also where it landed
  before the window and the coordinator still lists it.
- The drift repair rate can be lower than with v0.2.8 and older, which also
  counted a transaction whose pull request was merged, when another one was
  merged on top of it and never applied.
- The drift repair rate says nothing without `tfbraid reconcile` on a schedule.
  `not_reconciled` is how many of the landed transactions no run has looked at
  yet. The cause that reconcile names is the likely one. A resource that only
  reads back in another form than the state had it, null against an empty list
  or map, has no cause and does not count against the transaction that wrote
  it. Versions before this one put such a resource down to `outside` or to
  that transaction, and the records of their runs stay as they are.
- A difference from `outside` is a change that no transaction made: by hand in
  a console, or by another tool. Two transactions that no rule relates look
  the same: where both wrote one real object under addresses that tfbraid does
  not know to be one, reconcile finds the object changed after the first one
  and names no transaction. Neither waited for the other, so the block and
  conflict rates do not show it, and no transaction is at fault, so the drift
  repair rate does not either. A number from `outside` that is high, or that
  grows with the number of applies, where nobody changes resources by hand can
  therefore mean a gap in the rules: read the reports of those runs of
  reconcile, which name the addresses.
- The number counts resource instances, for each run. A difference that stays
  counts again in every run that finds it, and one that reconcile first put
  down to a transaction is put down to `outside` by the runs after. So compare
  single runs rather than sums over windows of different lengths.
- A run is in the list if it recorded what it found. The log keeps one record
  for a position, so a run that found the log where an earlier run had left it
  is not there, and neither is a run with `-dry-run`.

`-since` takes hours, minutes, and days (`d`), as `-wait` and `-lease` of an apply do. `-json` is another word for
`-format json`, the default: export takes it because every other command has
it, and refuses it together with `-format prometheus`. `-coordinator` and `-dir` are as
for `tfbraid status`. Export only reads, so in a bucket or a container read access to the
coordinator is enough, and it needs no engine. tfbraid sends the numbers
nowhere: for
Prometheus, write them to a file of the textfile collector or push them
yourself. For a place without a log, export prints nothing on standard output
and ends with 1. With SQLite it needs a file that a command of v0.2.0 or later
has written to: see [Commands that only read](coordinator.md#commands-that-only-read).

## Finding out what happened

Where to look when you want to know, afterwards, what was applied, why, and
on whose approval. Every refusal and every apply leaves something in each of
these places that can be checked against the commit.

Start with the transaction. Its ID is in the report and in the comment of
the apply, and in the log of the job (`applying as transaction ...`).
`tfbraid show` prints what the coordinator recorded about it:

```bash
tfbraid show 01MAQBVGRQEW8DYRZNT5H5C3KE     # in the root module, or with -coordinator
tfbraid show -pr owner/repo#12              # every transaction of the pull request, the newest first
tfbraid show 01MAQBVGRQEW8DYRZNT5H5C3KE -json
```

It only reads, and needs no engine. What it prints and how to read it is
under "The coordinator" below; the other places have what the coordinator
does not.

If you do not know the transaction, ask for the transactions of an actor or of
a pull request, those that have ended included:

```bash
tfbraid status -actor agent:claude              # started, recovered, or released by it
tfbraid status -pr owner/repo#12 -since 90d     # of the pull request
tfbraid status -actor human:alice -json
```

Each line has the ID for `show`, the status, the pull request, who started it,
the head commit, when it was created and changed last, and with `-actor` the
role: `started`, `ran_recover`, or `ran_release`. The last two say which command
was run, not that it got through: the status says what became of it. Listed is what holds or waits,
however old, and what changed since `-since` (28 days); the first line says the
time.

**A name is no proof of identity.** `-actor` is what the job said, by default
`human:` and `GITHUB_ACTOR` or `USER`, or `agent:` and `GITHUB_ACTOR` where that
login ends in `[bot]` (the GitHub Action names them alike), and whoever can write the coordinator
can write any name. Set it in your workflows, for `apply`, `land`, `rollback`,
`reconcile -apply`, and `recover`, and treat it as a label. For who approved
what, take the commit and the plan digest from `approval_checked` in `show`
and hold them against the reviews of the pull request.

Not found by name: an earlier attempt of a transaction that somebody else
retried, a run that waits or was refused before it reserved anything, whoever
ran `land`, a recovery by a version up to v0.2.8, which recorded nobody, and a
`recover` that lost the race against the apply that it meant to take over, where
that apply then committed; `show` still has that one.

**Which rights on the bucket.** tfbraid has no roles of its own; give them to
the jobs with the policy of the bucket or of their IAM roles. This is for S3; the same
for Google Cloud Storage is under [The coordinator](coordinator.md#a-coordinator-in-google-cloud-storage), and so is
that for [Azure Blob Storage](coordinator.md#a-coordinator-in-azure-blob-storage) and for
[Postgres](coordinator.md#a-coordinator-in-postgres).

| Who | On the prefix of the coordinator |
|---|---|
| Audit: `status`, `show`, `export`, `mode` | `s3:GetObject`, `s3:ListBucket` |
| Plan, and `reconcile -dry-run` | the same; and `s3:PutObject` on `digest-key.json` alone, if a plan may create the key before anything was applied |
| Apply, land, rollback, recover, reconcile, `mode aggressive` | `s3:GetObject`, `s3:PutObject`, `s3:ListBucket` |

Reading the coordinator includes the key of the digests and the IDs of
objects, so give the audit role to people and jobs that may see those.

**The log of the job** (standard error of tfbraid). It is the only place
that has what the engine itself printed: the output of a plan or an apply,
its error messages, the output of a provisioner. tfbraid keeps that text out
of every report, because it can hold secrets and text of the change. The same
goes for names in the `error` of a report: where a file, a submodule, a module,
or a value of a settings file is what is wrong, the report says what to do and
"(named in the log of this run)", and the log has the name.
In GitHub Actions the log is the output of the step that ran tfbraid: open the
run under Actions, and there the job of the plan or the apply, not one that
only posted the comment. At a terminal it is what tfbraid printed beside the
report: with `-json`, the report is on standard output and the log on standard
error.

The GitHub Action adds a line of its own when the command has ended, with the exit code,
the result, the transaction and its status, and for `reconcile` the counts of the report:

```
tfbraid land: ended with exit code 0, result ok, transaction 01MAQBVGRQEW8DYRZNT5H5C3KE LANDED
tfbraid reconcile: ended with exit code 0, result ok, checked 12, drifted 0, repaired 0, config_differences 0, applied 0, skipped 0
```

Up to v0.4.1 the log of a step that succeeded does not say this: there it is only in the
summary of the job.

How to read it: a line that begins with `tfbraid:` or `tfbraid <command>:`
is tfbraid's own, and is one message. Text that tfbraid passes on, which is
what an engine, a program that the engine started, or git printed, comes
only as the later lines of an error, and each of those lines begins with
two spaces and a bar (`  | `), whatever it says. tfbraid reads all output of
the engine through pipes and prints none of it otherwise. A name that the
change chose (a file, an address, the source of a module) stands on the
line of the message that names it, with every line break and control
character written as an escape such as `\n`; the names of files, modules,
sources, and providers are in quotes as well, but for those in an error of a
library that tfbraid passes on. So a line of the first kind
was not written by a file name or by a provisioner.

That holds for what goes through tfbraid. Code of the change that runs in
the job runs as the same user, and can write to the output of the job by
itself, past tfbraid. Against the commit that is applied the log is
therefore only as good as the coordinator is (below): it serves against
mistakes, and for a job that only plans.

Where a commit is refused for what it contains, the report names the rule
and the file, and the log adds the detail: which block of an override file,
where a link points. Before the engine applies anything, an apply, a
rollback, and a repair of reconcile print what they run with:

```
tfbraid: applying as transaction 01MAQBVGRQEW8DYRZNT5H5C3KE:
tfbraid:   head commit 4195a9985f4bd3e6ed4957acf412edefd1032f59, tree 92f007af6f4b6b8f2b827672b62f9d7c74284520
tfbraid:   base commit 4aa325c8b3938084b65f5661eb260f8a4fad5122
tfbraid:   the digest given is sha256:7587...39aa; the digest of the plan is sha256:7587...39aa
tfbraid:   engine opentofu 1.13.11
tfbraid:   provider "registry.opentofu.org/hashicorp/aws", version "6.1.0"
tfbraid:   module "net" from "git::https://example.com/org/net.git?ref=v1.2.3"
tfbraid:   (a source is printed without its user, without what follows a number sign, and with nothing of what follows a question mark but ref: each of these can hold a credential)
```

The source of a module is printed without the user information of its
address and without its query, except for `ref`, which says what was asked
for and is kept where it has the form of a branch, a tag, or a commit. The
last line is there when something was left out. A secret in the path of a
source is not known as one and is printed.

The providers are those that `init` selected for the commit, with their
versions, and the modules those that it downloaded. GitHub keeps the log of a
run for as long as the repository's setting for logs and artifacts says, 90
days unless it was changed.

**The report and the comment.** The JSON report of a command
([schema](../spec/report.schema.json)) has the result, the findings with their
codes and keys, the commits, the digest, and the transaction. A finding
`UNSUPPORTED` for content of a commit has the file as a key,
`cfg:file:<path>`: a changed backend block, an override file that names a backend, a name that a
private workspace needs for itself, a link on the way to the root module or
to the directory for a kept state. In the workflows of [GitHub Actions](github-actions.md) both files are
uploaded as an artifact of the run, and `retention-days` says how long that
copy exists: seven days for a plan and thirty for an apply in the examples;
set what you will want to look back over. The comment on the pull request
stays, and GitHub keeps the earlier versions of a comment that was replaced,
under "edited".

**The coordinator** has the record of every transaction, and tfbraid never
deletes it:

- the transaction: kind, status, who ran it (`actor`), the pull request, the
  base and head commits, the plan digest, the engine with its version, the
  keys that it reserved;
- what it wrote: for each address the action, keyed digests of the object
  before and after, the paths of the attributes that changed, and how it went
  (`applied`, `failed`, `not_started`, `in_doubt`);
- its journal, one event after the other: `journal_begun` and
  `journal_complete` around each attempt, `apply_start`, `apply_complete`,
  and `apply_errored` for each resource, with the ID of a created object,
  `approval_checked`, `write_planned` for each address that an attempt was
  about to write, with a keyed digest of what the state had there, and
  `journal_settled` where a run of recover ended with nothing in doubt;
- each run of an apply and how it ended (`attempts`), and each run of
  reconcile (`verifications`).

The record is written by the job that applies, with the credentials of that
job, and the code of the commit that is applied runs in the same job with the
same credentials. So the record is evidence against mistakes, and against a
job that only plans, whose role cannot write there. It is not evidence
against the approved commit itself, nor against whoever holds the role of
the applies: either can write a record.

`approval_checked` is written before the engine applies anything, and
nothing is applied if it cannot be stored. Its value is JSON: `by` is
`digest` or `auto-approve`, `head` and `base` are the commits, `tree` is the
tree of the head commit, `plan_digest` the digest of the plan that was
applied, `fetched` a keyed digest of what `init` fetched (the same value that
the plan digest covers), `inputs` the paths of the files outside git that the
attempt ran with (`-input`), never their content, and `epoch` the attempt. One is
written for each attempt, so a retry adds another.

The list that tfbraid decides on forgets a transaction a day after it ended
(see [what can be deleted](coordinator.md#what-can-be-deleted)). Its record stays: in
SQLite in the tables, in a bucket or a container as `tx/<id>/record.json`.

`tfbraid show <transaction>` prints all of that for one transaction. Here
is one whose apply failed in part:

```
transaction "01MARBCH3XHK8TW6MNSBE7XFE4"
  IDs of objects are withheld, as they can be secrets: -object-ids prints them
  from the registry: kind change, status PARTIAL, epoch 1
    actor agent "claude"
    pull request "acme/infra#12"
    base commit "02b658c7beb7f7d1e053c29e4e04553c7dee8864"
    head commit "91860de1b5746fb5cb2e801f786c131f274a58f5"
    plan digest "sha256:7219...a48e"
    engine "opentofu 1.13.11"
    state lineage "c205bc72-d177-1759-9e8e-8ab14761f8cf", serial 9 when it was read; log position 0 before that
    created 2026-12-26T04:57:45.162569851Z, last changed 2026-12-26T04:57:45.276910566Z
    footprint: 6 keys
      w "addr:terraform_data.a", changed "input", "output", reason "diff: update"
      w "addr:terraform_data.bad[\"x\"]", reason "diff: create"
      r "cfg:attributes[\"\"]", reason "attributes of a changed file"
      w "real:opaque", reason "terraform_data.bad[\"x\"] has a provisioner"
      c "real:terraform/terraform_data/*", reason "the policy has no rule for the type terraform_data"
      w "real:terraform/terraform_data/hmac:5f0c2e9a71d4b386", reason "id of terraform_data.a"
  journal: 9 events
    1  2026-12-26T04:57:45.165793159Z  "journal_begun"  id_key="epoch"  id_value="1"
    2  2026-12-26T04:57:45.166638621Z  "approval_checked"  id_key="approval"  id_value="{\"epoch\":1,\"by\":\"auto-approve\", ...}"
      approved by "auto-approve" for attempt 1: base commit "02b6...8864", head commit "9186...58f5", tree "966b...923b"
      plan digest "sha256:7219...a48e", what init fetched: nothing
    3  2026-12-26T04:57:45.16743296Z  "write_planned"  address="terraform_data.a"  action="update"  id_key="before@1"  id_value="hmac-sha256:0a53...784e"
    4  2026-12-26T04:57:45.168307884Z  "write_planned"  address="terraform_data.bad[\"x\"]"  action="create"  id_key="before@1"
    5  2026-12-26T04:57:45.20279846Z  "apply_start"  address="terraform_data.bad[\"x\"]"  action="create"
    6  2026-12-26T04:57:45.205318297Z  "apply_start"  address="terraform_data.a"  action="update"  id_key="id"  id_value=(withheld)
    7  2026-12-26T04:57:45.206145919Z  "apply_complete"  address="terraform_data.a"  action="update"  id_key="id"  id_value=(withheld)
    8  2026-12-26T04:57:45.207421384Z  "apply_errored"  address="terraform_data.bad[\"x\"]"  action="create"
    9  2026-12-26T04:57:45.210208072Z  "journal_complete"  id_key="epoch"  id_value="1"
  writes: 2 addresses
    "terraform_data.a"  update  applied  rollback reversible
      changed paths: "input", "output"
      keyed digest before "hmac-sha256:0a53...784e", after "hmac-sha256:df4c...2cfe"
    "terraform_data.bad[\"x\"]"  create  failed  rollback irreversible
      keyed digest before none (no object), after "hmac-sha256:ce61...376a"
  attempts: 1 run
    01MARBCHHYA7Z0DPJ313YCX8J0  change by agent  ended partial: began 2026-12-26T04:57:44.829047976Z, ended 2026-12-26T04:57:45.278741827Z
      queued 0s, planned 332.727326ms with 0 plans made again, applied 39.863582ms; footprint of 6, plan of 2
  reconcile put a difference down to it: none
```

(Digests, commits, and IDs of objects are shortened here; the command prints them whole.)

How to read it:

- The parts follow each other as they came to be: what was reserved, the
  journal, what was written and how each write ended, the runs, and what
  `reconcile` found afterwards. The journal is in the order of its numbers,
  which are the numbers of the events in the store. A retry adds another
  `journal_begun` with the next epoch and its events below it.
- The failed write is the one with `apply_errored` in the journal and
  `failed` under the writes. Why it failed is not here: the error of the
  engine is in the log of the job.
- An event is printed as it is stored, whatever its type. For
  `approval_checked` the line below it says the same again, decoded.
- A write without an outcome (`no outcome recorded`) is of an apply that has
  not ended, or whose process was killed: see
  [a job that died](troubleshooting.md#a-job-that-died).
- The writes are those that were recorded last: a retry or `recover` replaces
  the list.
- A line that begins with `note` says what is not there, or is not as it
  looks:

  | Note | Meaning |
  |---|---|
  | `FORGOTTEN` | The registry forgot the transaction, a day after it ended. Its lines begin with `from the history`, which has no lease, inputs, or landing commit: SQLite does not keep them, the others have them in `tx/<id>/record.json` |
  | `NO_RECORD` | The transaction was reserved or applied, and its record was removed, as by a lifecycle rule. What is left is shown |
  | `NEVER_RESERVED` | Only runs name this ID, and none of those listed applied anything: a blocked or refused run reported it |
  | `WAITING`, `TICKET_EXPIRED` | A run waits in the queue under this ID; or its place there has run out, and nothing waits |
  | `LEASE_OVER` | The process fell silent. The status is the one stored last, and the note says what the next reservation makes of it |
  | `INCOMPLETE` | A journal, a record of writes, or events that should be there are not |
  | `UNREADABLE` | A stored record is damaged and is left out; standard error names it |
  | `INVALID_UTF8` | A text has bytes that are no UTF-8 |

- Names that the change chose, such as an address with its instance key, the
  pull request, or the name of the actor, are in quotes, with a line break or
  a control character written as an escape such as `\n`. So a line of this
  output was not written by a name, as in the log of the job.
- A digest is keyed: it tells whether two objects are the same, and nothing
  about what they are. The paths of the attributes that changed are there.
- **The IDs of objects are withheld.** The coordinator has no attributes, but
  it has the ID of each object that the engine reported, and for some types the
  ID is itself a secret value. So neither the text nor the JSON prints an ID of
  the journal unless you give `-object-ids`. A key on a real object reads as in
  a report: with the ID for a type that the rules of the policy name, and with
  a keyed digest, `hmac:...`, for any other, the same in the report and here.
  The policy is that of the commit that `.tfbraid/config.yaml` is read from
  (see [Settings in the repository](settings.md#settings-in-the-repository)): `HEAD`, and in a job
  for a pull request the base of the pull request.
  You need `-object-ids` to find an object that an apply created, for instance
  to import or delete it. Do not put that output in a public place.
- Addresses are printed with their instance keys. If a change uses a generated
  value as a `for_each` key, it is in the address, as in every report.

`-json` prints the same as one JSON object
([schema](../spec/transaction.schema.json),
[example](../spec/examples/transaction.json)), with the notes under `notes`
and where the transaction comes from as `source`. The exit code is 0 if the
coordinator has anything under the ID, and 1 with a message if it has
nothing: check the ID, and that the command reads the coordinator that the
apply used, which `-coordinator` names or the root module `-dir` leads to. It
needs read access only: with S3, `s3:GetObject` and `s3:ListBucket` on the
prefix. A SQLite log is opened read-only and stays as it is; one that no
command of v0.2.0 or later has written to is an error that says what to do.

The pull request of `-pr` is compared exactly as `-pr` of the apply had it,
case and all.

With `-pr`, a run that was blocked or refused before it reserved anything is
not listed: the record of such a run has no pull request. Its ID is in the
report of that run.

Who ran `tfbraid recover` or `recover -release` for it is in the journal, as
`recover_run` and `release_run` with the name, who landed it as `land_run`,
and who accepted a loss for `reconcile` or an apply as `accept_loss`. Not in it: what the engine
printed.

`tfbraid status` shows the transactions that hold or wait for something,
`tfbraid recover -show <tx>` what the journal of one says about its
creations, and `tfbraid export` the rates.

**Without tfbraid** the same can be read from the store itself, for
instance on a machine that has no tfbraid of the version that wrote it. With
SQLite, which is `.terraform/tfbraid.db` in the root module unless you named
another file:

```bash
sqlite3 -header .terraform/tfbraid.db "
  SELECT id, kind, status, actor, pr_ref, head_sha, plan_digest, engine
  FROM transactions ORDER BY created_at DESC LIMIT 10"
sqlite3 -header .terraform/tfbraid.db "
  SELECT n, at, type, address, action, id_value
  FROM tx_events WHERE tx_id = '01MAQBVGRQEW8DYRZNT5H5C3KE' ORDER BY n"
sqlite3 .terraform/tfbraid.db "
  SELECT address, action, outcome FROM tx_writes WHERE tx_id = '01MAQBVGRQEW8DYRZNT5H5C3KE'"
```

In a bucket or a container, under the prefix of the coordinator: `registry.json` has the
transactions of the last day and all that hold something, and each
transaction has `tx/<id>/record.json` once the list forgot it,
`tx/<id>/events/<number>.json` for each event of its journal, and
`tx/<id>/writes-<epoch>.json` for what it wrote. The names under `records/`
are the time and the ID of each transaction that the list forgot. With S3:

```bash
aws s3 ls s3://my-bucket/tfbraid/v1/prod/tx/01MAQBVGRQEW8DYRZNT5H5C3KE/ --recursive
aws s3 cp s3://my-bucket/tfbraid/v1/prod/tx/01MAQBVGRQEW8DYRZNT5H5C3KE/events/00000002.json -
aws s3 cp s3://my-bucket/tfbraid/v1/prod/registry.json - | jq '.registry.txs[] | {id, status, head_sha, plan_digest}'
```

Reading needs `s3:GetObject` and `s3:ListBucket` on the prefix. Whoever can
read the coordinator reads the key of the digests with it, so give that to
people and not to the job of a plan beyond what it needs.

**Git.** The commits in a record are IDs: `git show <head>` is what was
applied, and the tree in `approval_checked` and in the log is
`git rev-parse <head>^{tree}`. If they agree, the configuration that ran is
the content of that commit. A branch that was deleted or rewritten since may
no longer have the commit; GitHub keeps the commits of a pull request under
`refs/pull/<number>/head`.

**The release of tfbraid** that ran. The action installs a binary only after
it has checked it against `checksums.txt` of the release and with
`gh attestation verify`, and its log says which it installed: see "Which
commit to pin" under [GitHub Actions](github-actions.md#github-actions), and
[Distribution](../DESIGN.md#distribution) for what the two checks prove.

**What is not recorded, on purpose.** No attribute of a resource: the log has
paths and keyed digests. The ID of an object is recorded, and for some types
the ID is itself a secret value: whoever can read the coordinator can read it. Nothing that an
engine printed, outside the log of the job. No state and no saved plan: they
are deleted when the command ends, unless you named a place to keep a state.
The source of a module in the log of an apply is printed without its user
and without its query but for `ref`, and the journal has only a digest of
it.

## Tracing

`plan`, `apply`, `land`, `rollback`, `recover`, and `reconcile` can send an
OpenTelemetry trace. It is off until the environment of the job names an
endpoint, and nothing in the repository can name one:

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT=https://collector.example.com:4318
export OTEL_EXPORTER_OTLP_HEADERS="authorization=Bearer%20$TOKEN"   # if the collector wants one
tfbraid apply -base origin/main -head "$COMMIT" -digest "$DIGEST"
```

**tfbraid sends OTLP as JSON over HTTP** (`http/json`), and no other protocol.
The specification's default for an unset protocol is protobuf; tfbraid sends
JSON all the same, so the receiver has to take it, as the OTLP receiver of the
OpenTelemetry Collector does on port 4318. Check this for a vendor's endpoint.

### Variables

These are read, and no other variable of OpenTelemetry. Where there is a form
with `_TRACES_`, such as `OTEL_EXPORTER_OTLP_TRACES_HEADERS`, it goes in place
of the other.

| Variable | What it does |
|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | the `http` or `https` URL of the collector; `/v1/traces` is added to its path |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | the URL of traces, used as it is |
| `OTEL_EXPORTER_OTLP_HEADERS` | `name=value,name=value`, a value percent-encoded. Not `Connection`, `Content-Encoding`, `Accept-Encoding`, `Expect`, `Proxy-Authorization`, `Proxy-Connection`, `Keep-Alive`, `TE`, `Trailer`, or `Upgrade`; `Content-Type`, `User-Agent`, and `Host` are tfbraid's |
| `OTEL_EXPORTER_OTLP_CERTIFICATE` | a file of PEM certificates; it alone is then trusted, for the collector and for an `https` proxy |
| `OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE`, `..._CLIENT_KEY` | the client certificate and its key, both or neither |
| `OTEL_EXPORTER_OTLP_COMPRESSION` | `gzip` or `none` (the default) |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | unset or `http/json`; with any other value nothing is sent |
| `OTEL_SDK_DISABLED` | `true` switches tracing off |
| `OTEL_TRACES_EXPORTER` | a list without `otlp`, such as `none`, switches tracing off |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | the name of the service, `tfbraid` by default, and other attributes of it. Where one entry of the list cannot be read, none of the list is sent |

The words of these values, such as `otlp`, `http/json`, and `gzip`, are matched
without regard to case. A value of `OTEL_TRACES_EXPORTER` or of the compression
that tfbraid does not know is one line of the log.

The spans and the headers go through the proxy that `HTTP_PROXY`,
`HTTPS_PROXY`, and `NO_PROXY` (or their lowercase forms) name, which has to be
an `http` or `https` proxy; a loopback address is never reached through one.
Without `OTEL_EXPORTER_OTLP_CERTIFICATE` the roots of the system are trusted.
`SSL_CERT_FILE` and `SSL_CERT_DIR` change these as for every TLS connection of
tfbraid, and are not checked against the checkout.

**Nothing is sent, and one line of the log says why,** if the endpoint is no
`http` or `https` URL, has a user or a password in it, the list of headers
cannot be read, or a file of TLS may not be used. The files have to be files of
the job: not one that a repository tracks, nor one in the checkout or the
workspace of the job, and it has to be readable and at most 1 MiB. They are read
before anything of the change runs. Where such a file is named, a command that
ends before it reads its settings sends no trace and says nothing about it.

**Time and failures.** The spans are sent once, after the report, within 5
seconds in all, whatever the environment says, over HTTP/1.1 and one
connection. Nothing is tried again and no redirect is followed. A failure is one
line of the log, which says how many of the requests were sent; the exit code
and the report are as without tracing. An interrupt or a signal to terminate
that arrives during the export ends it at once; one that ended the command
before leaves the export its 5 seconds. A command that is killed sends
nothing.

### What is in a trace

**One trace for a transaction.** The apply, the landing, and a recover of one
transaction are in one trace, though they run in different jobs. Its ID is a
hash of the transaction ID. Each command is a span of it (`tfbraid apply`,
`tfbraid land`), and they are children of a span that nobody sends: a backend
shows them side by side, and may say that the root span is missing. The times
come from the clock of each job, so where the clocks differ, the commands do
not line up exactly.

A `tfbraid plan` is not of a transaction yet: the ID in its report is never
registered. Its trace goes by the plan digest, and the apply that is given this
digest has a link to it. So does the trace of an apply without `-digest` and
`-auto-approve`, which only asks for the approval of its plan. A rollback is a
transaction of its own, with a link to the trace of the one that it undoes.

| Span | What it covers |
|---|---|
| `tfbraid <command>` | the command: `tfbraid.result`, `tfbraid.exit_code`, `tfbraid.writes`, `tfbraid.findings`, `tfbraid.findings.blocking`, `tfbraid.engine.name`, `tfbraid.engine.version`, `tfbraid.resources.omitted`, `tfbraid.rollback.reverts` |
| `plan` | the plan, which an apply and a rollback make again |
| `reserve` | the reservation, with the time in the queue |
| `apply` | the engine applying the plan |
| `resource` | one resource of it: `tfbraid.resource.address`, `tfbraid.resource.type`, `tfbraid.resource.action` |
| `commit` | writing the state to the backend |

Every span has `tfbraid.command`, and `tfbraid.transaction.id` where the report
of the command names a transaction. `land`, `recover`, and `reconcile` without
`-apply` have the span of the command only.

A span holds no attribute value and no ID of a resource, and no text that the
engine printed. An address has its modules, type, and name, and a number of
`count`; a key that is a string, such as `["alice@example.com"]`, is replaced by
a keyed digest of it, `[hmac:…]`, the same for the same key on every resource
of every command that has the same coordinator. The names of modules and
resources are sent as they are. `(withheld)` stands for an address that cannot
be read, for a type that is no plain word, and for a key where there is no
digest key. At most 10,000 resources have a span, and
`tfbraid.resources.omitted` counts the others.

### What a trace is not

**A trace is no evidence.** Its IDs are computed from transaction IDs and plan
digests, which comments on pull requests show, so whoever can write to the
backend can add spans to the trace of a transaction. What happened is in the
journal ([Finding out what happened](#finding-out-what-happened)).

A token of the collector in `OTEL_EXPORTER_OTLP_HEADERS` is a variable of the
job like any other: the engine and the code of the change can read it. Give a
job that plans no token, or one of its own that can only write. With
[`plan -isolate`](isolation.md#running-the-engine-apart) the engine gets no
`OTEL_` variable, unless `-isolate-env` names it.
