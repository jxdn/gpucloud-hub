# gpucloud-hub

[![ci](https://github.com/jxdn/gpucloud-hub/actions/workflows/ci.yaml/badge.svg)](https://github.com/jxdn/gpucloud-hub/actions/workflows/ci.yaml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

Control plane for NUS-IT GPU Cloud: REST API, auth, state store, workload rendering, cluster and inference proxies, web terminal.

> **Status: pre-alpha.** Under construction, not for production use.

Part of **NUS-IT GPU Cloud**: a self-hosted control plane that connects Kubernetes clusters, deploys and exposes LLM inference endpoints (OpenAI-compatible), and gives you kubectl from a web portal or CLI.
Start at [gpucloud-platform](https://github.com/jxdn/gpucloud-platform): [quickstart](https://github.com/jxdn/gpucloud-platform#quickstart) (`make demo`), [connecting a cluster](https://github.com/jxdn/gpucloud-platform#connecting-a-real-cluster), [security notes](https://github.com/jxdn/gpucloud-platform#security-notes) and [troubleshooting](https://github.com/jxdn/gpucloud-platform#troubleshooting).

## Running

The hub speaks plain HTTP on `HUB_LISTEN_ADDR`. It is meant to sit behind the gateway, which
terminates TLS: HTTPS is required in every environment, including local dev.

```bash
make build
HUB_DATA_DIR=./data ./bin/hub
curl http://127.0.0.1:8080/healthz
```

### Container image

`make image` (alias `make images`) builds `gpucloud-hub:dev` for linux/amd64 and linux/arm64 with
docker buildx; `make image-load` builds it for this machine only and loads it into the local
Docker daemon (for `kind load` and `docker run`). Set `IMAGE_TAG` or `HUB_IMAGE` to change the tag.
The release image is `ghcr.io/jxdn/gpucloud-hub`.

- Debian bookworm-slim with bash, ca-certificates and kubectl at `/opt/hub-shell/bin/kubectl`
  (the default `HUB_SHELL_BIN_DIR`) for the web shell. Base images and kubectl are pinned in
  gpucloud-platform ADR 0002. The portal is not in this image; it has its own behind the gateway.
- Runs as uid/gid 10001 with `HUB_LISTEN_ADDR=0.0.0.0:8080`, `HUB_DATA_DIR=/data` and
  `VOLUME /data`. Set `HUB_INTERNAL_URL` when `HUB_PUBLIC_URL` isn't reachable from inside the
  container (see the table below).

```bash
make image-load
docker run -d --name hub -p 127.0.0.1:8080:8080 -v hub-data:/data \
  -e HUB_BOOTSTRAP_ADMIN_PASSWORD gpucloud-hub:dev   # value from your environment
curl http://127.0.0.1:8080/readyz
```

### Configuration

Environment variables only. The hub refuses to start on any invalid value and lists every problem.

| Variable | Default | Notes |
|---|---|---|
| `HUB_LISTEN_ADDR` | `127.0.0.1:8080` | The container image sets `0.0.0.0:8080` |
| `HUB_PUBLIC_URL` | `https://localhost:8443` | What browsers and `hubctl` use. Must be `https://`, with no path |
| `HUB_AGENT_URL` | `HUB_PUBLIC_URL` | What agents dial. Must be `https://` |
| `HUB_AGENT_CA_FILE` | empty | PEM bundle agents and clients need to trust the gateway (private CA). Certificates only: a private key is refused, because this file is served publicly |
| `HUB_ALLOW_INSECURE_HTTP` | `false` | Allows `http://` public, agent and internal URLs. **Go tests only** |
| `HUB_INTERNAL_URL` | `HUB_PUBLIC_URL` | The hub URL in the web shell's kubeconfig. Must be `https://`: kubectl won't send its token over plain http, so a loopback `http://` URL is refused at startup. It must be reachable from inside the hub container and covered by the gateway's certificate; `HUB_AGENT_CA_FILE` goes into the kubeconfig as `certificate-authority-data`. `dev-up.sh` sets `https://gateway:8443` (inside the container `localhost` is the hub itself); compose keeps the default, because the gateway's network alias makes the public host name resolve to the gateway |
| `HUB_DATA_DIR` | `./data` | Holds `hub.db` (SQLite). Created with mode 0700 |
| `HUB_AGENT_IMAGE` | `hub-agent:dev` | Image in the agent install manifest |
| `HUB_MOCK_IMAGE` | `hub-mockllm:dev` | Image for the `mock` runtime |
| `HUB_POD_TOOLS_IMAGE` | (unset) | The `gpucloud-podtools` image (spec 13 §10.4), pinned by digest. Set: every GPU pod gets an init container that copies a static SSH server (dropbear) in, and SSH on in-pod port 2222 for `hubctl pod ssh`. Setting, changing or clearing it restarts running pods once. Unset: no SSH |
| `HUB_ENABLE_MOCK_RUNTIME` | `false` | Offer the `mock` runtime (demos and CI) |
| `HUB_SHELL_BIN_DIR` | `/opt/hub-shell/bin` | Only directory on the web shell's `PATH` |
| `HUB_SHELL_MAX_SESSIONS` | `10` | |
| `HUB_SHELL_IDLE_TIMEOUT` | `30m` | |
| `HUB_PODS_ALLOW_CUSTOM_IMAGES` | `false` | Let operators and admins create GPU pods from their own images |
| `HUB_POD_EXEC_MAX_SESSIONS` | `50` | Open GPU pod terminals at once |
| `HUB_POD_EXEC_IDLE_TIMEOUT` | `30m` | A GPU pod terminal with no input closes after this |
| `HUB_PODS_LISTEN_ADDR` | (unset) | The pods listener for browser links (spec 13 §10.2), e.g. `:8082`; the gateway's `:8444` site proxies to it. Set with `HUB_PODS_PUBLIC_URL` or not at all |
| `HUB_PODS_PUBLIC_URL` | (unset) | The pods origin, e.g. `https://<host>:8444`; must differ from `HUB_PUBLIC_URL`. Unset: browser links are off (`404 links_disabled`) |
| `HUB_BILLING_CURRENCY` | `USD` | ISO 4217 code shown with prices, costs and statements |
| `HUB_BILLING_TIMEZONE` | `Asia/Singapore` | IANA time zone of billing months and days; the hub refuses to start on an unknown one |
| `HUB_BOOTSTRAP_ADMIN_PASSWORD` | empty | Password for the local `admin` created on first start, when no enabled local admin exists. Must meet the password policy (12–128 characters, not the username, not a common password), or the hub refuses to start. Empty: a 20-character password is generated and logged once at WARN, and must be changed at first login. Never changes an existing admin's password |
| `HUB_AUTH_CONFIG` | empty | Not supported yet (LDAP comes later): the hub refuses to start when it is set |
| `HUB_SESSION_IDLE_TIMEOUT` | `8h` | A browser session ends after this long without a request (sliding) |
| `HUB_SESSION_MAX_AGE` | `24h` | A browser session ends this long after login, however active |
| `HUB_TOKEN_DEFAULT_TTL` | `2160h` | API token lifetime when the request doesn't say |
| `HUB_TOKEN_MAX_TTL` | `8760h` | Longest API token lifetime a request may ask for (at most `8760h`) |
| `HUB_TOKEN_ALLOW_NO_EXPIRY` | `false` | Allow API tokens that never expire (`expiresIn: "0"`) |
| `HUB_LOCAL_LOGIN_ENABLED` | `true` | `false` hides local login from the login page; refused until a directory provider exists |
| `HUB_TRUSTED_PROXIES` | empty | Comma-separated IPs or CIDRs of the gateway. Only from these peers is `X-Forwarded-For` used for the client IP (events, login rate limits). IPv4-mapped entries (`::ffff:10.0.0.0/104`) mean their IPv4 form (`10.0.0.0/8`) |
| `HUB_LITELLM_URL` | empty | The LiteLLM metering add-on (spec 12), e.g. `http://litellm:4000`. Empty: off, and `/ep` calls go straight to the model servers. When set, chat, completion and embedding calls go through LiteLLM, which counts their tokens; while LiteLLM is down they get a 503 `metering_unavailable`. `http://` is allowed: LiteLLM is on the internal compose network only |
| `HUB_LITELLM_MASTER_KEY` | empty | LiteLLM's `LITELLM_MASTER_KEY`, for its admin API. Required with `HUB_LITELLM_URL` |
| `HUB_LITELLM_KEY_SECRET` | empty | 32+ characters. Derives the LiteLLM virtual key of each API token and portal user. Required with `HUB_LITELLM_URL`; changing it orphans the existing keys (usage history stays) |
| `HUB_UPSTREAM_ADDR` | `:8081` | With `HUB_LITELLM_URL`: the internal listener LiteLLM reaches the model servers through. Never publish it or route the gateway to it |
| `HUB_UPSTREAM_URL` | `http://hub:8081` | With `HUB_LITELLM_URL`: how LiteLLM reaches that listener (each LiteLLM model's `api_base`) |
| `HUB_UPSTREAM_KEY` | empty | 32+ characters. The bearer LiteLLM sends to the upstream listener. Required with `HUB_LITELLM_URL` |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `LOG_FORMAT` | `auto` | `json`, `text`, or `auto` (text on a terminal, JSON otherwise) |

Request logs never include query strings: the agent install URL carries a token.

## API

JSON under `/api/v1`; errors are `{"error": "...", "code": "..."}`. Apart from the public routes
below, every route needs a session cookie (`hub_session`, from login) or an API token
(`Authorization: Bearer hub_pat_...`) and the role in the "Who" column (doc 10 §2: `any` is
every signed-in user, `viewer` means viewer, operator or admin, `operator` includes admins). The
`user` role (spec 13 §1.1) is the end user: their own account, tokens and usage, calling
endpoints, and the endpoint summary below, but no clusters, events, runtimes or kubectl. Cookie requests that change state also need an
`Origin` matching `HUB_PUBLIC_URL`; so do browser calls to login and token creation (a request with
neither `Origin` nor `Sec-Fetch-Site`, such as hubctl or curl, is allowed). Too low a role is
`403 forbidden`. Anonymous callers get `401` for every other path and method under `/api/v1`,
unknown ones included, so the API can't be mapped without credentials; signed-in callers get the
real `404` or `405`.

Auth, tokens and users (doc 10 §11):

| Method | Path | Who | Result |
|---|---|---|---|
| `GET` | `/api/v1/auth/providers` | public | Login providers |
| `POST` | `/api/v1/auth/login` | public | `{"username","password"}` → `200 {"user"}` and the session cookie. `401 invalid_credentials`, `403 account_disabled`, `429 rate_limited` (5/min per user and IP, 30/min per IP; IPv6 per /64) |
| `POST` | `/api/v1/auth/token` | public | `{"username","password","tokenName","expiresIn"}` → `201 {"token","secret"}` (default `720h`), no cookie. `403 password_change_required` until the password is changed; `409 conflict` at the token cap (below) |
| `POST` | `/api/v1/auth/logout` | any, session | `204`, cookie cleared |
| `GET` | `/api/v1/auth/me` | any | The signed-in user |
| `POST` | `/api/v1/auth/password` | any, session, local user | `{"currentPassword","newPassword"}` → `204`; ends the user's other sessions. `401 invalid_credentials`, `400 validation` |
| `GET` / `POST` | `/api/v1/tokens` | any | Own tokens / create one (`{"name","expiresIn"}` → `201`, secret shown once). `409 conflict` for a duplicate name or at the token cap |
| `DELETE` | `/api/v1/tokens/{id}` | any: owner or admin | `204`; `404` for anyone else |
| `GET` | `/api/v1/admin/tokens` | admin | Every user's tokens, with `userId` |
| `GET` / `POST` | `/api/v1/users` | admin | Users / create a local user (`201` with a temporary password, shown once) |
| `PATCH` | `/api/v1/users/{id}` | admin | `{"role"}` and/or `{"disabled"}`; both end the user's sessions. `409 last_admin` if no enabled local admin would remain |
| `POST` | `/api/v1/users/{id}/reset-password` | admin | `{"temporaryPassword"}` once; the user must change it, sessions end |
| `DELETE` | `/api/v1/users/{id}` | admin | `204` with their sessions and tokens. Admins may delete themselves, subject to `409 last_admin` |

Token cap (doc 10 §7): one user may hold at most 50 active API tokens (non-ephemeral and
unexpired; `auth.MaxActiveTokensPerUser`). One more, from `POST /api/v1/tokens` or `hubctl login`,
gets `409 conflict` with "revoke an old token first". Web-shell tokens and expired tokens don't
count, and revoking a token frees its slot at once.

Clusters, events and CA:

| Method | Path | Who | Result |
|---|---|---|---|
| `GET` | `/api/v1/clusters` | viewer | Clusters, sorted by name |
| `POST` | `/api/v1/clusters` | admin | `{"name":"edge-1"}` → `201` with the cluster, its agent token (shown only here), `installUrl`, `installCommand` and `caRequired`. `409 conflict` if the name is taken |
| `GET` | `/api/v1/clusters/{id}` | viewer | One cluster, or `404` |
| `GET` | `/api/v1/clusters/{id}/resources` | operator | Nodes with CPU, memory and `nvidia.com/gpu` capacity, allocatable and requested (pods not Succeeded or Failed), pod counts and totals; usage from metrics.k8s.io when served (`metricsAvailable`, else `metricsMessage`). Read from the cluster **as the caller** (the /k8s identity), so its RBAC applies: the cluster's `403` comes back as `403`, other failures `502`, no tunnel `503 cluster_not_connected`. The default install manifest gives operators `edit` in `hub-workloads` only, so they get `403` here |
| `GET` | `/api/v1/clusters/{id}/workloads?namespace=` | operator | Pods of one namespace or all (at most 2000, then `truncated`): phase, reason, ready, restarts, node, requests, owner kind, `hubPodId` / `hubEndpointId`; never env or annotations. `namespaces` lists every namespace the caller may list (else those seen). Errors as for `resources`; a bad namespace is `400 validation` |
| `DELETE` | `/api/v1/clusters/{id}` | admin | `204`. Removes the cluster and its endpoints from the hub only; see below to remove the agent |
| `GET` | `/api/v1/clusters/{id}/install.yaml?token=` | the cluster's agent token | Agent install manifest (`text/yaml`). `403` if the token is missing or wrong |
| `GET` | `/api/v1/events?clusterId=&endpointId=&actor=&type=&limit=` | viewer | Events, newest first. `limit` 1-500, default 100. Below admin, only `cluster.*` and `endpoint.*` events are listed (`auth.*`, `shell.*`, `k8s.request` and any other type are admin-only) and `ip` is empty |
| `GET` | `/api/v1/system/ca` | any | `{"pem": "...", "sha256": "..."}` for `HUB_AGENT_CA_FILE`; `404` when none is set |
| `GET` | `/api/v1/system/status` | any | `{"litellm": {"enabled", "healthy", "message"}}`: whether the LiteLLM metering add-on is on and answers its readiness check (the portal shows "Usage metering is not enabled" from it) |
| `GET` | `/api/v1/usage?from=&to=&groupBy=&endpointId=&userId=&model=` | any; own usage only below admin | `{"from", "to", "groupBy", "rows", "totals"}`: token usage per UTC day, read from LiteLLM (see "Token usage" below). Everyone but admins gets their own usage (`userId` is forced; another user's is `403`); `503 metering_unavailable` with the add-on off or LiteLLM down |
| `GET` | `/api/v1/usage/export.csv?...` | the same | The same rows as CSV (group columns, then `requests,errors,promptTokens,completionTokens,totalTokens`; no totals row). Text starting with `= + - @`, tab or CR gets a leading `'` |
| `GET` | `/ca.pem` | public | The same CA bundle as a download; `404` when none is set |

Agent API (spec 09 §7.1, §9), used only by the in-cluster agent. Every route needs
`Authorization: Bearer <agent token>` and `X-Hub-Cluster-ID: <clusterId>`; the hub compares the
token's SHA-256 with the stored hash in constant time. User sessions and API tokens don't count.
A missing or wrong token, a wrong or unknown cluster ID, and a deleted cluster all get the same
`401 unauthenticated`, for unknown paths too. The token is never logged.

Version skew (doc 11 §5): hub and agent must be built with the same gpucloud-api minor version.
Agents send theirs in `X-Hub-API-Version` on the tunnel and on status and desired-state requests.
When it differs from the hub's on tunnel connect or a status report, the hub logs a warning and
records a `cluster.version_skew` event (actor `agent:<clusterId>`, visible to viewers), but keeps
the agent connected. The event is written once per change of skew, not per report, and survives
hub restarts (stored per cluster). Workspace builds of either side (`(devel)`) and agents built
before gpucloud-api v0.6.0 have no known version and are never flagged.

| Method | Path | Who | Result |
|---|---|---|---|
| `GET` | `/agent/v1/tunnel` | the cluster's agent | WebSocket upgrade to the tunnel (`gpucloud-api/tunnel`; spec 09 §9.1). The cluster becomes `Connected` (event `cluster.connected`, actor `agent:<clusterId>`, with the agent's `X-Hub-Agent-Version`) and goes `Disconnected` when the session ends (`cluster.disconnected`). A second connection for the same cluster replaces the first without a disconnect. Deleting the cluster closes its session; the hub closes all sessions on shutdown and marks leftover `Connected` clusters `Disconnected` at startup. `426` without an upgrade |
| `POST` | `/agent/v1/status` | the cluster's agent | `api.AgentStatus` (at most 1 MiB) → `204`. Stores the agent and Kubernetes versions, node count, allocatable GPUs, applied revision and apply error (cut to 4 KiB), and sets `lastSeenAt`. A new non-empty apply error records a `cluster.apply_error` event with actor `agent:<clusterId>`. It does not change the cluster's `status` (that follows the tunnel). `400 validation` for negative or absurd counts and versions over 128 characters |

Kube proxy (spec 09 §7.3, doc 10 §9): `hubctl kubeconfig <cluster>` points kubectl at
`{hub}/k8s/{clusterId}` with your API token.

| Method | Path | Who | Result |
|---|---|---|---|
| `GET`, `HEAD`, `POST`, `PUT`, `PATCH`, `DELETE`, `OPTIONS` | `/k8s/{clusterId}/*` | viewer (not user), API token only | Proxied through the cluster's tunnel to the agent's `/k8s/*` with the query kept, streaming (`FlushInterval: -1`, so watches and `logs -f` arrive as they happen) and upgrades (`exec`, `attach`, `port-forward`) included |

- Only `Authorization: Bearer hub_pat_...` is accepted. No token, a bad token or a session cookie
  is `401` as a Kubernetes `Status` (`reason: Unauthorized`), which kubectl prints. The
  password-change gate applies (`403 password_change_required`); there is no CSRF check, since a
  bearer request can't be forged by a browser.
- `404 not_found` for an unknown cluster, `503 cluster_not_connected` when its agent has no
  tunnel, `502 bad_gateway` when the agent doesn't answer.
- The hub removes `Authorization`, `Cookie`, every `Impersonate-*` and every `X-Hub-Identity-*`
  header, then sets `X-Hub-Identity-User: hub:<providerId>:<username>` and
  `X-Hub-Identity-Group` from the role (`hub:admins`, `hub:operators`, `hub:viewers`). The agent
  impersonates that user and group, so the cluster's RBAC (`cluster-admin`, `edit`, `view` from
  the install manifest) decides what the call may do. Every hub role but `user` may use the
  proxy: a user's token gets `403 no_kube_access` ("your role has no kubectl access") before the
  cluster is looked up, and the install manifest binds no group for users.
- `POST`, `PUT`, `PATCH`, `DELETE` and upgrades record a `k8s.request` event (actor, client IP,
  cluster, `METHOD /path`; never the token). If the event can't be written, the call is refused
  with `500`. Reads are left to the cluster's audit log.

Manual check on kind (T22), with a connected cluster:

```bash
hubctl login --hub https://<hub> --ca-file <ca.pem>
hubctl kubectl edge-1 -- auth whoami          # hub:local:<you>, group hub:admins
hubctl kubectl edge-1 -- get pods -A
hubctl kubectl edge-1 -- -n hub-system logs -f deploy/hub-agent
hubctl kubectl edge-1 -- -n <ns> exec -it <pod with a shell> -- sh
hubctl kubectl edge-1 -- -n hub-workloads port-forward svc/<service> 8080:<port>
```

Then `GET /api/v1/events?type=k8s.request` (admin) lists the `exec` and `port-forward` calls.
As a viewer, reads work and changes, `exec` and `port-forward` are `Forbidden` from the cluster.

Inference proxy (spec 09 §7.4, doc 10 §8): every endpoint's `url` is `{hub}/ep/{endpointId}/v1`,
an OpenAI-compatible base URL.

Token usage (spec 12, the LiteLLM add-on): with `HUB_LITELLM_URL` set, `POST`s to
`/v1/chat/completions`, `/v1/completions` and `/v1/embeddings` (also without `/v1`, and with
doubled or trailing slashes) go through LiteLLM, which counts their tokens and calls the model
server back through the internal upstream listener (`HUB_UPSTREAM_ADDR`). URLs, tokens and the
portal's "Try it" don't change. The hub:

- sends LiteLLM the body with `"model"` set to the endpoint ID (other fields byte for byte; at
  most 8 MiB, otherwise `413 request_too_large` in OpenAI format; a body that isn't a JSON
  object is `400 invalid_request_body`) and the caller's derived virtual key
  (`sk-hub-` + HMAC of the token ID, or of the user ID for portal sessions; never stored);
- creates LiteLLM users, keys and models on first use, and keeps the models in sync (one per
  Ready endpoint, `cooldown_time: 0`) at start, on endpoint changes and every 60 s; revoking a
  token deletes its key, best-effort (its usage stays attributed to it);
- answers with the served model name in `"model"` (LiteLLM says the endpoint ID), drops
  LiteLLM's `x-litellm-*` and `llm_provider-*` headers, and streams as before. A streaming
  client that didn't ask for `stream_options.include_usage` gets no usage chunk;
- passes LiteLLM's error answers on with their status, `type`, `code` and `param`, but with
  `error.message` cut down to what the model server said: no `litellm.*Error:` prefixes,
  model groups, deployments, fallbacks or cooldowns, and the served model name instead of the
  endpoint ID. A cooldown is a `429` of type `rate_limit_error`. Error bodies that aren't JSON
  pass through;
- answers `503 metering_unavailable` (OpenAI format) when LiteLLM can't take a metered call
  (down, refusing the hub's key, or refused by the upstream listener):
  calls never bypass metering. Other paths (`/v1/models`, a server's own UI) go straight through
  the tunnel, unmetered. llama.cpp's non-OpenAI `/completion` and `/embedding` stay unmetered.

Usage counts include failed calls (`errors`): LiteLLM records them with an estimated prompt
token count, which the hub doesn't subtract. LiteLLM writes spend in batches, so a call shows
up in `/api/v1/usage` about 10 seconds later. Usage of deleted endpoints, users and tokens
stays (rows keep the IDs, without names).

`GET /api/v1/inference` and `GET /api/v1/inference/{id}` give viewers, operators and admins the
full endpoint, and users only `{"id", "name", "model", "phase", "url"}` (no cluster, runtime or
env; `clusterId` is no filter for them), enough to find and call it.

Endpoint `env` values are not secret: every viewer, operator and admin sees them in
`GET /api/v1/inference` and `GET /api/v1/inference/{id}`, and every role with kubectl can read them in the model server's
Deployment through the kube proxy (`view` includes Deployments). Never put API keys, tokens or
passwords in them.

| Method | Path | Who | Result |
|---|---|---|---|
| `GET`, `HEAD`, `POST`, `PUT`, `PATCH`, `DELETE`, `OPTIONS` | `/ep/{endpointId}/*` | any, API token or session cookie | Proxied through the cluster's tunnel to the agent's `/svc/hub-workloads/inf-{name}/8000/*` with the query kept; responses pass through (hardened, see below) and stream (`FlushInterval: -1`, so SSE tokens arrive as they are generated) |

- `Authorization: Bearer hub_pat_...` (the OpenAI SDK's `api_key`) or the session cookie (the
  portal's "Try it"). Anything else is `401` in OpenAI format
  (`{"error":{"message":"...","type":"invalid_request_error","code":"invalid_api_key"}}`); a stale
  cookie is cleared. With the cookie, `POST`, `PUT`, `PATCH` and `DELETE` need our `Origin` (or
  `Sec-Fetch-Site: same-origin`), else `403 csrf`. The password-change gate applies.
- `404 not_found` for an unknown or deleting endpoint, `503 endpoint_not_ready` (with the phase)
  unless it is `Ready`, `503 cluster_not_connected` when its agent has no tunnel, `502
  bad_gateway` when the agent doesn't answer, `400 bad_request` for a path with `.` or `..`
  segments.
- The hub removes `Authorization`, `Cookie` and every `X-Hub-*` header; the model server never
  sees a hub credential.
- Responses are served on the hub's own origin, where the session cookie works, so a model
  server's page (llama.cpp's built-in web UI, or a swapped image) must not run script there.
  The hub drops every `Set-Cookie`, replaces any `Content-Security-Policy` with
  `Content-Security-Policy: sandbox` and sets `X-Content-Type-Options: nosniff` on every
  response, streams included (the headers go out with the first flush). Browsers then show such
  pages without scripts; API clients are unaffected.

```bash
curl -N https://<hub>/ep/<endpointId>/v1/chat/completions --cacert <ca.pem> \
  -H "Authorization: Bearer $HUB_TOKEN" -H 'Content-Type: application/json' \
  -d '{"model":"<name>","stream":true,"messages":[{"role":"user","content":"Hello"}]}'
```

Connect a cluster with the `installCommand` from the create response:

```bash
curl -fsSL '<installUrl>' | kubectl apply -f -
# with a private CA (caRequired: true), download /ca.pem first and compare
# `shasum -a 256 gpucloud-ca.pem` with the sha256 from /api/v1/system/ca:
curl -fsSL --cacert gpucloud-ca.pem '<installUrl>' | kubectl apply -f -
```

Deleting a cluster in the hub does not touch the cluster, and its install URL stops working. To remove
the agent and everything it deployed (every install object carries the label
`app.kubernetes.io/name=hub-agent`):

```bash
kubectl delete namespace,clusterrole,clusterrolebinding -l app.kubernetes.io/name=hub-agent
```

## Development

```bash
make lint    # golangci-lint
make test    # go test -race ./...
make build   # binaries into ./bin
make images  # multi-arch image (buildx, linux/amd64 + linux/arm64), kept in the builder cache
make image-load  # image for this machine, loaded into the local Docker daemon
```

For work across repos, clone [gpucloud-platform](https://github.com/jxdn/gpucloud-platform) and run
`make workspace`: it clones the sibling repos into one folder and writes a `go.work`.


## License

Apache License 2.0. See [LICENSE](LICENSE).
