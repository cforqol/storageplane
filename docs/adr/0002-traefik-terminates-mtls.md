# 2. Traefik terminates mTLS

Status: accepted

Traefik terminates client mTLS and verifies certificates against the private CA. It forwards the verified certificate info (`passTLSClientCert`) to the gateway, which extracts the CN. The gateway trusts that header only from configured trusted proxy addresses (loopback by default, configurable CIDR for container networks) and strips it from all other peers. Dev mode is loopback-only with a flag-supplied identity. Revocation: short-lived device certificates plus Traefik-side CA/CRL handling, runbook before 1.0.
