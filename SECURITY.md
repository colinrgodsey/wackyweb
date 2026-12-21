# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in `wackyweb`, please report it privately rather than opening a public issue:

- Use GitHub's private vulnerability reporting feature (**Security -> Advisories -> Report a vulnerability**) on this repository.
- Include a clear description of the issue, reproduction steps, and the commit or image tag affected.

We will acknowledge receipt and work on a fix before public disclosure.

## Security Model

- `wackyweb` is a narrow HTTP gateway in front of a `wackypub` protocol client (`stdio-serve` locally or `tcp-bridge` to a remote `tcp-serve`). It exposes no generic RPC proxy, no shell endpoint, and no filesystem browser.
- A login token file (`--token-file`, minimum 32 characters, no world permissions: `0600`, `0400`, or `0440` under Kubernetes `fsGroup`) is unconditionally required. Tokens are compared in constant time, rate-limited both per client IP and globally across all addresses with exponential backoff, and never logged or placed in URLs.
- Sessions are stored in memory only behind `HttpOnly`, `SameSite=Strict` cookies (with `Secure` when served over HTTPS directly or via a configured trusted proxy).
- All frontend assets are embedded directly into the binary with zero external runtime fetches and a strict `Content-Security-Policy`.
- Container images run as non-root (`UID 65532`) on `distroless/static` with no shell and support `readOnlyRootFilesystem: true`.
