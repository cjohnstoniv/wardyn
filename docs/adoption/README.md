<!-- Copyright 2025 The Wardyn Authors -->
<!-- SPDX-License-Identifier: Apache-2.0 -->

# Adoption field reports

- Reports from operators running Wardyn on real networks — most often a corporate network, where the failure modes are ones no maintainer's laptop reproduces: TLS-inspecting proxies, allowlist package mirrors, blocked toolchain fetches.
- These record what deployments hit, kept separately from the fix so the next person can find the symptom by searching for it.
- Each report states the symptom as observed, the verified root cause, what would close it, and an acceptance test.

## Reports

> [!IMPORTANT]
> **De-identify before committing.** No employer names, internal hostnames, real
> proxy URLs, ticket ids, or usernames — the technical content is the point and it
> survives redaction intact. Write "a corporate allowlist mirror", not the vendor.

| Report | Status |
|---|---|
| [host-proxy detection is blind on the containerized control plane](host-proxy-detection-blind-on-compose.md) | Fixed in 0.4.1 |
| [`make setup` requires a hand-set `WARDYN_UI_STAGE` behind a pnpm-less mirror](make-setup-requires-ui-stage-on-pnpm-less-mirror.md) | Fixed in 0.4.1 |
| [corporate-network adoption: findings, local fixes, and open gaps](corp-network-onboarding-findings.md) | Most items fixed from 0.4.2 on (credential lapse in 0.7.6); the `ssh_key` key stays in the run's proxy (0.10.0) |
| [per-user AWS SSO behind a corporate proxy](aws-sso-mitm-upstream-proxy.md) | Follow-up after 0.8.6: a tunnel that died after its `200` now leaves an audit row (0.8.7); a bypass-list correction and a lost-reply marker on a spent renewal (0.8.8); the `WARDYN_AWS_SSO_PROXY_INJECT=off` stopgap it names was removed and now refuses boot (0.10.0) |

Reference notes that came out of these reports:

| Note | Covers |
|---|---|
| [a forward proxy bound to loopback](loopback-only-forward-proxy.md) | why sandbox egress can't use it, and `wardyn setup proxy-relay` |
| [authoring Dockerfiles behind a corporate proxy / mirror](corp-image-authoring.md) | corp CA staging, `GOTOOLCHAIN=local`, npm/pnpm proxy ARGs, native agent-binary installs |
