-- 0004_pods: GPU pods, their GPU-hour ledger, per-cluster pod settings, the
-- tombstones and restarts the agent must still carry out, the pod column of
-- events, and each cluster's latest pod inventory (spec 13 §5.2).

CREATE TABLE pods (
  id             TEXT PRIMARY KEY,                -- pod-xxxxxxxxxx
  owner_id       TEXT NOT NULL,                   -- users.id; no foreign key: D8 keeps the pods of deleted users
  owner_provider TEXT NOT NULL,                   -- for the RoleBinding subject hub:<provider>:<username>
  owner_username TEXT NOT NULL,
  cluster_id     TEXT NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
  name           TEXT NOT NULL,
  template       TEXT NOT NULL,
  image          TEXT NOT NULL,
  model          TEXT NOT NULL,
  gpu_product    TEXT NOT NULL,
  gpus           INTEGER NOT NULL,
  disk_gib       INTEGER NOT NULL,
  storage_class  TEXT NOT NULL,                   -- fixed at create: a PVC's class can't change later
  cpu            TEXT NOT NULL,                   -- quantities fixed at create (per-GPU share x gpus)
  memory         TEXT NOT NULL,
  env_json       TEXT NOT NULL DEFAULT '{}',
  ports_json     TEXT NOT NULL DEFAULT '[]',
  command_json   TEXT NOT NULL DEFAULT '[]',
  args_json      TEXT NOT NULL DEFAULT '[]',
  desired        TEXT NOT NULL DEFAULT 'running', -- running | stopped
  phase          TEXT NOT NULL DEFAULT 'Pending',
  message        TEXT NOT NULL DEFAULT '',
  node           TEXT NOT NULL DEFAULT '',
  uid            TEXT NOT NULL DEFAULT '',
  scheduled_at   TEXT,
  running_at     TEXT,
  jupyter_token  TEXT NOT NULL DEFAULT '',        -- 32 hex for Jupyter templates; owner and admins only
  orphaned       INTEGER NOT NULL DEFAULT 0,
  deleting       INTEGER NOT NULL DEFAULT 0,
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL
);
CREATE UNIQUE INDEX pods_owner_name ON pods(owner_id, name) WHERE deleting = 0;
CREATE INDEX pods_cluster ON pods(cluster_id);

CREATE TABLE pod_gpu_intervals (
  pod_id       TEXT NOT NULL,
  pod_uid      TEXT NOT NULL,
  owner_id     TEXT NOT NULL,
  cluster_id   TEXT NOT NULL,
  node         TEXT NOT NULL,
  gpus         INTEGER NOT NULL,
  scheduled_at TEXT NOT NULL,
  running_at   TEXT,
  ended_at     TEXT,                              -- NULL = open
  PRIMARY KEY (pod_id, pod_uid)
);  -- no foreign key to pods: the ledger outlives destroyed pods (reports, P2)
CREATE INDEX pod_gpu_intervals_open ON pod_gpu_intervals(cluster_id) WHERE ended_at IS NULL;

CREATE TABLE cluster_pod_settings (
  cluster_id    TEXT PRIMARY KEY REFERENCES clusters(id) ON DELETE CASCADE,
  settings_json TEXT NOT NULL                     -- api.ClusterPodSettings
);

CREATE TABLE pod_cluster_ops (                    -- tombstones and restarts until the agent confirms them
  cluster_id TEXT NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
  kind       TEXT NOT NULL,                       -- pvc | namespace | restart
  namespace  TEXT NOT NULL,
  name       TEXT NOT NULL,                       -- pvc: PVC name; namespace: the namespace; restart: pod ID
  uid        TEXT NOT NULL DEFAULT '',            -- restart: the Kubernetes pod UID to replace
  created_at TEXT NOT NULL,
  PRIMARY KEY (cluster_id, kind, namespace, name)
);

ALTER TABLE events ADD COLUMN pod_id TEXT NOT NULL DEFAULT '';
CREATE INDEX events_pod ON events(pod_id, id DESC);

-- The latest pod inventory the agent reported: {podsSupported, nodes, storageClasses}.
ALTER TABLE clusters ADD COLUMN pod_inventory_json TEXT NOT NULL DEFAULT '{}';
