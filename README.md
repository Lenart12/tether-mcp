<div align="center">
  <img src="web/public/tether-logo.png" alt="Tether" width="96" height="96" />
  <h1>Tether (<code>tether-mcp</code>)</h1>
  <p>Self-hosted <a href="https://modelcontextprotocol.io/">Model Context Protocol (MCP)</a> broker and desktop bridge that lets AI assistants such as Gemini work in isolated Docker sandboxes and on computers you pair with it.</p>

  <p>
    <a href="https://github.com/Lenart12/tether-mcp/actions/workflows/ci.yml"><img src="https://github.com/Lenart12/tether-mcp/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
    <a href="https://github.com/Lenart12/tether-mcp/releases"><img src="https://img.shields.io/github/v/release/Lenart12/tether-mcp?display_name=tag" alt="Release" /></a>
    <a href="https://github.com/Lenart12/tether-mcp/pkgs/container/tether-broker"><img src="https://img.shields.io/badge/ghcr.io-tether--broker-2496ED?logo=docker&logoColor=white" alt="GHCR" /></a>
    <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/Lenart12/tether-mcp" alt="Go Version" /></a>
    <a href="LICENSE"><img src="https://img.shields.io/github/license/Lenart12/tether-mcp" alt="License: AGPL-3.0" /></a>
  </p>

  <img src="docs/preview.png" alt="Tether UI preview" width="880" />
</div>

```mermaid
flowchart LR
    Client["AI Assistant / MCP Client\n(e.g. Gemini)"] -->|HTTPS + OAuth 2.1\nStreamable HTTP /mcp| Proxy["HTTPS Reverse Proxy"]
    Proxy --> Broker["tether-broker\n(Go + SQLite + Web UI)"]
    Broker -->|Docker Engine API| Sandbox["Cloud Sandboxes\n(Ephemeral & Persistent)"]
    Host["tether-host\n(Desktop App / Headless)"] -->|WSS\n/ws/host| Proxy
```

## Features

- **Cloud Sandboxes:** Ephemeral scratch containers (auto-reaped on idle) and persistent named workspaces under `/workspace`.
- **Paired Desktop Hosts (`tether-host`):** Cross-platform desktop app (Linux, Windows, macOS) with system tray, sleep prevention, folder picker, and headless (`--no-ui`) mode.
- **Live Web & Desktop UI:** Real-time session timeline, reviewable file diffs, interactive background task controls, workspace file browser/download, and session handoff cards.
- **Skills & Rules Sync:** Watches local `~/.agents/skills`, `~/.gemini/skills`, `~/.gemini/config/rules`, and `~/.gemini/config/plugins` and syncs them to cloud sandboxes.
- **Post-Quantum Safe Auth & Transport:** Uses ML-DSA-87 host identities, HS512/SHA-512 tokens, and TLS 1.3 with ML-KEM hybrid key exchange.

---

## Quickstart: Self-Hosting `tether-broker`

### 1. Prerequisites

- Docker Engine with Compose plugin
- A domain name behind an HTTPS reverse proxy (Caddy, Nginx, Traefik)
- A Google Cloud OAuth 2.0 Web Client ID (for user sign-in via Google OIDC) with authorized redirect URI:
  ```
  https://tether.example.com/oauth/google/callback
  ```

### 2. Configure Environment

```bash
git clone https://github.com/Lenart12/tether-mcp.git
cd tether-mcp
cp .env.example .env
```

Edit `.env` and set at minimum:

- `TETHER_PUBLIC_URL` — your external HTTPS URL (e.g. `https://tether.example.com`)
- `TETHER_HOST_DATA_DIR` — absolute path on the Docker host matching `./data`
- `TETHER_GOOGLE_CLIENT_ID` and `TETHER_GOOGLE_CLIENT_SECRET`
- `TETHER_ALLOWED_EMAILS` — comma-separated list of permitted Google email addresses (strongly recommended)

### 3. Start with Docker Compose

Using prebuilt images from GitHub Container Registry:

```bash
docker compose -f deploy/docker-compose.yml --env-file .env pull
docker compose -f deploy/docker-compose.yml --env-file .env up -d
```

Or build both images locally:

```bash
make docker-up
```

### 4. Reverse Proxy (Example: Caddy)

Caddy handles TLS, WebSockets (`/ws/host`), and Server-Sent Events (`/api/events/stream`) out of the box:

```caddyfile
tether.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

Verify the broker is healthy:

```bash
curl -fsS https://tether.example.com/healthz
```

---

## Connecting an MCP Client (e.g. Gemini)

> **Note:** Google currently requires Gemini's language to be set to **English** to add custom MCP connectors.

1. Open `https://tether.example.com` and sign in.
2. Add the MCP server URL in your client:
   ```
   https://tether.example.com/mcp
   ```
3. Complete the OAuth 2.1 + PKCE sign-in and consent flow when prompted.
4. In a new chat, call `bootstrap_guide()` for a guided setup check, or `init_workspace()` to list available targets and workspaces.

