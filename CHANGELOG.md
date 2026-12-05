# Changelog

## Unreleased

## v0.1.0 (2026-12-05)

- REL-1: release workflow (`.github/workflows/release.yaml`): a tag `v0.x.y` pushes the images to
  `ghcr.io/jxdn` for linux/amd64 and linux/arm64, each built on a native runner and joined into one tag.

- CV-1, cluster view (needs gpucloud-api v0.16.0): `GET /api/v1/clusters/{id}/resources`
  (nodes and totals: CPU, memory, GPU capacity / allocatable / requested, pod counts, optional
  metrics.k8s.io usage) and `GET /api/v1/clusters/{id}/workloads?namespace=` (pods, at most
  2000, then `truncated`). Admin and operator (`auth.ActionClusterView`). The hub reads the
  cluster through the tunnel as the caller, like /k8s; the cluster's 403 is passed on, other
  failures are 502, 10 s timeout. No agent change.

- P2-8 (spec 13 §10.5; needs gpucloud-api v0.15.0): `GET /api/v1/system/status` adds
  `pods: {linksEnabled, linksBaseUrl?, sshEnabled}` from `HUB_PODS_PUBLIC_URL` and
  `HUB_POD_TOOLS_IMAGE`, for every role.

- P2-3, SSH into pods (spec 13 §10.4; needs gpucloud-api v0.14.0). `HUB_POD_TOOLS_IMAGE`
  (unset = no change; goldens byte-identical): every GPU pod gets a `hub-tools` init container
  that copies static dropbear, dropbearkey, busybox and `start-sshd` from the new
  `gpucloud-podtools` image (`Dockerfile.podtools`, `make image-podtools` /
  `image-load-podtools`) into the `hub-bin` emptyDir (read-only at `/hub/bin`), a `hub-ssh`
  emptyDir at `/hub/ssh`, a postStart hook that starts dropbear on port 2222 as the image's
  user (host key in `/workspace/.hub-ssh`, keys in `/hub/ssh/u`; it never fails the pod), and
  container port 2222 (`hub-ssh`; not in the Service). Port-forward accepts 2222 on any pod
  while it is set. Templates carry `user` (`jovyan` for Jupyter, `root` otherwise). dropbear
  carries one local patch: its permission walk stops at the authorized_keys directory, because
  an emptyDir is always mode 0777. Setting or changing the image restarts running pods once.
- P2-2b, browser links to pods (spec 13 §10.2; needs gpucloud-api v0.12.0). With
  `HUB_PODS_LISTEN_ADDR` and `HUB_PODS_PUBLIC_URL` (both or neither; the public URL must be
  another origin, e.g. `https://<host>:8444`) the hub runs a pods listener that serves only
  `/p/<podId>/<port>/...` and `/healthz`. `POST /api/v1/pods/{id}/links {port}` (owner only:
  403 for a non-owner admin; port declared; Running) returns a 60 s one-time ticket URL and
  records `pod.link_opened`; links off → `404 links_disabled`. The ticket sets a 12 h
  `hubpod_<podId>_<port>` cookie (HMAC-SHA256 with a key derived by HKDF from a new
  `hub_secrets` row, migration 0006) and redirects to the app (Jupyter: `lab?token=`). The
  proxy goes through the tunnel to the agent's `/svc/hub-u-<owner>/<podId>/<port>/`, strips
  only hub credentials (session and pod cookies, `Bearer hub_pat_…`, `X-Hub-*`,
  `Impersonate-*`), sets `X-Forwarded-Host/Proto/Prefix`, drops hub `Set-Cookie`s, rewrites
  `Location` in strip mode and passes WebSockets. Jupyter pods get `--ServerApp.base_url`,
  `allow_origin` and `trust_xheaders` when links are on (they restart once).

- P2-1, billing v1 for GPU and disk (spec 13 §10.1; needs gpucloud-api v0.11.0). Migration 0005:
  `billing_prices` (append-only), `pod_disk_intervals` (open while the agent reports the pod's
  PVC, closed when it is gone, on hard delete and on cluster delete; a disconnect or restart
  changes nothing), `model` and `pod_name` on `pod_gpu_intervals`, `users.billing_code`. A pure
  pricing engine (`internal/billing`): micros, split at price changes and month/day boundaries
  in the billing time zone, GPU per GPU-hour, disk per GiB-month of 730 h, exact integer maths
  rounded half up per piece, statements rounded half up to cents per line. Routes:
  `GET /api/v1/billing/prices` (everyone: current and upcoming; admins also the history),
  `POST /api/v1/billing/prices` (admin; event `billing.price_changed`),
  `GET /api/v1/billing/usage`, `/usage/export.csv` and `/statements?month=` (their own below
  admin, 403 for another `?user=`; viewers 403). `PATCH /users/{id}` takes `billingCode`.
  Offers carry `pricePerHourMicros`, pods `costMicros`. New settings `HUB_BILLING_CURRENCY`
  (USD) and `HUB_BILLING_TIMEZONE` (Asia/Singapore; time zone data is embedded).

