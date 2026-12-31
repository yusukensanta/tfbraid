-- tfbraid transaction log in Postgres, schema version 1 (DESIGN.md 13.3 and
-- 13.6, ADR 0016).
--
-- The tables are those of the SQLite log (internal/coord/sqlite/schema.sql),
-- and its comments say what each column is. registry holds the value that
-- every decision is made on; the others are history, written in the same
-- database transaction. No column holds a resource attribute value: see
-- DESIGN.md 13.10.
--
-- tfbraid runs this file when a command that writes finds no table meta in
-- the schema of its address and its role may create tables there, and when a
-- plan finds none in a schema that its role owns. Whoever runs it owns the
-- tables: that is for one role that does everything. Where it
-- may not, the owner of the schema runs it once, by hand:
--
--   psql -v ON_ERROR_STOP=1 -1 -c 'CREATE SCHEMA tfbraid_prod' \
--     -c 'SET search_path TO tfbraid_prod' -f schema.sql
--
-- No table is named with its schema: the search path of the session is the
-- schema, and nothing else.
--
-- What differs from SQLite:
--   * A time is a text, as there (RFC 3339 with nine digits of a second at
--     most, in UTC): timestamptz would cut it to microseconds, and a record
--     would not come back as it was stored.
--   * A text that is compared or sorted has the collation "C": by its bytes,
--     as SQLite does it, whatever the database was made with.
--   * No CHECK lists the words of a column. tfbraid checks them before it
--     writes, in every store (coord.CheckWrites, Attempt.Check,
--     registry.Tx.CheckForm), and a list here would have to be altered by the
--     owner of the tables for every new word.
--   * registry_swaps and tx_keys.n are new: see there.

-- What this schema is. Only the owner of the tables changes it.
CREATE TABLE meta (
  name  TEXT COLLATE "C" PRIMARY KEY,
  value BIGINT NOT NULL
);
INSERT INTO meta (name, value) VALUES ('schema_version', 1);

-- One row. A swap locks it (SELECT ... FOR UPDATE), compares the version,
-- and stores the next one. The first command that writes makes the row, with
-- version 1 and an empty registry.
CREATE TABLE registry (
  id      INTEGER PRIMARY KEY CHECK (id = 1),
  version BIGINT NOT NULL,                        -- grows by one with every swap
  body    TEXT NOT NULL                           -- JSON
);

-- Which swap made a version: a random ID that the process chose. A process
-- whose connection ended during its commit finds out here whether the swap
-- was stored. One version cannot be made twice. The newest 1024 are kept.
CREATE TABLE registry_swaps (
  version BIGINT PRIMARY KEY,
  id      TEXT COLLATE "C" NOT NULL
);

-- Keys for digests. Never a resource attribute value.
CREATE TABLE secrets (
  name  TEXT COLLATE "C" PRIMARY KEY,
  value BYTEA NOT NULL
);

CREATE TABLE transactions (
  id             TEXT COLLATE "C" PRIMARY KEY,
  kind           TEXT NOT NULL,                   -- change, rollback, or repair
  status         TEXT NOT NULL,
  epoch          BIGINT NOT NULL DEFAULT 1,       -- bumped by every takeover
  actor_kind     TEXT NOT NULL,                   -- human, agent, or system
  actor          TEXT NOT NULL,
  pr_ref         TEXT,
  base_sha       TEXT NOT NULL,
  head_sha       TEXT NOT NULL,
  lineage        TEXT NOT NULL,
  base_serial    BIGINT NOT NULL,
  snapshot_seq   BIGINT NOT NULL,
  pushed_serial  BIGINT,
  committed_seq  BIGINT,
  released_seq   BIGINT,                          -- set when the reservation ends
  plan_digest    TEXT NOT NULL,
  engine         TEXT NOT NULL,
  reverts        TEXT,
  created_at     TEXT COLLATE "C" NOT NULL,
  updated_at     TEXT COLLATE "C" NOT NULL
);
CREATE INDEX transactions_active   ON transactions(status) WHERE released_seq IS NULL;
CREATE INDEX transactions_released ON transactions(released_seq);

