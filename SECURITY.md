# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in `tether-mcp`, please report it privately using **GitHub Security Advisories** on this repository rather than opening a public issue.

Include a clear description of the issue, reproduction steps, and potential impact. We will acknowledge receipt and work on a fix promptly.

---

## Security Model

| Component | Mechanism | Notes |
|---|---|---|
| **Transport (outbound)** | TLS 1.3 (`SecP384r1MLKEM1024`, `X25519MLKEM768`, `SecP256r1MLKEM768`) | Configured on `tether-host` WebSocket/HTTP clients and broker OIDC HTTP clients. |
| **Host identity & tunnel auth** | ML-DSA-87 (FIPS 204) | Each `tether-host` generates a persistent keypair (`0600` permissions) and signs a 32-byte server challenge nonce on every WebSocket connection. |
| **OAuth 2.1 & UI session JWTs** | `HS512` (512-bit CSPRNG secret) | Broker is both Authorization Server and sole Resource Server; UI tokens use a separate audience and support immediate logout revocation. |
| **Stored token & pairing hashes** | SHA-512 | Refresh tokens and single-use pairing codes are stored only as digests. |
| **OAuth 2.1 PKCE** | `S256` (RFC 7636) | Mandatory for all authorization code flows; codes are single-use and expire after 5 minutes. |

### Deployment Hardening

- **Reverse proxy TLS:** `tether-broker` listens on plain HTTP (`127.0.0.1:8080` by default in Docker Compose) and expects a TLS-terminating reverse proxy in front of it.
- **Access control:** Configure `TETHER_ALLOWED_EMAILS` in production to restrict sign-in to authorized accounts. Keep `TETHER_DEV_AUTH=0` (enforced to loopback-only even if enabled).
- **Docker socket trust boundary:** `tether-broker` mounts `/var/run/docker.sock` to spawn isolated sandbox containers with memory/CPU limits and non-privileged defaults. Run `tether-broker` on a dedicated host or VM and treat broker compromise as equivalent to Docker daemon access.
- **Host pairing:** New desktop hosts require both a short-lived single-use pairing code (`XXXX-XXXX`) and explicit approval in the authenticated web UI, and can be revoked immediately.
