# 2. Gateway terminates mTLS

Status: accepted

The gateway terminates client mTLS itself and derives the client CN from the verified peer certificate. There is no `X-Client-CN` header and no mandatory edge proxy. Dev mode is loopback-only with a flag-supplied identity. Revocation: short-lived device certificates plus a serial deny list reloaded on SIGHUP.
