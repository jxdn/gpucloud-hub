-- 0001_init: clusters, inference endpoints and the event feed (spec 09 §6.3).

CREATE TABLE clusters (
  id                  TEXT PRIMARY KEY,
  name                TEXT NOT NULL UNIQUE,
  token_hash          TEXT NOT NULL,             -- hex(sha256(token))
  status              TEXT NOT NULL DEFAULT 'Pending',
  kubernetes_version  TEXT NOT NULL DEFAULT '',
  node_count          INTEGER NOT NULL DEFAULT 0,
  gpu_allocatable     INTEGER NOT NULL DEFAULT 0,
  agent_version       TEXT NOT NULL DEFAULT '',
  desired_revision    INTEGER NOT NULL DEFAULT 1, -- bumped on any endpoint change in this cluster
  applied_revision    INTEGER NOT NULL DEFAULT 0, -- last revision the agent reported applied
  apply_error         TEXT NOT NULL DEFAULT '',
  last_seen_at        TEXT,                      -- last status POST
  created_at          TEXT NOT NULL
);

CREATE TABLE endpoints (
  id              TEXT PRIMARY KEY,
  cluster_id      TEXT NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
  name            TEXT NOT NULL,
  runtime         TEXT NOT NULL,
  model           TEXT NOT NULL,
  gpus            INTEGER NOT NULL,
  replicas        INTEGER NOT NULL,
  cpu             TEXT NOT NULL DEFAULT '',
  memory          TEXT NOT NULL DEFAULT '',
  extra_args_json TEXT NOT NULL DEFAULT '[]',
  env_json        TEXT NOT NULL DEFAULT '{}',
  phase           TEXT NOT NULL DEFAULT 'Pending',
  message         TEXT NOT NULL DEFAULT '',
  ready_replicas  INTEGER NOT NULL DEFAULT 0,
  deleting        INTEGER NOT NULL DEFAULT 0,    -- 1 = excluded from desired state, waiting for prune
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL
);
CREATE UNIQUE INDEX endpoints_cluster_name ON endpoints(cluster_id, name) WHERE deleting = 0;

CREATE TABLE events (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  cluster_id  TEXT,
  endpoint_id TEXT,
  type        TEXT NOT NULL,
  message     TEXT NOT NULL,
  created_at  TEXT NOT NULL
);
CREATE INDEX events_cluster ON events(cluster_id, id DESC);