- P1-0, the `user` role (doc 10 §2, spec 13 §1.1; gpucloud-api v0.8.0). Authorization is now by
  action (`auth.Can(role, action)`, `requireAction` on each route group) instead of a role
  ladder, since a user sees less than a viewer. A user may use their own account, tokens and
  usage, the system status and CA, and call endpoints (`/ep/*`). `GET /api/v1/inference` and
  `/api/v1/inference/{id}` return users `api.InferenceEndpointSummary` (id, name, model, phase,
  URL). Clusters, events, runtimes and endpoint changes are `403 forbidden` for users, and
  `/k8s/*` is `403 no_kube_access` before the cluster is looked up. The install manifest is
  unchanged (no binding for users).

- Token metering with the LiteLLM add-on (spec 12, gpucloud-api v0.7.0). With `HUB_LITELLM_URL`
  set, metered `/ep` calls (chat, completions, embeddings) go through LiteLLM, which counts
  their tokens; the hub keeps LiteLLM's models, users and virtual keys in sync (`internal/litellm`)
  and serves LiteLLM the model servers on an internal upstream listener (`HUB_UPSTREAM_ADDR`,
  bearer `HUB_UPSTREAM_KEY`). While LiteLLM is down, metered calls get `503
  metering_unavailable`; they never bypass metering. New: `GET /api/v1/usage`,
  `/api/v1/usage/export.csv` (viewers and operators see their own usage only) and
  `GET /api/v1/system/status`. New variables: `HUB_LITELLM_URL`, `HUB_LITELLM_MASTER_KEY`,
  `HUB_LITELLM_KEY_SECRET`, `HUB_UPSTREAM_ADDR`, `HUB_UPSTREAM_URL`, `HUB_UPSTREAM_KEY`. With
  `HUB_LITELLM_URL` empty the hub behaves as before (the other five are then ignored).
  LiteLLM's error messages reach clients without LiteLLM's wording (exception names, model
  groups, deployments, cooldowns) and with the served model name instead of the endpoint ID.

- Web shell shutdown always sends its close frame (`1001`, "hub shutting down"): the output
  pump wrote with the session context, which `Shutdown` cancels, and coder/websocket drops the
  TCP connection when a write's context ends, so a shell that printed anything while being
  stopped made the browser see "connection lost" (the flaky `TestWebShellShutdown` in CI). The
  pumps and the ready/banner writes no longer use that context; a browser that stops reading
  is dropped after a bounded wait instead. A shell still running after the kill grace has its
  PTY master closed before SIGKILL, so it can be reaped at once even when nobody drains its
  output (it used to wait out the 5 s reap timeout on macOS).

- The web shell's kubeconfig uses HTTPS (doc 11 §2.5): kubectl v1.37 refuses to send a bearer
  token to a plain `http://` server, so the old loopback default (`http://127.0.0.1:<port>`)
  made every shell command fail with 401. `HUB_INTERNAL_URL` now defaults to `HUB_PUBLIC_URL`
  and must be `https://` (the hub refuses to start otherwise) unless `HUB_ALLOW_INSECURE_HTTP`
  is set (Go tests only). `HUB_AGENT_CA_FILE` still goes into the kubeconfig as
  `certificate-authority-data`. **Deployments where the public URL isn't reachable from inside
  the hub container must set it**, e.g. the local dev stack: `HUB_INTERNAL_URL=https://gateway:8443`. Compose keeps the default
  (the public host name resolves to the gateway through its network alias).

