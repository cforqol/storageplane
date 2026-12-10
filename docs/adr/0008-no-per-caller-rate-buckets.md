# 8. No per-caller rate buckets for now

Status: accepted

## Context

The rate limit (`requests_per_second`, `burst`) is one token bucket per remote. A single caller can use it up and starve every other caller of that remote (finding L-4, ticket #79). The finding asks for a bucket per CN or a recorded decision not to.

## Decision

Do not add per-CN buckets in 1.1. Bound the damage a single caller can do with the per-remote controls instead: `limits.max_in_flight` (concurrent requests, 503 beyond), `limits.max_depth` (directories one put may create), and a documented recommendation to set `requests_per_second` and `burst`.

- **State:** a bucket per CN is per-caller state that must be created, expired and capped, or a flood of distinct CNs becomes a memory problem. The gateway holds only per-request or immutable state (ADR 0004).
- **Trust:** CNs come from certificates the operator issues, so callers are known and few; an abusive one can be revoked (`docs/runbooks/revocation.md`).
- **Cost:** the shared allowance is simple to reason about and test. Fair shares need a policy (equal, weighted, per grant) that nobody has asked for yet.

## Alternatives considered

- **Bucket per CN with the same rate:** fair, but multiplies the remote's total admitted rate by the number of callers, so it no longer protects the upstream; it needs a second, remote-wide bucket as well.
- **Per-CN rate in the grant config:** the right shape if fairness is needed, but a config surface to design and keep compatible.

## Consequences

- One caller inside its grants can still use up the remote's allowance and in-flight slots. Operators who need isolation run one remote (or one gateway) per tenant, or revoke the caller.
- Revisit with real quota needs (ticket #30); a per-CN setting would be added to the grants then, with its own ADR.
