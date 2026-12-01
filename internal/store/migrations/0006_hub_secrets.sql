-- Hub-generated secret key material (spec 13 §10.2: the pod link cookies'
-- HMAC key is derived from it). Created on first use, never logged or
-- returned by the API.
CREATE TABLE hub_secrets (
    name       TEXT PRIMARY KEY,
    value      BLOB NOT NULL,
    created_at TEXT NOT NULL
);
