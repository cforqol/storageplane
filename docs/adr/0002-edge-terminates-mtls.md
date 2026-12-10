# 2. Edge proxy terminates mTLS (product-agnostic)

Status: accepted

Client mTLS is terminated by a reverse proxy in front of the gateway. Which product is used (Caddy, Traefik, nginx, Envoy, a managed load balancer) is a deployment choice and must not appear in gateway code. Contract:

- The proxy verifies client certificates against the private CA and sets an identity header carrying the verified CN. Header name is configurable (default `X-Client-CN`); the proxy must overwrite any client-supplied value.
- The gateway trusts the header only from configured trusted proxy addresses (loopback by default, CIDR configurable for container networks) and ignores it from any other peer.
- Dev mode: loopback-only listener with a flag-supplied identity, no proxy.
- Certificate issuance (e.g. step-ca) and revocation are operator concerns documented in the runbook (`docs/runbooks/revocation.md`); short-lived device certificates are recommended.
