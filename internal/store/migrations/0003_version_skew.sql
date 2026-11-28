-- 0003_version_skew: the cluster's last recorded gpucloud-api version skew
-- (doc 11 §5). Empty when the hub and agent minor versions match or either
-- is unknown. The hub writes cluster.version_skew only when this changes, so
-- a skewed agent reporting every 15 s, or a hub restart, adds no new events.
ALTER TABLE clusters ADD COLUMN version_skew TEXT NOT NULL DEFAULT '';
