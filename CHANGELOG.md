# Changelog

## Unreleased

- T04: hub server skeleton: env config with HTTPS enforcement and CA file checks, chi router,
  request ID, access log without query strings, panic recovery, `/healthz`, `/readyz`, JSON 404/405,
  graceful shutdown on SIGTERM.
- T03: SQLite store (`internal/store`): embedded migrations, clusters, inference endpoints, events.
  Endpoint create and delete bump the cluster's desired revision in the same transaction.
- Removed a build binary committed by mistake in T01; `/hub` is now ignored.
- T01: repo bootstrap.
