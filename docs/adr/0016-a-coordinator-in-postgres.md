# ADR 0016: A coordinator in Postgres, with no password anywhere but where libpq keeps it

Status: accepted

Built: `internal/coord/postgres`. Every statement has a mark:

- **[T]** a test of the package or of `cmd/tfbraid` shows it, against PostgreSQL
  16.16 (Ubuntu) and 18.7 (the image of Docker Hub, unpacked), each on one
  machine, with a password (SCRAM) from a passfile; TLS with 16.16 and a
  certificate that the test setup signed itself;
- **[R]** read in the source of the driver, pgx 5.14.1;
- **[K]** known of PostgreSQL from its documentation, which could not be
  opened where this was written, and not tried on purpose;
- **[A]** assumed.

**Not tried:** a managed service (RDS, Aurora, Cloud SQL, Azure Database, or
another), a pooler between tfbraid and the server, a failover, a
server that is compatible with Postgres without being it, PostgreSQL 15 and
older, a certificate of the client, and anything on Windows. A standby was
tried for a plan only (16.16).

## Context

ADR 0006 wants a coordinator on any store with compare-and-swap, and names
Postgres for high concurrency and for where there is no object storage. Issue 39
asks for it and leaves open: the form of the address and where the password
is, how the tables are made and changed, and what a process does when the
answer to a commit is lost.

Two things are different from the stores that are built. A database has a
password where the clouds have tokens that end, and the usual address of a
database has the password in it. And a write to a database has an answer
that can be lost after the write was done, with no version of an object to
read back.

## Decision

**The address is `postgres://host[:port]/database/schema`, and nothing else.**
No user, no password, no query, no fragment. [T]

- An address of a coordinator is printed: in the log, in errors, in the
  comment of a pull request, and it is written in `.tfbraid/config.yaml`,
  which is in git. A form that can hold a password will hold one some day. So
  the form cannot: `postgres://role:secret@host/...`, `?password=`,
  `postgresql://`, `pg://`, and the words of libpq (`host=... password=...`)
  are refused, before anything is opened, with one fixed message that says the
  form and where the password belongs. The message repeats nothing of what was
  given, in no command and no setting. [T]
- The host is a DNS name in lower case, an IPv4 address in its usual form, or
  an IPv6 address in brackets. The database is 1 to 63 of letters, digits, `_`,
  `.`, and `-`. The schema is `[a-z][a-z0-9_]{0,62}` and does not begin with
  `pg_`; it is the only name of the user that gets into SQL, and it is quoted
  there all the same. [T]
- The schema is part of the address because a coordinator is for one state
  (13.6): one schema is one coordinator, as one prefix is in a bucket. The
  tables have fixed names, without the schema: the search path of the session
  is the schema and nothing else, so no function or operator of another
  schema but `pg_catalog` is found by a statement of tfbraid. [T]

**Credentials come from where libpq takes them, read by the driver:** `PGUSER`;
`PGPASSFILE` or `~/.pgpass`; `PGPASSWORD`; `PGSERVICE` with its file;
`PGSSLROOTCERT`, `PGSSLCERT`, `PGSSLKEY`, and their places in `~/.postgresql`.
[R], and [T] for the role, the passfile, the password, and the root.

- The host, the port, and the database of the address win over `PGHOST`,
  `PGPORT`, `PGDATABASE`, and over a service. tfbraid compares what the driver
  made of it with the address and refuses if they differ, and it refuses a
  second host. [T]
- `PGSSLMODE` is not read: see below. The settings of the session are the
  ones that tfbraid sets and no other: what `PGOPTIONS`, `PGTZ`, `PGAPPNAME`,
  or a line of a service file adds is dropped, because it could set the role
  or the search path. `PGCONNECT_TIMEOUT` can shorten the ten seconds and not
  lengthen them. [T]
- A file that a connection reads must not be a file of the repository, nor
  reached through a link of it, as for the files of the other stores (13.10).
  The driver finds a file by a variable, by its usual place, or by a line of
  a service, and takes a path that is not whole from the directory of the
  process. So tfbraid finds each file itself, in the same way, makes its
  path whole, compares that with the repository, and then names every file to
  the driver in the connection string, which goes before the environment and
  before a service; a file for TLS that is not there is named as none. What
  is compared is what is read. [T]
- A service gives the role and its password. An entry that names a file or
  another service (`passfile`, `sslrootcert`, `sslcert`, `sslkey`, `sslcrl`,
  `sslcrldir`, `servicefile`, `service`) is refused, in place of reading the
  file that it names and comparing that: the entry could not get its file
  through anyway, and a refusal says so. (As first built, the files of a
  service were read by the driver and compared by nobody; a review found it.)
  [T]
