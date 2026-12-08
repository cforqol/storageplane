# 5. berth has no non-gateway mode

Status: accepted

## Context

`berth` is the client app (separate repo). The question (ticket #9) is whether it may also reach storage directly, without the gateway.

## Decision

No. berth reaches storage only through the gateway.

- **One enforcement point:** policy (grants, `read_only` ceiling), quota and size caps, logging and the correlation ID live in the gateway only.
- **No second trust model:** a direct mode would bypass grants, quotas and audit and would need its own trust model next to ADR 0002 and ADR 0004.
- **Offline semantics:** when the gateway is unreachable, berth has no storage access. Any offline behaviour is limited to berth's own local cache or queue and is berth's concern, not the gateway's.

## Alternatives considered

- **Direct mode later (reserve it):** keeps the door open, but reserving it means designing for it now. Every feature would carry the bypass cost below. Rejected.
- **Direct mode now:** works with the gateway down, but bypasses grants, quotas and audit, and splits logging and correlation across two paths. Rejected.

## Consequences

- berth needs only a gateway URL and client certificate; no storage credentials ship with it.
- A gateway outage is a storage outage for berth.
- Revisit only by a new ADR that supersedes this one.
