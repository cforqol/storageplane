# 4. API shape, listeners, trust and policy

Status: accepted

- **Paths as query parameter:** the object path is a `path` query parameter, never part of the URL path, so normalisation and confinement happen in one place. Routes: remotes, r/{remote}/{ls,stat,get,put,mkdir,mv,rm}.
- **stat added:** returns type, size, mtime for one path so clients need not list a parent.
- **Contract first:** an OpenAPI spec for v1 lives in the repo and the conformance suite is checked against it.
- **Two listeners:** the client listener serves the API only. A separate loopback admin listener serves healthz and metrics and needs no identity.
- **Identity trust:** the client listener accepts the identity header only from trusted proxy peers (CIDR allowlist, loopback default) or when listening on a unix socket, with an optional shared secret header between proxy and gateway. Header name is configurable (default `X-Client-CN`). Which proxy terminates mTLS is irrelevant (ADR 0002).
- **Policy:** per remote, a list of grants `{cn, prefix, mode: ro|rw}`; default deny, so an unlisted CN gets 403. Write scoping is per prefix (decided). `remotes` lists only remotes the caller has a grant on.
- **Quota:** stateless in the gateway: per-object size cap, request rate limits, and a best-effort check against the backend-reported free space. No accounting counters, because config and state stay per-request or immutable snapshots.
