# wackyweb

A small, self-contained web UI for talking to [wackypub](https://github.com/colinrgodsey/wackypub) agents from a desktop or phone browser.

`wackyweb` is a gRPC `AgentService` client of a `wackypub` child process — either a local `wackypub stdio-serve` against a workspace folder, or a remote `wackypub tcp-bridge` (`wss://…/v1/bridge`, `https://…/v1/rpc`, or `host:port`) with a bearer token file. It never embeds wackypub's SDK, serves zero external assets at runtime, and exposes only a fixed set of HTTP routes mapped one-to-one to the RPCs the UI uses.

![Desktop screenshot from sample fixture](docs/screenshot-desktop.png)

<details>
<summary>Phone layout screenshot</summary>

![Phone screenshot from sample fixture](docs/screenshot-phone.png)

</details>

## Features

- **Zero frameworks, 100% offline UI:** embedded HTML, CSS, and vanilla JS with strict `Content-Security-Policy` (`default-src 'self'`).
- **Dark three-pane layout:** collapsible agent sidebar with client-side pinning, message transcript with folded tool runs (`Used N tools`), image upload (`AddMedia`, 10 MiB cap), and a read-only Scratchpad drawer.
- **Local or remote backend:** works against a local workspace (`--ws`) or a remote `wackypub tcp-serve` (`--remote` + `--remote-token-file`).
- **Installable PWA & Web Push (HTTPS / secure contexts):** dynamic `/manifest.webmanifest`, generated generic icons, shell-only Service Worker (`/sw.js` — never caches `/api/*`, `/login`, `/logout`, or `/healthz`), and Go-stdlib RFC 8291 (`aes128gcm`) + RFC 8292 (VAPID) Web Push watching completed agent turns via `SubscribeSession` with same-device turn suppression.
- **Container & Kubernetes ready:** static distroless non-root image, read-only root filesystem friendly, unauthenticated `/healthz`, trusted-proxy & Origin/CSRF support, live token-rotation revocation, and 25s SSE keepalive heartbeats.

## Quick start (local workspace)

1. Build the binary (Go 1.26.12+):

```sh
go build -o wackyweb .
```

2. Create a strong login token file (minimum 32 characters, mode `0600`) outside the repository:

```sh
mkdir -p ~/.config/wackyweb && chmod 700 ~/.config/wackyweb
openssl rand -base64 33 > ~/.config/wackyweb/token
chmod 600 ~/.config/wackyweb/token
```

3. Start on loopback (`127.0.0.1:8787` by default):

```sh
./wackyweb --token-file ~/.config/wackyweb/token --ws /path/to/your/workspace
```

4. Open `http://127.0.0.1:8787` and paste the login token once.

## Remote mode (connecting to a remote wackypub)

Instead of a local workspace directory, point `wackyweb` at a remote `wackypub tcp-serve` over WebSocket (`wss://`), HTTPS RPC (`https://`), or TCP (`host:port`):

```sh
./wackyweb \
  --listen :8787 \
  --token-file ~/.config/wackyweb/login.token \
  --remote wss://bridge.example.com/v1/bridge \
  --remote-token-file ~/.config/wackyweb/remote.token \
  --public-origin https://chat.example.com
```

`--remote` and explicit `--ws` are mutually exclusive.

## Configuration

Settings can be provided via CLI flags, a JSON config file (`--config` or `WACKYWEB_CONFIG`), or `WACKYWEB_*` environment variables. Precedence: **CLI flags > environment variables > config file > defaults**. Unknown JSON keys are rejected at startup.

| Config key | CLI flag | Env var | Default | Description |
|---|---|---|---|---|
| `listen` | `--listen` | `WACKYWEB_LISTEN` | `127.0.0.1:8787` | TCP `host:port` to listen on (loopback by default). |
| `lan` | `--lan` | `WACKYWEB_LAN` | `false` | Bind `:8787` on all interfaces (mutually exclusive with `listen`). |
| `token_file` | `--token-file` | `WACKYWEB_TOKEN_FILE` | *(required)* | Regular file (no world permissions; `0600`/`0400`/`0440`) holding the UI login token (>= 32 characters). |
| `workspace` | `--ws` | `WACKYWEB_WORKSPACE` | `.` | Local wackypub workspace containing `WACKYPUB_ROOT`. |
| `remote` | `--remote` | `WACKYWEB_REMOTE` | *(none)* | Remote `wackypub tcp-serve` (`wss://…`, `https://…`, or `host:port`). |
| `remote_token_file` | `--remote-token-file` | `WACKYWEB_REMOTE_TOKEN_FILE` | *(none)* | Regular file (no world permissions) holding the bearer token for `--remote`. |
| `remote_tls` | `--remote-tls` | `WACKYWEB_REMOTE_TLS` | `false` | Enable TLS for `host:port` remotes. |
| `remote_tls_ca` | `--remote-tls-ca` | `WACKYWEB_REMOTE_TLS_CA` | *(none)* | PEM CA file for `host:port` remotes. |
| `remote_tls_fingerprint` | `--remote-tls-fingerprint` | `WACKYWEB_REMOTE_TLS_FINGERPRINT` | *(none)* | SHA-256 cert pin for `host:port` remotes. |
| `remote_tls_cert` / `remote_tls_key` | `--remote-tls-cert` / `--remote-tls-key` | `WACKYWEB_REMOTE_TLS_CERT` / `WACKYWEB_REMOTE_TLS_KEY` | *(none)* | Client cert/key pair for mTLS `host:port` remotes. |
| `wackypub_bin` | `--wackypub-bin` | `WACKYWEB_WACKYPUB_BIN` | `wackypub` | Path or name of the `wackypub` binary. |
| `public_origin` | `--public-origin` | `WACKYWEB_PUBLIC_ORIGIN` | *(none)* | External `https://` origin when behind a reverse proxy or tunnel. |
| `trusted_proxies` | *(config/env)* | `WACKYWEB_TRUSTED_PROXIES` | *(none)* | Comma-separated proxy IPs/CIDRs trusted for `X-Forwarded-Proto`, `CF-Connecting-IP`, and `X-Forwarded-For`. |
| `data_dir` | `--data-dir` | `WACKYWEB_DATA_DIR` | *(none)* | Writable directory for VAPID keys (`vapid.json`) and push subscriptions (`subscriptions.json`), e.g. a mounted PVC in containers. |
| `app_name` | `--app-name` | `WACKYWEB_APP_NAME` | `wackyweb` | Application name and short name in `/manifest.webmanifest`. |
| `vapid_subject` | `--vapid-subject` | `WACKYWEB_VAPID_SUBJECT` | *(none)* | RFC 8292 VAPID subject (`mailto:` or `https://`) enabling Web Push (requires `data_dir`). |
| `push_allow_private_endpoints` | `--push-allow-private-endpoints` | `WACKYWEB_PUSH_ALLOW_PRIVATE_ENDPOINTS` | `false` | Allow Web Push delivery to loopback/private/internal IPs (local testing only; unsafe in production). |
| `external_links` | *(config)* | *(none)* | `[]` | Optional `[{"label","url"}]` shortcuts shown in the sidebar after login. |

## Running in a container / Kubernetes

Prebuilt multi-arch (`linux/amd64`, `linux/arm64`) distroless images are published to GHCR:

```sh
docker run --rm --read-only \
  -p 127.0.0.1:8787:8787 \
  -v /path/to/secrets:/etc/wackyweb/secrets:ro \
  -v /path/to/data:/var/lib/wackyweb \
  -e WACKYWEB_LISTEN=:8787 \
  -e WACKYWEB_TOKEN_FILE=/etc/wackyweb/secrets/login-token \
  -e WACKYWEB_REMOTE=wss://bridge.example.com/v1/bridge \
  -e WACKYWEB_REMOTE_TOKEN_FILE=/etc/wackyweb/secrets/remote-token \
  -e WACKYWEB_DATA_DIR=/var/lib/wackyweb \
  ghcr.io/colinrgodsey/wackyweb:main
```

Example Kubernetes manifests (Secret template, PVC, non-root read-only Deployment, Service, and Ingress) live under [`deploy/`](deploy/).

## HTTP routes

| Route | Auth | Purpose |
|---|---|---|
| `GET /healthz` | None | Liveness/readiness probe (`200 ok`, reveals nothing). |
| `GET /` | None | Embedded static shell (HTML, CSS, vanilla JS). |
| `GET /manifest.webmanifest` | None | Dynamic PWA manifest (`app_name`, `display: standalone`, embedded icons). |
| `GET /sw.js` | None | Embedded service worker (shell-only cache + push/notificationclick; registered only on secure contexts). |
| `POST /login` | None | Constant-time token check, per-IP + global rate limit, sets `HttpOnly` + `SameSite=Strict` (`Secure` on HTTPS) cookie. |
| `POST /logout` | None | Revokes session and clears cookie. |
| `GET /api/agents` | Session | `ListAgents` + bounded parallel `InspectAgent`. |
| `GET /api/agents/busy` | Session | Cached (~1.5s) `InspectAgentLocks` busy state (`{busy: {agent: {since}}}`; no PIDs or commands). |
| `GET /api/links` | Session | Configured `external_links`. |
| `GET /api/push/config` | Session | Push enablement status and public VAPID key (never private key). |
| `POST /api/push/subscribe` | Session | Registers a device's Web Push subscription (`p256dh`, `auth`, label). |
| `DELETE /api/push/subscribe` | Session | Removes a device's Web Push subscription by endpoint. |
| `POST /api/push/test` | Session | Sends an RFC 8291 encrypted test notification to the subscribed device. |
| `GET /api/agents/{id}/history[?after_seq=N]` | Session | `ReadSession` with optional incremental cursor. |
| `POST /api/agents/{id}/turns` | Session | `AddAndGenerateTurnStream` over SSE (`X-Accel-Buffering: no`). |
| `POST /api/agents/{id}/cancel` | Session | `CancelTurn` (`204` cancelled, `409` idle). |
| `GET /api/agents/{id}/scratchpads[/{entry}[/search]]` | Session | Read-only scratchpad listing, pagination, and search. |
| `POST /api/agents/{id}/media` | Session | `AddMedia` image upload (10 MiB cap). |

## Testing and screenshots

```sh
go vet ./...
go test -race -count=1 ./...
```

A generic sample workspace fixture (`testdata/sample-workspace/`) and a stdlib-only screenshot capture script (`scripts/capture-screenshots.py`) are included for UI verification:

```sh
go build -o wackyweb .
python3 scripts/capture-screenshots.py --out-dir docs --prefix screenshot --agent alpha --pin beta --open-scratchpad
```

## Security

See [SECURITY.md](SECURITY.md).
