-- 0002_auth: users, sessions, API tokens, and event actor/ip (doc 10 §10).

CREATE TABLE users (
  id                    TEXT PRIMARY KEY,           -- "u-" + 10 base32
  provider_id           TEXT NOT NULL,              -- "local", "corp-ad"
  external_id           TEXT NOT NULL,              -- local: same as id; ldap: GUID/entryUUID
  username              TEXT NOT NULL,              -- normalised lowercase
  email                 TEXT NOT NULL DEFAULT '',
  display_name          TEXT NOT NULL DEFAULT '',
  role                  TEXT NOT NULL,              -- admin | operator | viewer
  password_hash         TEXT,                       -- local only
  must_change_password  INTEGER NOT NULL DEFAULT 0,
  disabled              INTEGER NOT NULL DEFAULT 0,
  last_login_at         TEXT,
  last_synced_at        TEXT,
  created_at            TEXT NOT NULL,
  updated_at            TEXT NOT NULL,
  UNIQUE (provider_id, external_id),
  UNIQUE (provider_id, username)
);

CREATE TABLE sessions (
  id_hash       TEXT PRIMARY KEY,
  user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at    TEXT NOT NULL,
  last_seen_at  TEXT NOT NULL,
  expires_at    TEXT NOT NULL,                      -- absolute expiry
  ip            TEXT NOT NULL DEFAULT '',
  user_agent    TEXT NOT NULL DEFAULT ''
);
CREATE INDEX sessions_user ON sessions(user_id);

CREATE TABLE api_tokens (
  id            TEXT PRIMARY KEY,                   -- "t-" + 10 base32
  user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name          TEXT NOT NULL,
  prefix        TEXT NOT NULL,
  token_hash    TEXT NOT NULL UNIQUE,
  ephemeral     INTEGER NOT NULL DEFAULT 0,
  expires_at    TEXT,
  last_used_at  TEXT,
  created_at    TEXT NOT NULL,
  UNIQUE (user_id, name)
);

ALTER TABLE events ADD COLUMN actor TEXT NOT NULL DEFAULT '';   -- "local:admin", "corp-ad:alice", "agent:c-...", "system"
ALTER TABLE events ADD COLUMN ip TEXT NOT NULL DEFAULT '';
