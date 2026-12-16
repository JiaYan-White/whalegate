# Security Policy

## Reporting a vulnerability

Please report security issues **privately**, not in a public issue:

- Use GitHub's [private vulnerability reporting](https://docs.github.com/en/code-security/security-advisories/guidance-on-reporting-and-writing-information-about-vulnerabilities/privately-reporting-a-security-vulnerability)
  for this repository ("Security" tab → "Report a vulnerability"), or
- contact the maintainer through the address listed on their GitHub profile.

Include the version/commit, the platform, and a minimal reproduction. Please do
not attach real API keys, cookies, `tokens.json`, or vault files. Redact them.

You can expect an acknowledgement within a few days. There is no bug bounty.

## Scope

Whalegate is a local gateway. Its security model assumes:

- The process runs under the user's own Windows account.
- The console is reachable only over loopback, even when `listen` is widened for
  LAN clients. Console requests must carry a loopback `Host` and come from a
  loopback peer; state-changing calls also require the `X-Whalegate: 1` header.
- Upstream credentials never leave the gateway process. Clients receive local
  `sk-local-*` tokens only.
- Upstream API keys, web-session cookies, and WorkBuddy OAuth access/refresh
  tokens are stored in the DPAPI-encrypted vault (Windows). On other platforms
  the vault falls back to a clearly marked, insecure plaintext format; that
  fallback is intended for development only.
- `session_dir/tokens.json` holds locally issued tokens in plaintext with mode
  `0600` by design. It is not an upstream credential store.

Reports that are in scope include, for example: a way to reach the console API
from a non-loopback origin, a way for a platform token to authenticate against a
different platform or `/auto`, secret leakage into logs or HTTP responses, and
header/CRLF injection through platform names or config values.

Out of scope: vulnerabilities that require an already-compromised local account,
attacks that depend on running untrusted code in the same process, and terms-of-
service questions about web-session platforms. The latter are documented in the
main README; use of those platforms is at the user's own risk.

## Supported versions

The project is pre-1.0. Security fixes land on the default branch; there are no
maintained release branches yet.
