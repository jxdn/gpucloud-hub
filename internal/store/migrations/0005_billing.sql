-- Billing v1: GPU and disk (spec 13 §10.1).

CREATE TABLE billing_prices (                     -- append-only: rows are never edited or deleted
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  kind           TEXT NOT NULL CHECK (kind IN ('gpu', 'disk')),
  model          TEXT NOT NULL DEFAULT '',        -- gpu: A40|H100|H200|B200; disk: ''
  price_micros   INTEGER NOT NULL CHECK (price_micros >= 0),
  effective_from TEXT NOT NULL,
  created_by     TEXT NOT NULL,
  created_at     TEXT NOT NULL
);
CREATE INDEX billing_prices_kind ON billing_prices(kind, model, effective_from);

CREATE TABLE pod_disk_intervals (                 -- no foreign keys: the ledger outlives pods and clusters
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  pod_id     TEXT NOT NULL,
  pod_name   TEXT NOT NULL,
  owner_id   TEXT NOT NULL,
  cluster_id TEXT NOT NULL,
  size_gib   INTEGER NOT NULL,
  started_at TEXT NOT NULL,
  ended_at   TEXT                                 -- NULL = open
);
CREATE UNIQUE INDEX pod_disk_intervals_open ON pod_disk_intervals(pod_id) WHERE ended_at IS NULL;
CREATE INDEX pod_disk_intervals_cluster_open ON pod_disk_intervals(cluster_id) WHERE ended_at IS NULL;
CREATE INDEX pod_disk_intervals_owner ON pod_disk_intervals(owner_id, started_at);

-- The GPU price depends on the model, and exports name the pod after it is gone.
ALTER TABLE pod_gpu_intervals ADD COLUMN model TEXT NOT NULL DEFAULT '';
ALTER TABLE pod_gpu_intervals ADD COLUMN pod_name TEXT NOT NULL DEFAULT '';
UPDATE pod_gpu_intervals SET
  model = coalesce((SELECT model FROM pods WHERE pods.id = pod_gpu_intervals.pod_id), ''),
  pod_name = coalesce((SELECT name FROM pods WHERE pods.id = pod_gpu_intervals.pod_id), '');
CREATE INDEX pod_gpu_intervals_owner ON pod_gpu_intervals(owner_id, scheduled_at);

ALTER TABLE users ADD COLUMN billing_code TEXT NOT NULL DEFAULT '';
