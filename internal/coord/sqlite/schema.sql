-- tfbraid transaction log, schema version 5 (DESIGN.md 13.3).
--
-- registry holds the value that every decision is made on. The other tables are
-- history for queries and audit, written in the same database transaction.
-- The object-storage coordinator stores the same records as JSON.
-- No column holds a resource attribute value: see DESIGN.md 13.10.

CREATE TABLE registry (
  id      INTEGER PRIMARY KEY CHECK (id = 1),
  version INTEGER NOT NULL,                       -- grows with every swap
  body    TEXT NOT NULL                           -- JSON
);

-- Keys for digests. Never a resource attribute value.
CREATE TABLE secrets (
  name  TEXT PRIMARY KEY,
  value BLOB NOT NULL
);

-- Renewed without a swap. Counts only while the epoch is current.
CREATE TABLE leases (
  tx_id TEXT PRIMARY KEY REFERENCES transactions(id),
  epoch INTEGER NOT NULL,
  until TEXT NOT NULL
);

CREATE TABLE transactions (
  id             TEXT PRIMARY KEY,                -- ULID
  kind           TEXT NOT NULL CHECK (kind IN ('change','rollback','repair')),
  status         TEXT NOT NULL CHECK (status IN (
                   'RESERVED','APPLYING','APPLIED','COMMITTED',
                   'PARTIAL','QUARANTINED','LANDED','ABORTED')),
  epoch          INTEGER NOT NULL DEFAULT 1,      -- bumped by every takeover
  actor_kind     TEXT NOT NULL CHECK (actor_kind IN ('human','agent','system')),
  actor          TEXT NOT NULL,
  pr_ref         TEXT,
  base_sha       TEXT NOT NULL,
  head_sha       TEXT NOT NULL,
  lineage        TEXT NOT NULL,
  base_serial    INTEGER NOT NULL,
  snapshot_seq   INTEGER NOT NULL,                -- log position read before the snapshot
  pushed_serial  INTEGER,
  committed_seq  INTEGER,
  released_seq   INTEGER,                         -- set when the reservation ends
  plan_digest    TEXT NOT NULL,
  engine         TEXT NOT NULL,                   -- e.g. 'opentofu 1.13.11'
  reverts        TEXT,
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL
);
CREATE INDEX transactions_active   ON transactions(status) WHERE released_seq IS NULL;
CREATE INDEX transactions_released ON transactions(released_seq);

-- The footprint. One row per key; see DESIGN.md 13.2 for the key grammar.
CREATE TABLE tx_keys (
  tx_id   TEXT NOT NULL REFERENCES transactions(id),
  key     TEXT NOT NULL,                          -- '*', 'addr:...', 'cfg:...', 'real:...'
  mode    TEXT NOT NULL CHECK (mode IN ('r','c','w')),
  changed TEXT NOT NULL DEFAULT '[]',             -- JSON array of attribute paths, no values
  reason  TEXT NOT NULL
);
CREATE INDEX tx_keys_tx ON tx_keys(tx_id);
CREATE INDEX tx_keys_key ON tx_keys(key);

-- What a transaction writes. Replaced as a whole before the apply, with
-- before-digests, and after it, with after-digests and outcomes; by recover
-- with what it found. Only at the epoch that transactions has.
CREATE TABLE tx_writes (
  tx_id           TEXT NOT NULL REFERENCES transactions(id),
  address         TEXT NOT NULL,                  -- full instance address
  action          TEXT NOT NULL CHECK (action IN ('create','update','delete','replace','forget','import')),
  before_digest   TEXT,                           -- 'hmac-sha256:' and hex, keyed; NULL: no object
  after_digest    TEXT,
  changed_paths   TEXT NOT NULL DEFAULT '[]',     -- JSON array of attribute paths, no values
  rollback_class  TEXT NOT NULL CHECK (rollback_class IN ('reversible','lossy','irreversible')),
  outcome         TEXT CHECK (outcome IN ('applied','failed','not_started','in_doubt')),  -- NULL until the apply ends
  PRIMARY KEY (tx_id, address)
);

