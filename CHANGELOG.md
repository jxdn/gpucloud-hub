# Changelog

## Unreleased

- T03: SQLite store (`internal/store`): embedded migrations, clusters, inference endpoints, events.
  Endpoint create and delete bump the cluster's desired revision in the same transaction.
- Removed a build binary committed by mistake in T01; `/hub` is now ignored.
- T01: repo bootstrap.