-- Renewed without a swap. Counts only while the epoch is current.
CREATE TABLE leases (
  tx_id   TEXT COLLATE "C" PRIMARY KEY REFERENCES transactions(id),
  epoch   BIGINT NOT NULL,
  "until" TEXT NOT NULL
);

-- The footprint. One row per key, and n is its place in the list.
CREATE TABLE tx_keys (
  tx_id   TEXT COLLATE "C" NOT NULL REFERENCES transactions(id),
  n       INTEGER NOT NULL,
  key     TEXT COLLATE "C" NOT NULL,
  mode    TEXT NOT NULL,                          -- r, c, or w
  changed TEXT NOT NULL DEFAULT '[]',             -- JSON array of attribute paths, no values
  reason  TEXT NOT NULL,
  PRIMARY KEY (tx_id, n)
);
CREATE INDEX tx_keys_key ON tx_keys(key);

-- What a transaction writes. Replaced as a whole, only at the epoch that
-- transactions has.
CREATE TABLE tx_writes (
  tx_id           TEXT COLLATE "C" NOT NULL REFERENCES transactions(id),
  address         TEXT COLLATE "C" NOT NULL,
  action          TEXT NOT NULL,
  before_digest   TEXT,                           -- 'hmac-sha256:' and hex, keyed; NULL: no object
  after_digest    TEXT,
  changed_paths   TEXT NOT NULL DEFAULT '[]',     -- JSON array of attribute paths, no values
  rollback_class  TEXT NOT NULL,
  outcome         TEXT,                           -- NULL until the apply ends
  PRIMARY KEY (tx_id, address)
);

-- Append-only.
CREATE TABLE tx_events (
  tx_id    TEXT COLLATE "C" NOT NULL REFERENCES transactions(id),
  n        BIGINT NOT NULL,
  at       TEXT NOT NULL,
  type     TEXT NOT NULL,
  address  TEXT,
  action   TEXT,
  id_key   TEXT,
  id_value TEXT,
  PRIMARY KEY (tx_id, n)
);

-- Not written yet: it needs the proxy (DESIGN.md 13.5).
CREATE TABLE tx_api_calls (
  tx_id            TEXT COLLATE "C" NOT NULL REFERENCES transactions(id),
  phase            TEXT NOT NULL,
  provider         TEXT NOT NULL,
  operation        TEXT NOT NULL,
  real_resource_id TEXT,
  predicted        BOOLEAN NOT NULL,
  observed_at      TEXT NOT NULL
);

-- Written by reconciliation (DESIGN.md 13.9). One per position.
CREATE TABLE verifications (
  seq                BIGINT PRIMARY KEY,          -- log position proven clean
  serial             BIGINT NOT NULL,
  commit_sha         TEXT NOT NULL,
  drifted            BIGINT NOT NULL,
  repaired           BIGINT NOT NULL,
  at                 TEXT NOT NULL,
  checked            BIGINT NOT NULL,
  config_differences BIGINT NOT NULL,
  skipped            BIGINT NOT NULL,
  by_transaction     BIGINT NOT NULL,
  by_outside         BIGINT NOT NULL,
  by_unknown         BIGINT NOT NULL,
  transactions       TEXT NOT NULL                -- JSON array of IDs
);

-- How each run of an apply, a rollback, or a repair ended (DESIGN.md 13.9).
CREATE TABLE attempts (
  id          TEXT COLLATE "C" PRIMARY KEY,       -- ULID of ended_at
  tx_id       TEXT NOT NULL,
  kind        TEXT NOT NULL,
  actor_kind  TEXT NOT NULL,
  began_at    TEXT NOT NULL,
  ended_at    TEXT NOT NULL,
  outcome     TEXT NOT NULL,
  queued_ns   BIGINT NOT NULL,
  replans     BIGINT NOT NULL,
  planning_ns BIGINT NOT NULL,
  applying_ns BIGINT NOT NULL,
  claims      BIGINT NOT NULL,
  writes      BIGINT NOT NULL
);
