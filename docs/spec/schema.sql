-- tfbraid transaction log, schema version 1 (DESIGN.md 13.3).
-- SQLite dialect. The object-storage coordinator stores the same records as
-- JSON; this schema is then the local query index rebuilt from them.
-- No column holds a resource attribute value: see DESIGN.md 13.10.
PRAGMA foreign_keys = ON;

CREATE TABLE meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
INSERT INTO meta VALUES ('schema_version', '1'), ('seq', '0');

CREATE TABLE transactions (
  id             TEXT PRIMARY KEY,                -- ULID
  kind           TEXT NOT NULL CHECK (kind IN ('change','rollback','repair')),
  status         TEXT NOT NULL CHECK (status IN (
                   'PLANNED','WAITING','RESERVED','APPLYING','APPLIED',
                   'COMMITTED','PARTIAL','QUARANTINED','LANDED','ABORTED')),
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
  reverts        TEXT REFERENCES transactions(id),
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL
);
CREATE INDEX transactions_active   ON transactions(status) WHERE released_seq IS NULL;
CREATE INDEX transactions_released ON transactions(released_seq);

-- The footprint. One row per key; see DESIGN.md 13.2 for the key grammar.
CREATE TABLE tx_keys (
  tx_id  TEXT NOT NULL REFERENCES transactions(id),
  key    TEXT NOT NULL,                           -- 'addr:...', 'cfg:...', 'real:...'
  mode   TEXT NOT NULL CHECK (mode IN ('r','c','w')),
  reason TEXT NOT NULL,
  PRIMARY KEY (tx_id, key, mode)
);
CREATE INDEX tx_keys_key ON tx_keys(key);

CREATE TABLE tx_writes (
  tx_id           TEXT NOT NULL REFERENCES transactions(id),
  address         TEXT NOT NULL,                  -- full instance address
  action          TEXT NOT NULL CHECK (action IN ('create','update','delete','replace','forget','import')),
  before_digest   TEXT,                           -- HMAC-SHA-256 of the instance object
  after_digest    TEXT,
  changed_paths   TEXT NOT NULL DEFAULT '[]',     -- JSON array of attribute paths, no values
  rollback_class  TEXT NOT NULL CHECK (rollback_class IN ('reversible','lossy','irreversible')),
  outcome         TEXT CHECK (outcome IN ('applied','failed','not_started','in_doubt')),
  PRIMARY KEY (tx_id, address)
);

-- Append-only. Written before (start) and after (complete) each resource apply.
CREATE TABLE tx_events (
  tx_id    TEXT NOT NULL REFERENCES transactions(id),
  n        INTEGER NOT NULL,
  at       TEXT NOT NULL,
  type     TEXT NOT NULL,
  address  TEXT,
  id_key   TEXT,
  id_value TEXT,
  PRIMARY KEY (tx_id, n)
);

CREATE TABLE tx_api_calls (
  tx_id            TEXT NOT NULL REFERENCES transactions(id),
  phase            TEXT NOT NULL CHECK (phase IN ('plan','apply')),
  provider         TEXT NOT NULL,
  operation        TEXT NOT NULL,
  real_resource_id TEXT,
  predicted        INTEGER NOT NULL CHECK (predicted IN (0,1)),
  observed_at      TEXT NOT NULL
);

CREATE TABLE verifications (
  seq        INTEGER PRIMARY KEY,                 -- log position proven clean
  serial     INTEGER NOT NULL,
  commit_sha TEXT NOT NULL,
  drifted    INTEGER NOT NULL,
  repaired   INTEGER NOT NULL,
  at         TEXT NOT NULL
);
