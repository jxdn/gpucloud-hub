# Changelog

## Unreleased

- AUTH-01: migration `0002_auth.sql` (users, sessions, API tokens, event actor and ip) and store
  functions for users, sessions (idle and absolute expiry), tokens (lookup by hash) and event
  actor/ip filters. Duplicate primary keys now map to `ErrConflict`. Uses gpucloud-api v0.2.0
  (`api.CodeForbidden` and `api.SystemCA` replace the hub-local ones).
- T05: cluster API (list, create, get, delete) and agent install manifest
  (`install.yaml?token=`, golden-tested with and without `HUB_CA_PEM`), event feed
  (`GET /api/v1/events`), and the CA routes `/ca.pem` and `/api/v1/system/ca`. The agent token is
  shown once and stored only as a hash; cluster create and delete record events in the same transaction.
  `HUB_PUBLIC_URL` and `HUB_AGENT_URL` hosts must now be DNS names or IPs (the install command
  quotes them for the shell).
- T04: hub server skeleton: env config with HTTPS enforcement and CA file checks, chi router,
  request ID, access log without query strings, panic recovery, `/healthz`, `/readyz`, JSON 404/405,
  graceful shutdown on SIGTERM.
- T03: SQLite store (`internal/store`): embedded migrations, clusters, inference endpoints, events.
  Endpoint create and delete bump the cluster's desired revision in the same transaction.
- Removed a build binary committed by mistake in T01; `/hub` is now ignored.
- T01: repo bootstrap.
