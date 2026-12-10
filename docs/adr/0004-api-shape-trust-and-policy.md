# 4. API shape, listeners, trust and policy

Status: accepted

- **Paths as query parameter:** the object path is a `path` query parameter, never part of the URL path, so normalisation and confinement happen in one place. Routes: remotes, r/{remote}/{ls,stat,get,put,mkdir,mv,rm}.
- **stat added:** returns type, size, mtime for one path so clients need not list a parent.
- **Contract first:** an OpenAPI spec for v1 lives in the repo and the conformance suite is checked against it.
- **Two listeners:** the client listener serves the API only. A separate loopback admin listener serves healthz and metrics and needs no identity.
- **Identity trust:** the client listener accepts the identity header only from trusted proxy peers (CIDR allowlist, loopback default) or when listening on a unix socket, with an optional shared secret header between proxy and gateway. Header name is configurable (default `X-Client-CN`). Which proxy terminates mTLS is irrelevant (ADR 0002).
- **Policy:** per remote, a list of grants `{cn, prefix, mode: ro|rw}`; default deny, so an unlisted CN gets 403. Write scoping is per prefix (decided). `remotes` lists only remotes the caller has a grant on.
  - **Nested grants:** the longest matching prefix decides for the path in the request, so a narrower `ro` grant fences its subtree against a wider `rw` one. A directory operation reaches everything below its path, so it also needs every grant of the caller below that path to be `rw` (`Policy.AllowsTree`): `rm` of a directory (recursive or not), `mv` of a directory (the source), and `mv` with `overwrite=true` (the destination) answer 403 otherwise, before any upstream write. Reading is never fenced.
  - **Case-sensitive backend assumed:** prefixes are compared case-sensitively. On a case-insensitive or normalising backend (Dropbox, OneDrive, SMB, local on macOS or Windows) `/A/B` addresses `/a/b` and defeats a nested `ro` fence, so nested grants are only supported on case-sensitive backends; elsewhere use one `rw` grant per remote.
- **Quota:** stateless in the gateway: per-object size cap, request rate limits, and a best-effort check against the backend-reported free space. No accounting counters, because config and state stay per-request or immutable snapshots.
