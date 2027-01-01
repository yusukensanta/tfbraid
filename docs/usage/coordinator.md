# The coordinator

Part of [Using tfbraid](../usage.md). Where the coordinator can be, what it needs, and what of it can be deleted.

Processes find each other through the coordinator.

| Where the jobs run | Coordinator | Needs |
|---|---|---|
| CI with separate runners | `s3://bucket/prefix` | `s3:GetObject`, `s3:PutObject`, `s3:ListBucket`; conditional writes |
| CI with separate runners | `gcs://bucket/prefix` | a role with the permissions [below](#a-coordinator-in-google-cloud-storage). Tried with an emulator only |
| CI with separate runners | `azblob://account/container/prefix` | a role with the rights [below](#a-coordinator-in-azure-blob-storage). Tried with an emulator only |
| CI with separate runners, without object storage or with many changes at once | `postgres://host:port/database/schema` | a database, and a role with the rights [below](#a-coordinator-in-postgres). Tried with PostgreSQL 16 and 18 on one machine, and with no managed service |
| One machine | `sqlite:/path/to/log.db` | a local disk |

The state bucket with its own prefix is a good place. With S3, plan needs read
access only: see "Commands that only read" below. Do not expire objects under
the prefix with a rule for the whole prefix:
see [what can be deleted](#what-can-be-deleted).

Without `-coordinator`, `TFBRAID_COORDINATOR`, and `coordinator` in the file
of [the settings](settings.md), tfbraid puts the coordinator beside the state. It reads the backend block
of the root module on the base branch:

| Backend block | Coordinator |
|---|---|
| `s3` with `bucket` and `key` written out | `s3://<bucket>/tfbraid/v1/<key without .tfstate>` |
| `local`, or none | `sqlite:<root module>/.terraform/tfbraid.db` |
| anything else | none: set `coordinator` |

"Anything else" includes a bucket or key that comes from `-backend-config` or a
variable, a `local` backend with a `path`, a `cloud` block, a `state_store` block,
which keeps the state with a provider, and a root module that the base
branch does not have yet. Every command but plan then stops and says so; plan goes on without a forecast. The S3 coordinator is opened with the region
and credentials of the environment, not with those of the backend block.

## A coordinator in Google Cloud Storage

```bash
tfbraid plan -base origin/main -coordinator gcs://my-bucket/tfbraid/v1/prod
```

Write `gcs://`, as Terraform calls its backend; `gs://` is refused. tfbraid does
not derive this coordinator from a `gcs` backend: name it, with `-coordinator`,
`TFBRAID_COORDINATOR`, or `coordinator` in the file of [the settings](settings.md). **It was tried with an
emulator (fake-gcs-server) and not on a real bucket.** The roles and settings
here follow the documentation of Google and were not tried on a real bucket
either. Try it with a state that does not matter first.

**The bucket:**

- *No retention policy, no default hold, and no object retention* on the
  objects of the coordinator: they are replaced all the time. A command that
  writes refuses a registry that is under one. If the bucket of the state has
  one, use another bucket.
- *Uniform bucket-level access*, for the conditions in the roles below.
- *Soft delete* can stay on. It is the way back if somebody deletes the log. The
  bucket pays for each replaced copy for as long as it is kept.
- *No public access.* Reading the coordinator includes the key of the digests.
- A default encryption key of the bucket (Cloud KMS) needs nothing from tfbraid.
  Keys that the client has to send are not supported.

**The roles.** Make custom roles with these permissions and bind them on the
bucket:

| Who | Permissions |
|---|---|
| Audit: `status`, `show`, `export`, `mode` | `storage.objects.get`, `storage.objects.list` |
| Plan, and `reconcile -dry-run` | the same; and `storage.objects.create`, with the condition below, if a plan may create the key for digests before anything was applied |
| Apply, land, rollback, recover, reconcile, `mode aggressive` | `storage.objects.get`, `storage.objects.list`, `storage.objects.create`, `storage.objects.delete` |

- `storage.objects.delete` is what Google Cloud Storage asks for to *replace* an
  object. tfbraid deletes nothing. But whoever has that role can delete the log,
  so give it to the job that applies and to no other.
- The condition for the plan, in a binding of its own:
  `resource.name == "projects/_/buckets/my-bucket/objects/tfbraid/v1/prod/digest-key.json"`.
- The other permissions can be limited to the prefix with
  `resource.name.startsWith("projects/_/buckets/my-bucket/objects/tfbraid/v1/prod/")`,
  but not `storage.objects.list`: whoever may list sees the names of all objects of the
  bucket. Bind it without the condition, or use a bucket for the coordinator alone.

**The credentials** are the Application Default Credentials: the file that
`GOOGLE_APPLICATION_CREDENTIALS` names; else, if it is there, the file that
`gcloud auth application-default login` writes,
`$HOME/.config/gcloud/application_default_credentials.json`, and on Windows
`%APPDATA%\gcloud\application_default_credentials.json` (`CLOUDSDK_CONFIG` is not
read); else those of the machine from its metadata server. In GitHub Actions, run
[google-github-actions/auth](https://github.com/google-github-actions/auth) with
workload identity federation after the checkout and before tfbraid. It writes a
file `gha-creds-….json` into the checkout; add `gha-creds-*.json` to `.gitignore`.
tfbraid refuses a file that git tracks, or that is reached through a link that git
tracks (see [below](#credentials-in-the-repository)). The variables of the backend of Terraform,
such as `GOOGLE_CREDENTIALS` and `GOOGLE_BACKEND_CREDENTIALS`, are not read for the
coordinator.

**Limits.** Google Cloud Storage takes about one write a second of one object, and
every reservation, apply, and landing changes the list of transactions of its
state. tfbraid waits and tries again, for a minute or a little more. So a few applies at the
same moment take some seconds longer; many in a row are too much for it. Give
each state a coordinator of its own.

**`-isolate`.** With `-isolate` the engine is given the variables that begin with
`GOOGLE_`, and with `-isolate-env` and `-isolate-file` whatever you name. So the
code of the change has what those credentials may do, the coordinator included,
if they lead to it from there. Give a plan credentials that may only read.
`-isolate-credentials` is for AWS, and is an error with this coordinator.

**An emulator.** `STORAGE_EMULATOR_HOST`, which the libraries of Google read as well, takes
one on this machine in place of Google, without credentials, and the log says so. Another
address is an error. If a job sets it for something else, unset it for tfbraid.

## A coordinator in Azure Blob Storage

```bash
tfbraid plan -base origin/main -coordinator azblob://myaccount/tfstate/tfbraid/v1/prod
```

The address has the name of the storage account, the container, and a prefix.
`azurerm://` and `https://` are refused. tfbraid does not derive this coordinator
from an `azurerm` backend: name it, with `-coordinator`, `TFBRAID_COORDINATOR`, or
`coordinator` in the file of [the settings](settings.md). **It was tried with an emulator (Azurite) and
not on a real storage account.** The roles and settings here follow the
documentation of Microsoft and were not tried either. Try it with a state that
does not matter first.

**The container** has to exist. tfbraid does not make it.

- *No policy for immutable storage and no legal hold*: the objects of the
  coordinator are replaced all the time. A command that writes refuses a
  container with either. If that of the state has one, use another container.
- *No leases* on the objects of the coordinator, as a backup or another tool can take
  them. A command that writes ends with an error if `registry.json` has one when it
  starts. Later it waits for a lease to end, for about half a minute, and then ends with an error that says
  so. If that is an apply that has begun, it ends with exit code 4: its resources are
  changed, and `tfbraid recover` settles the transaction once the lease is gone.
- *Soft delete and versioning* can stay on. They are the way back if somebody
  deletes the log, and you pay for each replaced copy for as long as it is kept.
- *No public access.* Reading the coordinator includes the key of the digests.
- *The public cloud of Azure only*, by the address `<account>.blob.core.windows.net`.

**The roles.** Make custom roles with these rights and assign them on the
container. All begin with `Microsoft.Storage/storageAccounts/blobServices/containers/`:

| Who | Data actions | Actions |
|---|---|---|
| Audit: `status`, `show`, `export`, `mode` | `blobs/read` | none |
| Plan, and `reconcile -dry-run` | the same; and `blobs/add/action`, with the condition below, if a plan may create the key for digests before anything was applied | none |
| Apply, land, rollback, recover, reconcile, `mode aggressive` | `blobs/read`, `blobs/write`, `blobs/add/action` | `read`, to see whether a policy keeps blobs from being replaced |

- The built-in role *Storage Blob Data Reader* has what the first line needs. *Storage Blob
  Data Contributor* has what the last one needs and can delete as well, which
  tfbraid never does.
- The condition for the plan, on the assignment of a role that has `blobs/add/action`:

  ```
  (
   (
    !(ActionMatches{'Microsoft.Storage/storageAccounts/blobServices/containers/blobs/add/action'})
   )
   OR
   (
    @Resource[Microsoft.Storage/storageAccounts/blobServices/containers/blobs:path] StringEquals 'tfbraid/v1/prod/digest-key.json'
   )
  )
  ```

  The first part is needed: without it the condition holds for reading as well, and the plan could
  read nothing but the key.

**The credentials** come from the environment, by one of these ways. The log says
which one was taken:

| Where | Set |
|---|---|
| GitHub Actions | the permission `id-token: write`, `AZURE_TENANT_ID`, and `AZURE_CLIENT_ID` |
| Kubernetes with workload identity | nothing: `AZURE_FEDERATED_TOKEN_FILE` and the other two are there |
| Another CI | `AZURE_TENANT_ID`, `AZURE_CLIENT_ID`, and `AZURE_CLIENT_SECRET` |
| A virtual machine in Azure with a managed identity | nothing, or `AZURE_CLIENT_ID` for one that you assigned |
| Your own machine, after `az login` | `AZURE_TOKEN_CREDENTIALS=AzureCLICredential` |

```yaml
permissions:
  id-token: write
  contents: read
env:
  TFBRAID_COORDINATOR: azblob://myaccount/tfstate/tfbraid/v1/prod
  AZURE_TENANT_ID: ${{ vars.AZURE_TENANT_ID }}
  AZURE_CLIENT_ID: ${{ vars.AZURE_CLIENT_ID }}
```

- The application needs a federated credential for the repository, as for
  [azure/login](https://github.com/Azure/login). tfbraid does not need that action: it asks
  GitHub for a token itself, and for a new one when the first ends.
- A secret or a token file goes before the token of GitHub. The two together are an error.
- The login of `az` is taken only where the variable asks for it, and never with `plan -isolate`.
- A token file and `az` must not be files of the repository, and nothing in the directory with the
  settings of `az` (`AZURE_CONFIG_DIR`, or `~/.azure`) may be, nor a link on the way to it
  ([what the command answers](#credentials-in-the-repository)).
- Shared keys, connection strings, signatures (SAS), and certificates are not supported. The
  variables of the backend and the provider of Terraform (`ARM_*`) are not read for the coordinator.

**`-isolate`.** The engine is given the variables that begin with `ARM_` and `AZURE_`,
`AZURE_CLIENT_SECRET` included, and it can reach the metadata service of the machine. So the
code of the change has what those may do, the coordinator included. Give a plan an identity
that may only read. It is not given the variables by which a job asks GitHub for a token.
`-isolate-credentials` is for AWS, and is an error with this coordinator.

**An emulator.** `TFBRAID_AZBLOB_EMULATOR=https://127.0.0.1:10000` takes one on this machine in
place of Azure, by https and an address of loopback. Azurite needs `--oauth basic`, `--cert`, and
`--key`, and `SSL_CERT_FILE` makes tfbraid trust its certificate on Linux. It protects nothing.

**What only a real account shows,** and nobody has seen yet: the status that Azure gives for a blob
that is already there, for a version that no blob has, and for a version where there is no blob;
whether a token for the one account is given and taken by each of the ways; and the roles above
with their condition. [ADR 0013](../adr/0013-azure-blob-over-the-rest-api.md) has what is expected and how that is known.

## A coordinator in Postgres

```bash
tfbraid plan -base origin/main -coordinator postgres://db.example.com/infra/tfbraid_prod
```

The address has the host, the port if it is not 5432, the database, and a schema,
and nothing else. **An address with a user, a password, or an option is refused,**
and no message repeats it: an address is printed in logs and in the comment of a pull
request. `postgresql://` and a connection string of words (`host=... user=...`) are
refused too. tfbraid does not derive this coordinator from a `pg` backend: name it,
with `-coordinator`, `TFBRAID_COORDINATOR`, or `coordinator` in the file of
[the settings](settings.md).

- The host is a DNS name in lower case, an IPv4 address, or an IPv6 address in
  brackets. One host: no list, and no socket of the machine.
- The schema begins with a lower-case letter and has lower-case letters, digits, and `_`,
  63 characters at most, and does not begin with `pg_`.
- **One schema is one coordinator, for one state.** Give each state, and each
  workspace, a schema of its own. Nothing else belongs in the schema.

**It was tried with PostgreSQL 16.16 and 18.7 on one machine**, with a password,
and TLS with 16.16 only, and not with a managed service (RDS, Cloud SQL, Azure Database, Aurora,
or another), not with a pooler such as PgBouncer between tfbraid and the
server, not with a failover, not on Windows, and not with a server that is compatible
with Postgres without being it. A standby was tried for a plan only. Try it with a state that does not matter first.
[ADR 0016](../adr/0016-a-coordinator-in-postgres.md) has the reasons for what follows.

**Who connects.** tfbraid reads what `psql` reads, from the environment of the job:

| Variable | What it is |
|---|---|
| `PGUSER` | the role. Without it, the name of the user of the operating system |
| `PGPASSFILE`, or `~/.pgpass` | a file with the password, in the form `host:port:database:role:password`. **Prefer it**: a file is not passed on to every program that the job starts |
| `PGPASSWORD` | the password, where a file is not possible. It is in the environment of everything that the job starts, the engine and its providers included (see `-isolate` below) |
| `PGSERVICE`, with `PGSERVICEFILE` or `~/.pg_service.conf` | a service, for the role (`user`) and its password (`password`). Its host, port, database, and `sslmode` are not taken: those of the address are. Its `options` and what it sets for the session are dropped. An entry that names a file or another service (`passfile`, `sslrootcert`, `sslcert`, `sslkey`, `sslcrl`, `sslcrldir`, `servicefile`, `service`) is refused: name files with the variables |
| `PGSSLROOTCERT`, or `~/.postgresql/root.crt` | the certificates of the authorities that vouch for the server, where the roots of the system do not |
| `PGSSLCERT` and `PGSSLKEY`, or `~/.postgresql/postgresql.crt` and `.key` | a certificate of the client, where the server asks for one |

- None of these files may be a file of the repository, nor a link on the way to
  it: a change could have put it there. The command stops, lists the five
  variables, and names the file ([what it answers](#credentials-in-the-repository)). A path that is not whole is taken from the
  directory in which tfbraid runs, as `psql` takes it, and is compared as that
  file.
- The file with the password must have the mode 600 (`chmod 600`), as libpq asks:
  one that its group or others can read or write is refused, where libpq
  would ignore it. Not on Windows.
- On Windows the usual places are `%APPDATA%\postgresql\pgpass.conf`,
  `.pg_service.conf`, `root.crt`, `postgresql.crt`, and `postgresql.key` in the
  same directory; a `.pg_service.conf` of the home directory is taken where
  that directory has none. Nothing of this was tried on Windows.
- A certificate of the client at its usual place counts only with its key, and
  a file for TLS at its usual place only if it is there.
- `PGHOST`, `PGPORT`, `PGDATABASE`, `PGSSLMODE`, and `PGOPTIONS` change nothing: the
  address says where, and tfbraid says how.
- In GitHub Actions, write the password from a secret into a file under
  `$RUNNER_TEMP`, with mode 600, and set `PGPASSFILE` to it. Give the plan job a role
  of its own, with the rights of a plan.

**TLS.** The connection is encrypted, and the certificate of the server is checked
against its name in the address (`sslmode=verify-full` of libpq), always. There is no
setting that makes it weaker, and `PGSSLMODE` is not read. So the server needs a
certificate for the name that the address has, and the job needs the authority that
signed it: the roots of the system are enough for most managed services that have a
public certificate, and `PGSSLROOTCERT` names a file where they are not. An IP address in
the address needs a certificate for that address. The one exception is an address of
loopback written as a number, `127.0.0.1` or `[::1]`: it is the same machine, and the
connection has no TLS. `localhost` is a name, and gets TLS.

Without TLS nothing says who listens at the port. So at a loopback address the
role proves itself with SCRAM (`scram-sha-256` in `pg_hba.conf`) and in no
other way, whatever `PGREQUIREAUTH` says: with it the password does not leave
tfbraid, and the server must know it too. A server there that asks for the
password itself (`password`), for its MD5 hash (`md5`), or for nothing (`trust`)
is refused. Give the role a password, with `password_encryption =
scram-sha-256`, which is the default since PostgreSQL 14.

**The tables.** With separate roles for the jobs, which is the safer setup, the
owner of the schema makes the tables once, with the file
[`schema.sql`](../../internal/coord/postgres/schema.sql) of the version of
tfbraid in use, and the roles of the jobs create nothing:

```bash
psql -v ON_ERROR_STOP=1 -1 -c 'CREATE SCHEMA tfbraid_prod' -c 'SET search_path TO tfbraid_prod' -f schema.sql
```

tfbraid makes them itself only for a setup in which **one role does everything**,
because whoever makes a table owns it: the owner may rewrite and drop it, and no
other role may read it until somebody grants that.

- A command that writes (an apply, a land, ...) makes the schema if it is
  missing, and the tables if the schema has none, when its role may.
- A plan makes the tables, to hold the key for its digest, only in a schema
  that is there and that its role owns, and says so on standard error: `there
  was no log at postgres://..., and this plan made one`. It never makes a
  schema, and makes nothing in a schema of another role, whatever it may
  create: the tables of the registry would belong to the least trusted job. It
  then goes on without a digest, until the tables are there.
- So for one role: `CREATE SCHEMA tfbraid_prod AUTHORIZATION tfbraid`, once,
  and the first plan has a digest to approve.
- A plan at a standby, or at a server in recovery, writes nothing and goes on:
  with the key if the primary has one, else without a digest.

With separate roles, the roles get no more than this. The names are examples; three roles are
three jobs, and one role with the rights of an apply is enough where one job does
everything:

<!-- the rights in Postgres -->
```sql
GRANT USAGE ON SCHEMA tfbraid_prod TO tfbraid_audit, tfbraid_plan, tfbraid_apply;
GRANT SELECT ON ALL TABLES IN SCHEMA tfbraid_prod TO tfbraid_audit, tfbraid_plan, tfbraid_apply;
GRANT INSERT ON tfbraid_prod.secrets TO tfbraid_plan, tfbraid_apply;
GRANT INSERT ON tfbraid_prod.tx_events, tfbraid_prod.verifications, tfbraid_prod.attempts TO tfbraid_apply;
GRANT INSERT, UPDATE ON tfbraid_prod.registry, tfbraid_prod.transactions, tfbraid_prod.leases TO tfbraid_apply;
GRANT INSERT, DELETE ON tfbraid_prod.registry_swaps, tfbraid_prod.tx_keys, tfbraid_prod.tx_writes TO tfbraid_apply;
```

| Role | Commands | May |
|---|---|---|
| `tfbraid_audit` | status, show, export, `mode` alone, `reconcile -dry-run`, `recover -show` | read |
| `tfbraid_plan` | plan | read, and store the key for digests once |
| `tfbraid_apply` | apply, land, rollback, recover, reconcile, `mode aggressive` | read and write; it cannot delete a transaction, an event, a verification, or an attempt |

- Each role also needs `CONNECT` on the database, which every role has unless
  you took it away, and a line in `pg_hba.conf` or what the service has in its place.
- No role of a job needs to own anything, to create anything, or to be a superuser.
- `tfbraid_plan` can read the key for digests, as every role here can. Who has
  the key and may write to the pull request can make a digest that passes for an
  approved one, so the role of a plan is no role for code that nobody reviewed:
  see `-isolate` below.
- The server needs nothing special: the default isolation level, no extension.
  A command opens four connections at most, and one more when it looks for a
  write whose answer was lost.

**What tfbraid sets** for its sessions, whatever the server or the role has: the
search path is the schema and nothing else; a transaction has the isolation level
`READ COMMITTED`; a statement, a wait for a lock, and a transaction that stands idle
end after 30 seconds; `synchronous_commit` is on. A job that is stopped in the middle
of a change therefore holds nothing in the database for longer than that. Commands that
only read open sessions that only read.

**When the answer to a write is lost.** A connection can break after tfbraid sent
a commit and before the answer came. tfbraid then connects again and looks: the
change of the list of transactions is found by a mark that it left, and the command goes on, or it is not there,
and the command says that nothing was stored. It has ten seconds to connect, and
then waits for up to 45 seconds until the server has ended what was left of the
first connection, which the server does after 30. Where the server cannot be
reached or does not answer in that time, the command ends with `the answer of Postgres to the commit
did not come, so it cannot be told whether this was stored`. That is what it means: look
with `tfbraid status` and `tfbraid show <tx>` before you run anything again, and
run `tfbraid recover <tx>` for a transaction that an apply left behind.

**Errors.** A report and the comment of a pull request have what tfbraid was doing
and the code of the error (`SQLSTATE`), such as `42501, the role lacks a right`, and
never the text of the server, which names roles and tables. The log of the run, on
standard error, has that text, with the role, the database, and the host. No message has
a password.

**`-isolate`.** The engine is given none of the variables above, and none of the
files: its home directory is empty. So the code of the change has no password
for the database. It has the network of the job, though: a server that lets a role in
without a password, by the address of the client, lets that code in too. Ask for a
password or a certificate. Without `-isolate`, the engine and its providers inherit the
environment of the job, with `PGPASSWORD` if it is set, and can read the files, as they
can with the credentials of a cloud. `-isolate-credentials` is for AWS: it changes
nothing here, and does not try whether the engine reaches the database.

**Deleting.** tfbraid deletes no transaction and no history. Everything of one
coordinator is in its schema: keep it as long as the state, back it up with the
database, and drop the schema when the state or the workspace is gone
([What can be deleted](#what-can-be-deleted)). Do not delete rows by hand: a
transaction that holds a reservation needs its journal.

**Messages of the setup:**

- `The schema has no tables of tfbraid, and the role of this command may not make
  them`: the owner runs `schema.sql`, as above.
- `the log has schema version N, and this tfbraid knows version 1: a newer tfbraid
  wrote it`: use that version in every job. There is one version of the tables so far,
  and nothing that brings an older one to a newer one.
- `the schema has a table meta that is not of tfbraid`: something else uses the
  schema. Give tfbraid one of its own.
- `the table registry has no row: it was deleted`: every command stops, a plan
  too, because it could not see a conflict. Restore the row from a backup.

## Credentials in the repository

For each coordinator the files that say as who tfbraid works must not be of the
repository, since a change could have made them: for AWS the files with
[settings](settings.md#settings-in-the-repository), and for the others the files that
the sections above name. The command stops before it opens the coordinator, and the
log names the file. `plan`, `apply`, `rollback`, and `reconcile` answer with a report:
`blocked`, exit code 3, with the finding `SETTINGS_IN_REPOSITORY`, the next action
`ask_human`, and as its key the file, or the directory or link, where the repository
of the root module has it. The other commands end with an error, exit code 1.

## Workspaces, and one coordinator for each state

A coordinator is for one state. When tfbraid derives it, every
workspace but `default` gets its own, so that changes to different workspaces
do not wait for each other and `land -pr` finds the transaction of the selected
workspace:

| Backend block | Coordinator of the workspace `<name>` |
|---|---|
| `s3` | `s3://<bucket>/tfbraid/v1/<key without .tfstate>/workspaces/<name>` |
| `local`, or none | `sqlite:<root module>/.terraform/tfbraid-<name>.db` |

The workspace is the one that the engine would use: `TF_WORKSPACE`, else what
`terraform workspace select` chose in the root module, else `default`. A name
with two dots in a row gives no coordinator: set `coordinator`.

What `workspace select` chose is the file `.terraform/environment` of the root module,
which the engine writes and git does not track. tfbraid reads it as it lies in the
checkout. The directory `.terraform` belongs to the job and not to a commit: where the
commit that is checked out has an entry of that name in the root module, a file, a
directory, or a link, every command that derives the coordinator ends with an error
that names it, before it reads the workspace or opens a coordinator, also where
`TF_WORKSPACE` is set. The rule looks at the commit that is checked out: a `.terraform`
that is only staged counts as a directory of the job. `plan` and `apply` end with this
error and exit code 1, before a report is made. With a coordinator that is named, they
give the `UNSUPPORTED` report with exit code 5 for such a commit, as before. Take the
entry out of the repository, or name the coordinator.

A coordinator that you name, with `-coordinator`, `TFBRAID_COORDINATOR`, or
`coordinator` in the file of [the settings](settings.md), is used as it is, whichever workspace is
selected. **If you use workspaces and name the coordinator, give each workspace
its own**, for example `TFBRAID_COORDINATOR=s3://my-bucket/tfbraid/v1/app/$TF_WORKSPACE`.
The same goes for several root modules.

**One coordinator is for one state.** tfbraid compares the lineage of the
state, the ID that the engine gave it when it was created, with that of the
transactions in the coordinator. If they differ, or if there is no state where
there was one, plan, apply, rollback, and reconcile end with "the shared state
that this work tree reads is not the one that the coordinator is for", and
nothing is reserved or written. Then:

- Look first whether the job runs in the right directory and workspace, with
  the right backend and coordinator. An empty state usually means that one of
  them is wrong, or that the state was deleted: restore it.
- **Workspaces or root modules shared one coordinator.** Earlier versions
  allowed that. Before you upgrade, end what is in flight (`tfbraid status`
  must list nothing), then give each state a coordinator of its own, at a new
  place for each. The old one keeps the transactions of all of them and fits
  none: use it with `-coordinator` to look something up. If you have upgraded
  already, `tfbraid land` and `tfbraid recover` still work in the shared one
  and end what is in flight.
- **The state was created anew on purpose**, as with a workspace that was
  deleted and has the same name again. With nothing in flight:
  - Where tfbraid derives the coordinator, delete the old one: see
    [what can be deleted](#what-can-be-deleted). The next command makes a new
    one in its place.
  - Where you name it, name another. `coordinator` in the file is one for all
    workspaces, so with workspaces set `TFBRAID_COORDINATOR` in the job, with
    a place for each.

  That is for a person or a job of yours to do; there is no option that skips
  the check.

## Changing the backend

tfbraid refuses a pull request that changes where the state is kept
(`unsupported`): the state and the coordinator of a root module belong
together, and an apply would write a state that nobody else looks at. The same
holds for a file of the repository that the backend names, such as one of
`shared_config_files`: it can lead to another state, and start a program. You
change the backend by hand, on the base branch, while nothing is in flight:

1. **Stop every job that runs tfbraid** for this root module: plan, apply,
   land, reconcile, and rollback, until step 6. After the merge of step 4, a
   job with a new checkout initializes the new backend, whose state is still
   empty.
2. **End what is in flight**, in every workspace. `tfbraid status` must list
   nothing: land what is merged, roll back or merge and land what is applied
   and not merged, recover what is QUARANTINED.
3. **Keep the old backend initialized.** In a checkout of the base branch from
   before the change, run `terraform init`. If tfbraid derives the
   coordinator, note its place: the tables above give it for the old block.
4. **Merge a pull request that changes the block and nothing else.** It is
   merged without a plan or an apply by tfbraid, whose plan of it is
   `unsupported`; review it like any change.
5. **Move the state.** In the same checkout, pull the base branch and run
   `terraform init -migrate-state`. The engine asks whether to copy the state
   to the new backend, for workspaces as well: read what it asks, since not
   every backend has workspaces. Then `terraform plan` must show what it
   showed before, in every workspace; a plan that creates everything reads an
   empty state. The old state stays where it was: keep it as a backup under
   another name, or make it unwritable, so that no old checkout uses it.
6. **Take care of the coordinator**, before the jobs start again:
   - If you name it (`-coordinator`, `TFBRAID_COORDINATOR`, or `coordinator`
     in the file), it stays the same and nothing is to do.
   - If it is derived, the new block gives another place, or none (a backend
     other than `s3` and `local`, a `path`, a key that is not written out).
     The easy way is to keep the old one: set `coordinator` in
     `.tfbraid/config.yaml` to the old place, in the pull request of step 4.
     With workspaces, the file has one coordinator for all: use
     `TFBRAID_COORDINATOR` in the jobs, with one for each.
   - To move it from one place in a bucket or container to another of the same
     kind, copy every object below the old
     prefix to the new one before anything uses the new one
     (with S3, `aws s3 cp --recursive`); the workspaces are below the prefix of
     `default`. The objects do not name their place. A SQLite file is copied
     as a file while no command runs. There is no way from SQLite to one of the others.
   - A new, empty one works, too, since nothing is in flight. What is lost:
     strict mode, if `reconcile` had switched it on: the new one is aggressive;
     rollback and `land` of transactions from before, the causes that
     reconcile names, the rates, the check that a base is as new as the last
     landing, and every digest that was approved and not applied.
7. **Start the jobs again.** Open pull requests need nothing if the job checks
   out the merge with the base branch. In a job that checks out the branch of
   the pull request, the work tree still has the old block, and tfbraid ends
   with the error that the work tree has another backend configuration: bring
   the branch up to date.

To take a root module away altogether, first apply a pull request that deletes
its resources and keeps the backend block.

Upgrading: earlier versions derived one coordinator for all workspaces of a
root module. Before you upgrade, land or recover the transactions of every
workspace but `default` (`tfbraid status` lists them). One that is left is not
found at the new place: pass the old one, as in the first table, with
`-coordinator` to land or recover it.

On a runner that GitHub hosts, every job is a new machine, so a SQLite
coordinator would be empty in every job. Apply, land, recover, rollback, and
reconcile refuse it there; the [commands that only read](#commands-that-only-read) warn. If one job runs every tfbraid command, set
`TFBRAID_ALLOW_LOCAL_COORDINATOR=1`.

## Commands that only read

Plan, status, export, show, `mode` alone, `reconcile -dry-run`,
and `recover -show` reserve nothing and record nothing, and leave the coordinator
as it is. In a bucket or a container, read access is enough; in Postgres, `SELECT`. With SQLite, the file is opened
read-only: they do not bring a file of an older tfbraid to the form of their
own version, so looking at it locks nobody out.

- **The one exception** is the key for digests, which a plan creates if there
  is none and it may: without it a plan has no digest to approve. In a bucket or a container that
  is the object `digest-key.json`. With SQLite, a plan makes the file if it is
  not there, with the key and no transaction, and says so on standard error:
  `there was no log at sqlite:..., and this plan made one`. A plan that may not
  write goes on without a digest. In Postgres, a plan makes the tables if the
  schema has none and its role may, and stores the key if it may insert into the
  table `secrets`; it writes nothing else, in a session that only reads otherwise.
- **Where nothing was ever recorded**, also where only a plan ever was,
  `status`, `export`, `show`, `mode`, and `recover -show` end with exit code 1 and name the
  place in the log, instead of an empty list or rates of nothing. Plan and
  `reconcile -dry-run` go on and say it on standard error: `nothing was ever
  recorded at the coordinator ...`. If you see that where changes were applied
  before, the path or the prefix is wrong. For a new place, the first apply
  ends it.
- **`registry.json was deleted`** (S3, GCS, Azure Blob): the list of transactions is gone and
  `probe.json` shows that there was one. Every command stops, a plan too,
  because it could not see a conflict. Restore the object, without the field
  `index` if it has one ([Upgrading](upgrading.md), "from v0.2.7 or older", says why).
- **`the log has schema version ...`** (SQLite): an older tfbraid wrote the file
  and it does not have what the command reads. Any command of this version that
  writes, such as an apply or a land, brings the file to the new form. An older
  tfbraid refuses it from then on, so upgrade every job that uses the file
  first. Status and plan read the older form as it is.
- **`A process stopped while it wrote to the log`** (SQLite): run a command that
  writes, such as `tfbraid recover <tx>` for the transaction that was stopped.
- They do not test, as an apply does, that the bucket refuses a write whose
  condition fails.

## What can be deleted

Every command reads the list of transactions, `registry.json` in a bucket or a container. A
transaction that has ended leaves that list with one of the applies from 24
hours later on, so it stays small. A plan that was made from a state older
than that is made again. Nothing is lost by it: tfbraid keeps every
transaction in its history, and `rollback`, `reconcile`, `land`, `recover`,
`show`, and `export` find it there.

tfbraid never deletes the history. It is small, a few small files for each
transaction, so the safe choice is to keep it. If you want a lifecycle rule for
the bucket or the container, give it one of the prefixes below, never the prefix of the coordinator
itself:

| Under the prefix of the coordinator | May expire | What is lost |
|---|---|---|
| `registry.json`, `probe.json`, `digest-key.json` | **never**, however old | the reservations; the check that they are there; the comparison with every digest in the log |
| `tx/` | only after a time that no transaction holds its reservation for, and that you will not look back beyond: a year, not a month | see below |
| `records/` | not before `tx/`: give both the same rule, or none | the index of the transactions under `tx/`: one without its entry is missing where the history is listed, and nothing says so in `export`, `show -pr`, or a second `land -pr` |
| `verifications/` | after 90 days, if `tfbraid reconcile` runs on a schedule. The latest must stay: without it, reconcile takes every transaction for new | the drift repair rate of that time |
| `attempts/` | after the longest time that you give to `tfbraid export -since` | the block and conflict rates of that time |
| versions that are not current, in a bucket or container with versioning | at any time | nothing: tfbraid reads the current ones |

**`tx/` holds what is in use, too.** A transaction that still holds its
reservation has its journal and the record of its writes there, and a rule
goes by the age of an object, not by what it is for. Without them `recover`
does not find what was created, and a rollback is not possible. Before you
turn such a rule on, look at `tfbraid status` for transactions that are older
than it. Afterwards:
- a transaction whose files are gone cannot be rolled back, and neither can any
  transaction that began before it ended, because it may depend on them;
- `reconcile` says `unknown` where it cannot name a cause, if its last run is
  longer ago than the rule;
- `export` counts what is left;
- `tfbraid show` prints what is left and says what it misses: without
  `record.json` a transaction that the list forgot has no record (`NO_RECORD`),
  and no writes; without events or writes it says `INCOMPLETE`; without its
  attempts and verifications those lists are just shorter, and nothing says
  that they were longer.

With SQLite, all of this is in one file: keep it. In Postgres it is in the
tables of one schema, and tfbraid deletes no row of the history: keep them.

**When you delete a workspace, delete its coordinator.** It is the one case in
which `registry.json` goes, and then all of it goes. A coordinator is for one
state, and a workspace that is created again under the same name, as a preview
environment is, has a new one: with the old coordinator, plan and apply
refuse it. Do it when `tfbraid status` lists nothing for the workspace, after
`terraform workspace delete`, with the place that the tables under
[Workspaces](#workspaces-and-one-coordinator-for-each-state) give:

- S3, Google Cloud Storage, or Azure Blob Storage: every object below the prefix of that workspace,
  `<prefix of default>/workspaces/<name>/`, with the slash at the end:

  ```bash
  aws s3 rm --recursive "s3://my-bucket/tfbraid/v1/prod/terraform/workspaces/preview-12/"
  ```

  With the others that is `gcloud storage rm --recursive` or `az storage blob
  delete-batch --pattern`, which were not tried here. Look first at what they would delete.

  Never do this with the prefix of `default`: the coordinators of all other
  workspaces are below it. Deleting `registry.json` alone does not work:
  tfbraid then says that it was deleted.
- SQLite: the file `.terraform/tfbraid-<name>.db` of the root module, while no
  command runs, and `tfbraid-<name>.db-journal` if it is there.
- Postgres: the schema of that workspace, `DROP SCHEMA tfbraid_preview_12 CASCADE`,
  by its owner, while no command runs. Look first at which schema it is: the
  statement asks nothing.

The history of the workspace is lost with it: rollback, `show`, and the rates.