- A file with passwords that its group or others can read or write is
  refused, on every system but Windows. libpq ignores such a file; the driver
  would read it. [T]
- On Windows the usual places are those of libpq, under `%APPDATA%\postgresql`,
  with the file of services of the home directory where that has none, as
  the driver does it. [R; a test for Windows that did not run here]
- No password is in an address, an option, a report, a log, or an error. The
  errors of the driver name the role, the database, and the host, and never
  the password [R]; a test sets a password and looks for it in everything
  that is said. [T]

**TLS is `verify-full`, always,** which is more than libpq does by default
(`prefer`: encrypted if the server offers it, and nothing checked). [T]

- There is no option for less. `require` encrypts without knowing to whom, and
  `verify-ca` takes any certificate of the authority, whatever its name. The
  registry decides what may be applied, and the password goes over this
  connection.
- The roots are `PGSSLROOTCERT`, else `~/.postgresql/root.crt`, else those of
  the system. [R] With another root, the connection fails whatever `PGSSLMODE`
  says, and a server without TLS is not reached by its name. [T]
- The one exception is a loopback address written as a number (`127.0.0.1`,
  `[::1]`): the connection has no TLS. It does not leave the machine, a
  certificate for such an address is one that nobody can check, and the tests
  and a database beside the job need it. `localhost` is a name, can be made
  to point elsewhere, and gets TLS. [T]
- Without TLS the server is not known, and the server chooses how the role
  proves itself: a listener at that port that asks for the password itself
  would get it. So at a loopback address tfbraid takes SCRAM-SHA-256 and
  nothing else (`require_auth` of the driver), whatever `PGREQUIREAUTH` says:
  the password stays in the process, and the server has to prove that it
  knows it. A server there that asks for the password, for its MD5 hash, or
  for nothing (`trust`) is refused. [T, with a listener that asks for each]
- After the driver has read the settings, tfbraid checks that the name which
  the certificate is compared with is the host of the address, and that no
  fallback without TLS is left. [T]
- TLS 1.2 is the least, whatever the environment asks for. [T]

**The driver is `github.com/jackc/pgx/v5` at v5.14.1, through
`database/sql`.** It is the driver that is maintained, in Go alone, with
libpq's ways to a password built in.

- v5.14.0 and v5.14.1 fix four advisories of the module (a `verify-ca` that
  took any host where no root was named, and three in the simple protocol and
  in `CopyFrom`). So the newest version it is, five days old as it was. The
  list of Go vulnerabilities (a copy of `golang/vulndb` of 2026-12-16;
  `vuln.go.dev` could not be reached) has nothing open for it.
- tfbraid uses the extended protocol with arguments for every statement that
  has a value. The one text that is sent as a whole is `schema.sql`, which has
  no value of a user. No statement is put together from a value: the only
  name that varies is the schema, in `CREATE SCHEMA` and in the search path,
  validated and quoted. [T]
- With it come `pgpassfile`, `pgservicefile`, and `puddle` (the pool, which
  the `database/sql` part imports), and no other new module.

**The tables are those of the SQLite log** (13.3), in
`internal/coord/postgres/schema.sql`, with schema version 1 in a table `meta`.
[T]

- `registry` has one row: `id = 1`, `version`, `body` (the registry as JSON).
  The other tables are history, one row for a transaction, a lease, a key, a
  write, an event, a verification, an attempt.
- A time is a text as in SQLite. `timestamptz` keeps microseconds, and a
  record would not come back as it was stored. [T, the conformance tests]
- A text that is compared or sorted has the collation `"C"`, so the order does
  not depend on how the database was made.
- No `CHECK` lists the words of a column, where SQLite has them. tfbraid
  checks the words in Go for every store. In SQLite a new word is a migration
  that any process does when it opens the file; here it would be an `ALTER
  TABLE` that only the owner may run, on a table that the jobs write to. The
  price: a row that somebody writes by hand is not checked by the database.

**The compare-and-swap is a row lock and a version, in one transaction.** [T]

1. `SELECT version, body FROM registry WHERE id = 1 FOR UPDATE`. All swaps wait
   in a line for this lock. Under `READ COMMITTED`, a statement that waited
   reads the row again as the transaction before it left it [K]. If the
   version is not the one that the caller loaded: `ErrConflict`.
