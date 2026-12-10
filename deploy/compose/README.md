# Reference deployment (Docker Compose)

**Examples only.** Nothing here is meant for production as is.

```
client --mTLS--> nginx --http--> gateway --mTLS--> rclone serve webdav --> volume
```

- **nginx** (`nginx:1.27-alpine`) is the mTLS edge on port 8443. It verifies the client
  certificate against the edge CA, takes the CN from the verified certificate and sets it in
  `X-Client-CN`, replacing any value the client sent. An empty CN is not sent at all, and the
  gateway answers 401.
- **gateway** is built from this repository. It trusts the compose subnet `172.28.0.0/16` as
  proxy peer (`identity.trusted_proxies` in `gateway.yaml`) and is not published to the host. The image listens on `127.0.0.1:8080` by default, so the compose file passes `-listen 0.0.0.0:8080` explicitly.
- **rclone** (`rclone/rclone:1.76.1`, pinned by digest, ADR 0006) runs `serve webdav` with mTLS in front of the
  `data` volume. Only the gateway holds a certificate it accepts.

The gateway image also contains the pinned rclone binary (`/usr/local/bin/rclone`, v1.76.1), checked by
`e2e.sh`. This example does not use it: `-rclone-bin` has the gateway run `rclone backend features` and
`rclone about` against the remote spec, which must therefore name storage the gateway container can reach
(the data here lives in the rclone container), so the capabilities `has_dirs`, `move_atomic` and
`can_about` stay false in this example.

The proxy and the gateway share a secret (`PROXY_SECRET`, a fixed example value unless you set
the variable): nginx sends it as `X-Proxy-Secret` and the gateway (`identity.secret_env`) trusts the
identity header only with it, so another container on the compose network cannot impersonate a
CN. `e2e.sh` checks that a request straight to the gateway without it, or with a wrong one, is 401.

The proxy is swappable: any proxy that verifies client certificates and sets the identity
header works. `gen-certs.sh` writes throwaway certificates to `./certs`: private keys are mode
0600 (`e2e.sh` checks it), the gateway container runs as the user that ran the script
(`CERT_OWNER` in the git-ignored `.env` next to `compose.yaml`) and every certificate lives 30
days. Run `gen-certs.sh` as a normal user, not as root: the keys would belong to root and the
gateway would run as root. As root it refuses unless `CERT_OWNER=uid:gid` is set.

The example proxy refuses a client certificate whose subject contains a backslash (nginx
`400`, before the CN is read): in the RFC 2253 string, `O=x\,CN=device-1` would otherwise yield
the CN `device-1` from a certificate that does not carry it as its CN. `e2e.sh` checks this with
`certs/clients/dnescape`. The edge CA must therefore issue certificates whose subject is the CN
only (#83). The rclone upstream is started with `--min-tls-version=tls1.2` (#84).

Grants in `gateway.yaml` for the remote `files`: `device-1` read-write, `reader` read-only.
`stranger` has a valid certificate but no grant.

## Quickstart

```
cd deploy/compose
./gen-certs.sh
docker compose up -d --build --wait
```

As `device-1` (read-write):

```
C="--cacert certs/edge/ca.pem --cert certs/clients/device-1.crt --key certs/clients/device-1.key"
curl $C https://localhost:8443/r
curl $C -X PUT --data-binary 'hello' 'https://localhost:8443/r/files/put?path=/hello.txt'
curl $C 'https://localhost:8443/r/files/get?path=/hello.txt'
curl $C 'https://localhost:8443/r/files/ls?path=/'
```

As `reader` (read-only): use `certs/clients/reader.crt` and `.key`. `get`, `ls` and `GET /r`
work, `put` is refused with 403.

As `stranger`: use `certs/clients/stranger.crt` and `.key`. The certificate is valid, so
`GET /r` answers with an empty remotes list, and `ls`, `put` and the rest answer 403.

`certs/rogue/device-1` is a `device-1` certificate from a CA the proxy does not trust. The
edge refuses it, and the request never reaches the gateway.

## End-to-end checks

With the stack up, run `./e2e.sh` (`BASE` overrides the default `https://localhost:8443`).
It goes through the real proxy and a real rclone and checks:

- no client certificate, and a certificate from an untrusted CA, are refused at the edge;
- `stranger` lists no remotes and gets 403 on `ls` and `put`;
- a forged `X-Client-CN` is overwritten by the proxy: it neither grants `stranger` access nor
  lifts the `reader` read-only grant;
- `device-1` sees the remote, puts, gets, lists and removes an object, and the object is
  then gone (404);
- `reader` reads, but cannot write or remove.

CI runs it in the `e2e` job of `.github/workflows/ci.yml` (generate certificates, `docker
compose up -d --build --wait`, `e2e.sh`, logs on failure, `down -v`). The job is separate from
the unit tests because it needs Docker and takes longer.

## Optional: step-ca

```
docker compose --profile step-ca up -d step-ca
```

This starts a `smallstep/step-ca` service (name `example`, provisioner `devices`) and nothing
more: it is unconfigured. To use it, the operator must issue client certificates from it,
replace `certs/edge/ca.pem` with its root certificate and restart the proxy. **This profile is
not exercised by CI.**

## Startup write probe

At startup the gateway probes the upstream for write support and, if the probe fails, leaves
the remote read-only until the gateway restarts. rclone must therefore be healthy before the
gateway starts. The compose healthcheck on `rclone` and the `service_healthy` dependency of
`gateway` do this; keep them if you adapt the file.

## Teardown

```
docker compose down -v
```

`-v` also removes the `data`, `cache` and `stepca` volumes. `./certs` stays on disk;
`gen-certs.sh` replaces it on the next run.