- Per-user API token cap (doc 10 §7, open item from AUTH-05): at most
  `auth.MaxActiveTokensPerUser` (50) non-ephemeral, unexpired tokens per user. Over the cap,
  `POST /api/v1/tokens` and `POST /api/v1/auth/token` answer `409 conflict` ("revoke an old token
  first", `auth.ErrTokenLimit`) and record nothing. The count and the insert share one
  transaction. Web-shell tokens and expired tokens don't count. New `store.CountActiveAPITokens`.
- Version skew warning (doc 11 §5): on tunnel connect and on every status report the hub
  compares the agent's `X-Hub-API-Version` (gpucloud-api v0.6.0 `tunnel.HeaderAPIVersion`) with
  its own gpucloud-api version (`version.APIVersion()`). Different minor versions log a warning
  and record `cluster.version_skew` (actor `agent:<clusterId>`, in the non-admin `cluster.*`
  allowlist); the agent stays connected. Migration `0003_version_skew.sql` adds
  `clusters.version_skew`, so the event is written once per change of skew, not every 15 s and
  not again after a hub restart (`store.SetVersionSkew`, `status.RecordVersionSkew`). Unknown
  versions (workspace builds, older agents) are never flagged.

- T23: container image. `Dockerfile` (Go build → Debian bookworm-slim with bash, ca-certificates
  and kubectl v1.37.2 at `/opt/hub-shell/bin/kubectl`), non-root uid 10001,
  `HUB_LISTEN_ADDR=0.0.0.0:8080`, `HUB_DATA_DIR=/data`, `VOLUME /data`. `make images` builds
  linux/amd64 + linux/arm64 with buildx; `make image-load` loads a native image into Docker.
  `.dockerignore` allowlists the Go sources. CI builds the image for both architectures (no push).

- `/ep` responses are hardened: besides dropping `Set-Cookie`, every response (SSE streams
  included, before the first flush) gets `Content-Security-Policy: sandbox`, replacing any the
  model server sent, and `X-Content-Type-Options: nosniff`, so a model server's HTML on the
  hub's origin can't run script as a signed-in visitor (`proxy.hardenResponse`).
- Shutdown no longer waits out the grace period for agent long-polls: when the HTTP server
  starts shutting down, open and new `GET /agent/v1/desired` polls with nothing new answer
  `204` at once (previously they ran until the 10 s grace period ended and the agent saw EOF).
- README: endpoint `env` values are visible to every viewer (API and the Deployment via `view`)
  and must not hold secrets.
- T15: status ingest. New `internal/status` package: `Ingest` applies a validated
  `POST /agent/v1/status` report in one transaction (spec 09 §9.4): cluster facts, applied
  revision, apply error (cut to 4096 bytes) and `last_seen_at`; `cluster.apply_error` only when
  the error changes to a new non-empty value (an agent repeating a failure writes one event);
  phase, message and ready replicas of the cluster's live endpoints, with
  `endpoint.phase_changed` (`Deploying → Ready`, `… → Failed: <reason>`); statuses for unknown,
  other clusters' or deleting endpoints are ignored; deleting endpoints absent from
  `presentEndpointIds` are hard-deleted with `endpoint.deleted` once `applied_revision >=
  desired_revision`; live `Pending` endpoints the report doesn't mention get `waiting for agent`.
  Events carry actor `agent:<clusterId>` and the client IP. The cluster status still follows
  the tunnel. Reports with bad endpoint entries are refused by `api.AgentStatus.Validate`
  (gpucloud-api v0.5.0).

- T16: inference proxy `ANY /ep/{endpointId}/*` (GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS)
  in the new `internal/proxy` package. A bearer API token or the session cookie, any role:
  anything else is `401` in OpenAI error format; the CSRF Origin rule applies to cookie requests
  with unsafe methods, and the password-change gate applies. `404` for an unknown or deleting
  endpoint, `503 endpoint_not_ready` unless the phase is `Ready`, `503 cluster_not_connected`
  without a tunnel, `502 bad_gateway` on agent errors, `400` for dot segments. The path maps to
  the agent's `/svc/hub-workloads/inf-{name}/8000/*` with the query and escaping kept;
  `Authorization`, `Cookie` and `X-Hub-*` are stripped; SSE streams unbuffered
  (`FlushInterval: -1`). The authorization matrix gains an `inference` access level.
- T08 / AUTH-06: kube proxy `ANY /k8s/{clusterId}/*` (GET, HEAD, POST, PUT, PATCH, DELETE,
  OPTIONS). Bearer API tokens only: anything else is `401` as a Kubernetes `Status`; the
  password-change gate and `viewer` role apply, CSRF doesn't. `404` for an unknown cluster,
  `503 cluster_not_connected` without a tunnel. A `ReverseProxy` (`Rewrite`, the session's
  transport, `FlushInterval: -1`, `502 bad_gateway` on agent errors) maps the path to the agent's
  `/k8s/*` with the query kept, strips `Authorization`, `Cookie`, `Impersonate-*` and
  `X-Hub-Identity-*`, and sets `X-Hub-Identity-User` (`hub:<providerId>:<username>`) and
  `X-Hub-Identity-Group` (`hub:admins`/`hub:operators`/`hub:viewers`). Mutating calls and
  upgrades record `k8s.request` (fail closed). The authorization matrix gains a `token only`
  access level.
- T07: `GET /agent/v1/tunnel` (agent auth) wires in the `gpucloud-api/tunnel` library: a
  `tunnel.Registry` injected into `server.New` holds one session per cluster; connect sets
  `Connected` and records `cluster.connected`, the session's end sets `Disconnected` and records
  `cluster.disconnected` (actor `agent:<clusterId>`, only when the status changes); a duplicate
  connection replaces the old session without a disconnect. Deleting a cluster closes its
  session. Shutdown closes every tunnel and waits up to 5 s for the disconnects to be recorded;
  startup marks clusters left `Connected` as `Disconnected` (`store.DisconnectAll`). Status
  reports are validated with `api.AgentStatus.Validate`. Needs gpucloud-api v0.3.0.
- T06: `POST /agent/v1/status` behind a reusable agent auth middleware (`Authorization: Bearer`
  agent token + `X-Hub-Cluster-ID`, SHA-256 compared in constant time, one `401` for every
  failure, unknown paths under `/agent/v1` included). It stores the cluster facts and
  `last_seen_at` (spec 09 §9.4 step 1) and records `cluster.apply_error` with actor
  `agent:<clusterId>` when a new apply error arrives; the cluster status is left to the tunnel.
  The authorization matrix gains an `agent auth` access level; the CSRF and password-change
  probes skip agent routes.
- AUTH-05: per-route roles (doc 10 §2) with `requireRole`: cluster reads, events and the CA info
  for viewers; cluster create and delete for admins. A generated authorization matrix test calls
  every registered route as anonymous, viewer, operator and admin (token and session) and fails
  for routes missing from its table. Cluster create and delete events carry the caller and client
  IP. Below admin, `GET /api/v1/events` lists only `cluster.*` and `endpoint.*` events (an
  allowlist; every other type is admin-only) and blanks `ip`; it accepts `actor` and `type` filters. Browser calls to `POST /auth/login` and `/auth/token` need the hub's
  Origin. Anonymous callers get `401` for unknown paths and methods under `/api/v1`.
  Store transactions take the write lock at BEGIN (`_txlock=immediate`).
- AUTH-04: auth, token and user APIs (doc 10 §11): login, token-with-password, logout, me,
  change password, own tokens, admin token listing, user create/update/reset/delete with the
  last-admin guard. Each writes its `auth.*` event with actor and IP. Role changes and password
  resets end the user's sessions. Fixes: usernames over 64 bytes never become rate-limiter keys;
  IPv6 clients are rate limited per /64; IPv4-mapped `HUB_TRUSTED_PROXIES` prefixes are unmapped;
  the password-change gate matches chi route patterns instead of the request path; an empty
  `Authorization` header no longer clears a valid session cookie.
- AUTH-03: sessions (`hub_session` cookie, idle and absolute expiry), `hub_pat_` API tokens,
  `AuthenticateRequest`, CSRF Origin check for cookie requests, the forced-password-change gate,
  login rate limits (5/min per user and IP, 30/min per IP) with a failed-login delay, and
  revoke-on-disable. The user API now requires a session or token. New settings:
  `HUB_SESSION_*`, `HUB_TOKEN_*`, `HUB_LOCAL_LOGIN_ENABLED`, `HUB_TRUSTED_PROXIES`. Store user and
  token rows never serialise or log their hashes; stored argon2 parameters are bounded.
- AUTH-02: `internal/auth`: provider interfaces and registry (doc 10 §3), the local provider with
  argon2id hashing (re-hash on weaker parameters, dummy hash for unknown users), the password
  policy with an embedded common-password list, and the bootstrap admin (`admin`, password from
  `HUB_BOOTSTRAP_ADMIN_PASSWORD` or generated and logged once). New dependency
  `golang.org/x/crypto` v0.59.0 (argon2 only).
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
