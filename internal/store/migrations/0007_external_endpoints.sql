-- External endpoints (spec 12 §8): OpenAI-compatible servers outside the
-- platform's clusters, registered by an admin and metered through LiteLLM.
-- api_key is never returned by the API or logged.
CREATE TABLE external_endpoints (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL UNIQUE,
    display_name TEXT NOT NULL DEFAULT '',
    upstream_url TEXT NOT NULL,
    model        TEXT NOT NULL,
    api_key      TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL
);