2. `UPDATE registry SET version = $1, body = $2 WHERE id = 1 AND version = $3`,
   and the count of rows must be 1. The lock alone decides already; the
   condition is there for a server that does not lock as expected.
3. `INSERT INTO registry_swaps (version, id)` with the new version and a
   random ID of this swap. The primary key on `version` refuses a second swap
   to the same version, whatever happened to the lock, and the row is what a
   swap is found by when its answer is lost. The newest 1024 are kept.
4. The history of every transaction that the swap changed, in the same
   database transaction, as in SQLite.

- Every transaction of tfbraid names its isolation level, `READ COMMITTED`,
  so the default of the server, the database, or the role does not matter. A
  test runs the swaps with a role whose default is `SERIALIZABLE`. [T] Under
  a stricter level the same statements would fail with a serialization error
  in place of waiting, which is safe and slower.
- Sixteen processes that swap from the same version: one wins, in every
  round. [T]
- The other writes of a transaction (a heartbeat, an event, the writes) lock
  its row in `transactions` with `FOR NO KEY UPDATE`, so that the number of an
  event and the comparison of the epoch are made by one at a time. They take
  one such lock, and a swap takes the lock of the registry first and then
  these, so no two wait for each other. [T, by the concurrent tests; A for
  the order]

**Who makes the tables.** Whoever makes a table owns it: the owner may
rewrite and drop it, and no other role may read it until that is granted. So
the setup which the documentation recommends has roles of jobs that own
nothing, and the owner of the schema runs `schema.sql` once; where a role may
not make the tables, the error says that, and how.

tfbraid makes them itself for one role that does everything. A command that
writes makes the schema if it is missing and the tables if the schema has
none, under an advisory lock of the transaction, so that two do it once [T].
A plan makes the tables, to hold the key for its digest, only in a schema
that is there and that its role owns, and never a schema [T]. As first built,
a plan made both wherever its role might, and a review found what follows
from that: the tables of the registry belonged to the least trusted job, and
the roles of apply and audit had no rights on them. A plan in a schema that it
does not own, or whose role may not insert the key, or at a server in recovery
(a standby), goes on without a digest [T, with a standby]. A command that only
reads makes nothing, in a session that only reads
(`default_transaction_read_only`), and says that nothing was ever recorded
there. [T]

**Versions of the schema.** `meta.schema_version` is 1. A newer number is
refused by every command: a newer tfbraid wrote it. A `meta` without the row
is a table of somebody else, and is refused. There is no migration yet, since
there is one version; the next version decides who runs its migration, and
that will be a role that owns the tables. [T]

**Timeouts.** Ten seconds to connect. In the session, set at its start
whatever the role has: `statement_timeout`, `lock_timeout`, and
`idle_in_transaction_session_timeout` of 30 seconds, and `synchronous_commit =
on`. A call of the coordinator has a minute. So a process that is stopped
while it holds the lock of the registry holds it for 30 seconds at most, and
then the server ends its session; a test stops one. [T]

**A lost answer.** The connection can break between the commit and its
answer. Then the write was stored, or it was not, and the error of the driver
is the same.

- Any error of a commit is `ErrInDoubt` first. For a swap, tfbraid then
  finds out, on a new connection, which it has ten seconds to make: it takes
  the lock of the registry, waiting for up to 45 seconds, which is longer than
  the 30 seconds that the server lets the old session stand. For that one
  transaction it sets `lock_timeout` and `statement_timeout` to the 45
  seconds, since the statement that waits would end with the 30 seconds of the
  session otherwise [T, with a lock that is held for longer than a statement
  may take]. Once it has the lock, the old transaction has ended. If the version
  is still the old one: nothing was stored, and the error says so. If
  `registry_swaps` has the next version with the ID of this swap: it was
  stored, and the command goes on. With another ID: another swap came first,
  `ErrConflict`, and the caller loads again. If the row was pruned, or the
  server cannot be asked: the error wraps `ErrInDoubt`, and says that it
  cannot be told. [T, each case, with a proxy that cuts the connection after
  the commit was sent, or before]
- tfbraid never says "stored" for a swap that it did not find, and never
  "conflict" or "not stored" for one that may be there.
- The key for digests is read again. A heartbeat, the writes, a
  verification, and an attempt are the same when repeated, so the caller may
  repeat; they return `ErrInDoubt`. An event is not looked for: the command
  ends with `ErrInDoubt`, and `recover` reads the journal as it is. [T for the
  error]
- `synchronous_commit = on` is set because a role or a database can have it
  off, and then an answer to a commit does not mean that it is on disk. [K]