-- Append-only. Written when the engine reports the start, the end, or the error
-- of an action on a resource. The engine does not wait for it, and an apply
-- goes on if an event cannot be stored: DESIGN.md 13.3.
-- Nine types describe no action. journal_begun opens the journal of one
-- attempt, before its engine is started, and journal_complete says that the
-- engine has ended and that every event which it reported is stored: both
-- have no address, id_key 'epoch', and the epoch of the attempt in id_value.
-- Recover goes by them when a creation has no event (DESIGN.md 13.7).
-- write_planned follows approval_checked, one for each address that the attempt
-- is about to write: the planned action, id_key 'before@' and the epoch of
-- the attempt, and in id_value the keyed digest of what the state has there,
-- NULL for no object.
-- journal_settled is written by recover when it ends with nothing in doubt:
-- no address, id_key 'events', and in id_value the number of events that it
-- had read (DESIGN.md 13.7, "The last attempt").
-- recover_run, release_run, and land_run say who ran recover, recover
-- -release, or land: no address, id_key 'actor', and "kind:name" in id_value.
-- Nothing is decided by them.
-- state_base, with an address, and state_kept tie a kept state to the
-- transaction, by a keyed digest in id_value. approval_checked follows
-- journal_begun and says what the attempt was approved for: no address,
-- id_key 'approval', and a JSON object in id_value (DESIGN.md 13.3). The type
-- is free text, so a new type needs no new schema version; a log from before
-- the first two has journals without them, which count as not known to be
-- complete.
CREATE TABLE tx_events (
  tx_id    TEXT NOT NULL REFERENCES transactions(id),
  n        INTEGER NOT NULL,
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
  tx_id            TEXT NOT NULL REFERENCES transactions(id),
  phase            TEXT NOT NULL CHECK (phase IN ('plan','apply')),
  provider         TEXT NOT NULL,
  operation        TEXT NOT NULL,
  real_resource_id TEXT,
  predicted        INTEGER NOT NULL CHECK (predicted IN (0,1)),
  observed_at      TEXT NOT NULL
);

-- Written by reconciliation (DESIGN.md 13.9). One per position. The counts
-- are resource instances. The columns after "at" came with schema version 4;
-- a row from before has their defaults.
CREATE TABLE verifications (
  seq        INTEGER PRIMARY KEY,                 -- log position proven clean
  serial     INTEGER NOT NULL,
  commit_sha TEXT NOT NULL,
  drifted    INTEGER NOT NULL,
  repaired   INTEGER NOT NULL,
  at         TEXT NOT NULL,
  checked            INTEGER NOT NULL DEFAULT 0,
  config_differences INTEGER NOT NULL DEFAULT 0,
  skipped            INTEGER NOT NULL DEFAULT 0,  -- differed, left alone: a transaction was in flight
  by_transaction     INTEGER NOT NULL DEFAULT 0,  -- differences put down to a transaction,
  by_outside         INTEGER NOT NULL DEFAULT 0,  -- to a change from outside,
  by_unknown         INTEGER NOT NULL DEFAULT 0,  -- or to nothing that can be told
  transactions       TEXT NOT NULL DEFAULT '[]'   -- JSON array of the IDs that differences were put down to
);

-- How each run of an apply, a rollback, or a repair ended, for the rates of
-- DESIGN.md 13.9. Written once, at its end; nothing is decided from it. No
-- address, key, pull request, commit, or name belongs here. It does not refer
-- to transactions: a run that was refused has none there. Since version 5.
CREATE TABLE attempts (
  id          TEXT PRIMARY KEY,                   -- ULID of ended_at
  tx_id       TEXT NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN ('change','rollback','repair')),
  actor_kind  TEXT NOT NULL CHECK (actor_kind IN ('human','agent','system')),
  began_at    TEXT NOT NULL,
  ended_at    TEXT NOT NULL,
  outcome     TEXT NOT NULL CHECK (outcome IN ('committed','partial','needs_attention','blocked',
                'plan_changed','stale','nothing_to_do','error')),
  queued_ns   INTEGER NOT NULL,                   -- waited for other transactions
  replans     INTEGER NOT NULL,                   -- planned again because the plan was stale
  planning_ns INTEGER NOT NULL,                   -- all plans together
  applying_ns INTEGER NOT NULL,                   -- the apply of the engine
  claims      INTEGER NOT NULL,                   -- keys of the last footprint
  writes      INTEGER NOT NULL                    -- of the last plan
);