---

## Installing & Pairing `tether-host`

Download the latest release for your OS from [GitHub Releases](https://github.com/Lenart12/tether-mcp/releases):

- **Linux (Desktop):**
  - `tether-host-linux-amd64.deb` (Ubuntu / Debian)
  - `tether-host-linux-amd64.rpm` (Fedora / RHEL / openSUSE)
  - `Tether-x86_64.AppImage` (universal single-file executable)
  - `tether-host-linux-amd64.tar.gz` (portable binary; requires GTK 3, WebKitGTK 4.1, and Ayatana AppIndicator)
- **Linux (Headless):** `tether-host-headless-linux-amd64.tar.gz` / `arm64`
- **Windows:**
  - `tether-host-windows-amd64.msi` (installer, uses built-in WebView2)
  - `tether-host-windows-amd64.zip` (portable `tether-host.exe`)
- **macOS:** `Tether-darwin-arm64.zip` (`Tether.app`)

> **macOS note:** Release builds of `Tether.app` are currently unsigned. On first launch, right-click `Tether.app` → **Open** (or remove the quarantine attribute with `xattr -dr com.apple.quarantine Tether.app`).

### Pairing a Computer

1. In the Tether web UI, go to **Machines → Pair a computer** to generate a single-use pairing code (`XXXX-XXXX`, valid for 10 minutes).
2. Launch `tether-host`, enter your broker URL and pairing code, and approve the host in the web UI.
3. For headless servers or CLI usage:
   ```bash
   tether-host --no-ui --broker https://tether.example.com --pair-code XXXX-XXXX --workspaces ~/src
   ```

---

## Configuration Reference

### `tether-broker` Environment Variables

| Variable | Default | Description |
|---|---|---|
| `TETHER_LISTEN_ADDR` | `:8080` | HTTP listen address |
| `TETHER_PUBLIC_URL` | `http://localhost:8080` | External HTTPS origin of the broker |
| `TETHER_DATA_DIR` | `./data` | SQLite DB, workspaces, and synced bundles path |
| `TETHER_HOST_DATA_DIR` | `$TETHER_DATA_DIR` | Host-side absolute path to `data/` when running in Docker |
| `TETHER_GOOGLE_CLIENT_ID` | *(empty)* | Google OIDC client ID |
| `TETHER_GOOGLE_CLIENT_SECRET` | *(empty)* | Google OIDC client secret |
| `TETHER_ALLOWED_EMAILS` | *(empty)* | Comma-separated allowed Google emails |
| `TETHER_OAUTH_ALLOWED_REDIRECT_HOSTS` | *(empty)* | Optional allowlist for OAuth DCR redirect hosts |
| `TETHER_SANDBOX_LABELS` | *(empty)* | Comma-separated Docker labels for sandbox containers (`key=value` or `key`) |
| `TETHER_SANDBOX_IMAGE` | *auto* | Override sandbox image (matches broker version by default) |
| `TETHER_SANDBOX_DEFAULT_WORKSPACE` | `/workspace` | Default working directory inside sandboxes |
| `TETHER_SANDBOX_IDLE_TTL` | `30m` | Idle timeout before sandboxes sleep/reap |
| `TETHER_SANDBOX_REAPER_INTERVAL` | `30s` | Interval for checking idle sandboxes |
| `TETHER_SANDBOX_MEMORY_MB` | `2048` | Memory limit per sandbox container (MiB) |
| `TETHER_SANDBOX_CPUS` | `2` | CPU limit per sandbox container |
| `TETHER_LOG_LEVEL` | `info` | Log level (`debug`, `info`, `warn`, `error`) |
| `TETHER_LOG_FORMAT` | `text` | Log output format (`text`, `json`) |
| `TETHER_DISABLE_UPDATE_CHECK` | `0` | Set to `1` to disable GitHub Releases update checks |
| `TETHER_DEV_AUTH` | `0` | Dev-only local token endpoint (loopback `TETHER_PUBLIC_URL` only) |

### `tether-host` CLI Flags

Run `tether-host --help` for all flags. Key flags include `--broker`, `--pair-code`, `--name`, `--workspaces`, `--default-workspace`, `--sleep-mode` (`off|while_active|always`), `--no-ui`, `--install-desktop`, and `--version`.

---

## Building from Source

Requirements: Go 1.26+, Node.js 22+, and on Linux desktop builds `libgtk-3-dev`, `libwebkit2gtk-4.1-dev`, and `libayatana-appindicator3-dev`.

```bash
make build-broker        # Builds web UI + bin/tether-broker
make build-host          # Builds web UI + bin/tether-host (Linux desktop)
make build-host-windows  # Cross-compiles bin/tether-host.exe
make test                # Runs race-enabled unit tests
```

---

## Security & License

- See [SECURITY.md](SECURITY.md) for the security model and vulnerability reporting.
- Licensed under the **GNU Affero General Public License v3.0** ([LICENSE](LICENSE)).
