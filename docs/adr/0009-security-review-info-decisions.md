# 9. Security review info items: decisions

Status: accepted

## Context

The 1.1 security review left three informational findings (ticket #87): I-2 (`ls` and `stat` entries are not filtered per grant), I-5 (the admin listener has no authentication and `/healthz` discloses the build version) and I-7 (private keys of the compose example were world-readable). Each needs a recorded decision, not a silent default.

## Decision

- **I-2, no per-object filtering:** a grant is a path prefix plus a mode. A caller holding a grant sees every entry (name, size, time, kind) below that prefix and nothing outside it. Narrow the prefix or use another remote to hide objects.
- **I-5, healthz keeps the version; the admin listener stays loopback-only and unauthenticated:** `GET /healthz` returns `{"status":"ok","version":...}` wherever it is served. The admin listener (`listeners.admin`) accepts loopback addresses only, needs no identity and must not be forwarded or exposed. Without it, `/healthz` is on the client listener, which belongs behind the proxy.
- **I-7, keys are mode 0600:** `gen-certs.sh` writes every private key mode 0600 and records `CERT_OWNER` in the git-ignored `.env`; the gateway container runs as that owner, the proxy and rclone run as root. `e2e.sh` checks the mode. The script refuses to run as root unless `CERT_OWNER` is set.

## Reasoning

- **I-2:** per-object rules need an ACL model (who may see which object) that the gateway does not have, and the gateway holds no per-object state (ADR 0004). Callers are identities the operator issues, and a prefix is how access is already granted and audited.
- **I-5:** the version is in the startup log and the `storageplane_build_info` metric anyway, and operators and monitoring rely on it. Removing it changes the router and the OpenAPI contract for little gain, since an attacker who reaches `/healthz` can usually fingerprint the service otherwise. An authenticated admin listener would add a credential to manage for a loopback-only port; the loopback bound, the strict loopback Host check and the documented prohibition on forwarding are the control.
- **I-7:** a readable key is a copy of the credential. 0600 costs only the container user choice, which `CERT_OWNER` makes explicit.

## Alternatives considered

- **Version on the admin listener only:** hides the version from client-side peers, but the client listener then answers `/healthz` differently from the admin one, a contract change the finding did not justify. Reconsider if the version is judged sensitive.
- **Token on the admin listener:** more moving parts for a port that is already loopback-only.
- **Per-grant entry filtering:** see I-2; revisit together with any ACL model (ticket #30).

## Consequences

- Any process on the gateway host can read the counters and `/healthz`; a browser on the host could reach the admin port through DNS rebinding, which the strict loopback Host check refuses.
- Callers learn the names, sizes and times of every object below their prefix.
- The example keys are only as safe as the host account that ran `gen-certs.sh`; real deployments use a real CA (the `step-ca` profile).