**Least privilege.** Three roles: one that reads, one for a plan (reads, and
inserts into `secrets`), one for an apply (inserts and updates; deletes only
where a list is replaced: `registry_swaps`, `tx_keys`, `tx_writes`). None owns
or creates anything. The `GRANT` statements are in
[docs/usage/coordinator.md](../usage/coordinator.md#a-coordinator-in-postgres),
and a test runs the conformance tests under the role of an apply with exactly
those statements, read from that page, and tries what each role must not do.
[T]

**Reports.** A message of the server names roles, tables, and values, and one
of the driver names the role and the host. A report gets what tfbraid was
doing, the SQLSTATE with a few words for the common ones, or that the
connection failed or took too long. The text of the server and the driver is
for the log, as with the other stores (13.10). [T]

## Consequences

- A team without object storage, or with more reservations in a minute than
  a bucket takes, has a coordinator. Swaps wait in a line in place of trying
  again.
- A password has to be put where libpq looks. That is a file and a variable
  more for a job, and nothing for a person who has `~/.pgpass` already.
- A server without a certificate for its name cannot be a coordinator, unless
  it is on the same machine. Some internal databases are like that; they need
  a certificate.
- The engine and its providers inherit `PGPASSWORD` where the job sets it and
  `-isolate` is not used, as they inherit the credentials of a cloud. With
  `-isolate` they get none of the variables and none of the files.
- `go.mod` has four modules more, and `govulncheck` in CI watches them.
- One more schema file to keep in step with SQLite's: a new table or column
  goes into both, and the conformance tests show a difference in what is read
  back.

## Not taken

- **A password in the address, hidden when printed.** Every place that prints
  would have to hide it, and the file of the settings is in git.
- **`sslmode` as an option of the address.** One more thing that a change of
  the settings can weaken. Whoever needs no TLS on one machine writes the
  loopback address.
- **`pg_advisory_lock` for the swap.** It does not end with the transaction
  unless the variant of the transaction is used, and it locks a number, not
  the row that is changed. The row lock needs no convention.
- **`SERIALIZABLE` in place of the lock.** Correct, and every conflict is an
  error to try again, where the lock makes them wait.
- **An `UPDATE ... WHERE version = $1` alone.** It is the compare-and-swap,
  too. It does not let the history be computed from the old registry in the
  same transaction without a read that can be stale.
- **`lib/pq`**, which is in maintenance, and **the native interface of pgx
  with its pool**, which is more surface for the same statements.
- **`timestamptz`, `jsonb`.** The first loses digits. The second would let
  the database look into the registry, which nothing needs, and returns the
  text in another form than was stored.
- **Tables with a prefix in a shared schema.** A schema is the unit that a
  role is granted, and that is dropped with a workspace.
- **Unix sockets and several hosts.** Not asked for; each needs its own
  answer to who is on the other side.

## Not decided

- `coordinator: auto` for the `pg` backend. It is not part of issue 39, and
  the state of that backend is in another form than the coordinator's.
- How a schema of version 2 is brought about, and by whom.
- Whether a command should print `schema.sql`, so that an owner need not take
  it from the repository.
- Whether tfbraid should refuse a pooler that does not keep the settings of a
  session. Nothing tells it today; behind such a pooler the timeouts and the
  search path would be those of the pooler. [A]
- What a failover does to a swap whose answer was lost: the standby may not
  have it. [A]

## Tests

- `internal/coord/coordtest` as for every store, with a role that owns
  everything and with the role of an apply.
- Addresses: what is taken, what is refused, and that nothing of a refused
  one is repeated; the settings of the connection; the variables that are
  ignored.
- Rights of the three roles; the schema version; tables made once by many;
  a plan where nothing is.
- Swaps of many at once; writes of one transaction at once; a server whose
  default is `SERIALIZABLE`.
- A connection that is cut: each case of a lost answer; a stopped process.
- The files of a connection: found as the driver finds them, a path that is
  not whole, a service that names a file, a file with passwords that others
  can read; and a listener at a loopback address that asks for the password.
- A plan at a standby, where one is named: run by hand.
- TLS, where a server with a certificate is named: encrypted without being
  asked, another root refused under every `PGSSLMODE`, another name refused,
  a server without TLS not reached. These need a setup that `verify.yml` does
  not have, and were run by hand.
- `cmd/tfbraid`: the refusals, a closed port, a passfile of the repository;
  and plan, apply, land, status, and export with an engine.
- The job `postgres` of `verify.yml` runs all but the TLS tests against 16.16
  and 18.7.
