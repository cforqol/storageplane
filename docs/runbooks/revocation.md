# Client certificate issuance and revocation

Audience: the operator of a deployment. Examples are illustrative: the gateway does not care
which proxy or CA you use, and nothing here names a product you must pick. Commands show
the idea; check them against your own tools.

## What does what

```
device --mTLS(1)--> edge proxy --http + identity header(2)--> gateway --mTLS(3)--> rclone serve webdav --> storage
```

1. **Device to proxy.** The proxy verifies the client certificate against your *edge CA* and
   takes the identity (the CN) from the verified certificate. This is the only place a device
   certificate is checked.
2. **Proxy to gateway.** The proxy sets the identity header (`X-Client-CN` by default),
   replacing anything the client sent. The gateway trusts the header only from peers listed in
   `identity.trusted_proxies` (and, if configured, with the shared secret). It never sees the
   certificate.
3. **Gateway to rclone.** One dedicated *upstream CA* per remote. rclone accepts only clients
   whose certificate that CA signed (`--client-ca`), and the gateway trusts only a server
   certificate that CA signed. Devices play no part here.

Facts that shape every step below:

- **Neither the gateway nor `rclone serve` checks revocation.** There is no CRL or OCSP
  support in either. `rclone serve` does not authorize on the client CN: it only checks the
  chain (from 1.63 it takes a user name from the CN when `--client-ca` is set, advisory
  GHSA-hr55-97hj-34hr, but this profile authorizes nothing on it). Revocation of a device has to happen at the proxy, in the gateway's grants, or by
  expiry.
- **Access is decided by the CN in the gateway's grants** (`remotes[].grants`, default deny).
  A valid certificate whose CN has no grant sees nothing: `GET /r` answers 200 with an empty
  list and every path route answers 403 (details under "Revoke a device certificate").
- **Short lived certificates are the main control.** Revocation lists are a supplement for the
  time until a certificate expires.

## Issue a device certificate

Choose a CN that identifies the device or person and is unique and never reused (the grant
names it). Keep the edge CA key offline or in a secret store; it must not be on the proxy or
the gateway host.

1. **Generate the key on the device** (or on a trusted provisioning host) and make a CSR. The
   private key never leaves its owner.

   ```
   openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
     -keyout device-1.key -out device-1.csr -subj "/CN=device-1"
   ```

   The edge CA must fix the subject to the CN only (ignore any subject the requester put in
   the CSR). The example proxy takes the CN from the RFC 2253 subject string and refuses a
   certificate whose subject contains a backslash (`O=x\,CN=device-1`), so a subject
   that needs escaping is refused at the edge (#83). Keep it to the CN so no other field can
   matter.

2. **Sign it with the edge CA**, client authentication only, and a short lifetime (days, not
   years; pick what you can renew reliably, for example 7 to 30 days).

   ```
   printf 'basicConstraints=CA:FALSE\nkeyUsage=digitalSignature\nextendedKeyUsage=clientAuth\n' > ext.cnf
   openssl x509 -req -in device-1.csr -CA edge-ca.pem -CAkey edge-ca.key -CAcreateserial \
     -days 14 -extfile ext.cnf -out device-1.crt
   ```

   An ACME or certificate-management service that issues short lived client certificates does
   the same job; the gateway only needs the CN to match.

3. **Grant the CN** in the gateway config, then reload:

   ```
   grants:
     - {cn: device-1, prefix: /, mode: rw}      # or ro; a prefix narrows it
   ```

   `kill -HUP <gateway pid>` re-reads the file (the gateway keeps serving; a file that fails to
   load is logged as `reload failed: keeping the current configuration` and changes nothing).

4. **Deliver** the certificate and key to the device over a channel you trust, and record the
   CN, serial number, expiry and owner in your inventory.

5. **Check it end to end** with the device certificate:

   ```
   curl --cacert edge-server-ca.pem --cert device-1.crt --key device-1.key https://gateway.example/r
   ```

   The remote should be listed with its `capabilities`. A request without a certificate, or
   with one from another CA, must be refused by the proxy, never reach the gateway.

Renewal is a new issuance with the same CN: no config change is needed, and the old certificate
simply expires.

## Revoke a device certificate

Pick the fastest control that is available, and do the rest as well.

### 1. Remove the grant (takes effect within moments of the reload, whatever the proxy does)

Delete the device's `grants` entries (or the CN from a shared one) and reload:

```
kill -HUP <gateway pid>
```

The reload swaps the identity settings and every remote's grants first, then probes the remotes
again (write probe and feature report, all together, cut off after 45 seconds). The grants are
live as soon as the file is read and the clients are built, which takes milliseconds: the
revocation does not wait for any probe, and a remote whose upstream is slow, hangs or is down
delays only its own capabilities. Until a remote's probe finishes it keeps the capabilities it
had; a probe that fails or does not finish in time leaves that remote read-only. The log line
`identity and grants reloaded: probing the remotes` marks the moment the grants took effect;
`configuration reloaded` (it carries `took`) marks the end of the probes. A newer SIGHUP during
the probes ends that reload early and applies the newer file at once.

What can still delay or stop it:

- **The file does not load** (YAML or validation error, a `secret_env` variable that is unset):
  the reload fails as a whole with `reload failed: keeping the current configuration`, and the
  old grants stay in force, the revoked CN included. Fix the file and reload again.
- **A remote's upstream CA, certificate or key cannot be read**: this does not block the
  reload. The remote keeps its previous upstream client and capabilities, its new grants still
  apply, and the log says `remote cannot be built` with the reason. A new remote in that state
  is not served. Fix the file and reload again to give it the new credentials.

From the moment the grants are live, a new request with that CN (now a CN without grants) is
answered as follows. A request that was already running finishes. This does not depend on the
proxy, the certificate's lifetime or any revocation list.

| Request | Answer |
| --- | --- |
| `get`, `stat`, `ls`, `put`, `mkdir`, `mv`, `rm` on `/r/<remote>/...` | `403 {"error":"forbidden","retryable":false}` |
| the same with a missing or invalid `path` | the same 403: the grant check comes before path validation, so no 400 |
| a remote that does not exist (1.1) | the same 403, byte for byte: remote names cannot be probed |
| `GET /r` | `200 {"remotes":[]}`: an empty list, not an error |
| any route but `GET /healthz` (which needs no identity) from an untrusted peer, with a missing or wrong shared secret, or with no identity header | 401, which is not a revocation answer: the request never reached the grant check (log: `identity rejected` with `reason`) |

Only a CN that still holds a grant on a remote gets 400 for a bad path, 404 for a missing
object and so on. A CN whose grants were narrowed (not removed) gets 403 for paths outside
them, after path validation.

**Where it is logged.** Every 403 above on a path route writes a WARN record `access denied`
with `remote`, `op` and `cn_hash` (without an identity: `access denied: no identity`). The
record carries no path and no CN. `GET /r` writes no denial and nothing from the router above
DEBUG (only a DEBUG `remotes listed` with the count; the generic one-line `request` record is
still written), so an empty list leaves no denial in a default (`info`) log:
do not treat the absence of denials as proof that the CN stopped calling `GET /r`. A CN's
hash is `sha256(CN)` in hex, first 12 characters: compare it with the hash you compute for the
revoked CN to find its requests (CNs themselves are never logged). Example:
`printf %s device-1 | sha256sum | cut -c1-12`.

**Verify with the revoked CN**, through the proxy or straight to the gateway with the
identity header (the gateway accepts the header only from a trusted proxy peer; on the
loopback listener use `127.0.0.1`). When `identity.secret_env` is set, add
`-H "X-Proxy-Secret: $SECRET"` (or your `identity.secret_header`; `$SECRET` is the value of
that variable) to both requests, or they get 401:

```
curl -s -w ' %{http_code}\n' -H 'X-Client-CN: device-1' 'http://127.0.0.1:8080/r/<remote>/stat?path=/'
curl -s -w ' %{http_code}\n' -H 'X-Client-CN: device-1' 'http://127.0.0.1:8080/r'
```

Expect `{"error":"forbidden","retryable":false} 403` for the first and `{"remotes":[]} 200` for
the second. Then check that the log holds an `access denied` record with the `cn_hash` of the
revoked CN for the first request. A 200 with the remote listed, or any answer other than 403
(and 401, below) on a path route, means the grant is still in force: look for `reload failed` in the log. A
401 means the request never reached the grant check (the log says `identity rejected`): fix
the peer, the secret header or the identity header and repeat.

### 2. Make the proxy refuse the certificate

So that a revoked device cannot even connect, and so that the same CN cannot be reissued
elsewhere by mistake, publish the revocation at the edge. Common ways, all proxy-specific
and examples only:

- a **CRL** signed by the edge CA and loaded by the proxy (nginx `ssl_crl`, Envoy
  `crl`, HAProxy `crl-file`, and similar settings); reload the proxy after updating it;
- **OCSP** where your proxy and CA support it;
- a **deny list** of CNs or serial numbers in the proxy's own configuration, mapped to a
  refusal before the request is passed on.

Verify: a request with the revoked certificate no longer reaches the gateway (the proxy
answers with its own TLS or 4xx error), and the gateway log shows no further requests with
its `cn_hash`.

### 3. Let it expire

With short lifetimes the certificate stops working by itself. Do not rely on this alone for a
lost device or a compromised key: do steps 1 and 2 now, and keep the CN revoked (grant
removed) at least until the certificate's `notAfter` has passed. Never reissue a revoked CN to
another holder.

### 4. If the edge CA key is compromised

Every certificate that CA signed is suspect. Create a new edge CA, give the proxy the new CA
file as its client CA (a bundle of both during a short overlap if you must keep devices
online), reissue device certificates, and drop the old CA from the proxy. Then rotate
everything that trusted the old CA's output: re-check the grants against your inventory.

## Rotate the gateway's credential for an upstream

This is the revocation of the gateway-to-rclone leg. Do it when a gateway host, its
`certs/` directory or the upstream CA key may be exposed. Because `rclone serve` checks only
the chain, the way to revoke the old client certificate is to stop trusting its CA: the
upstream CA is dedicated per remote, so nothing else is affected.

Keep this order. Switching rclone to the new server certificate before the gateway trusts the
new CA makes every gateway call fail TLS verification until the gateway is reloaded, an outage
at the moment you are in a hurry. `upstream.ca` and rclone's `--client-ca` both accept a PEM
bundle of several CA certificates, which is what makes a gap-free rotation possible.

0. **Prepare**: create a new upstream CA and issue from it (a) the rclone server certificate
   (with the DNS name or IP the gateway dials) and (b) the gateway's new client certificate
   (`clientAuth`). Nothing changes yet.
1. **The gateway trusts old and new CA.** Set `upstream.ca` to a bundle of the old CA and the
   new CA (keep the old `cert` and `key`), then `kill -HUP`. Requests still work: rclone still
   presents the old server certificate.
2. **rclone gets the new server certificate** and a `--client-ca` bundle of old CA and new CA,
   then restart `rclone serve`. The gateway verifies the new server certificate against the
   bundle, and rclone still accepts the old gateway certificate.
3. **The gateway switches to the new client material**: `upstream.cert` and `upstream.key` from
   the new CA (`upstream.ca` may stay the bundle), then `kill -HUP`. The reload rebuilds the
   upstream client from the files, probes the write path again and swaps. If the probe fails,
   the remote is served read-only and the log says so.
4. **Drop the old CA** from rclone's `--client-ca` file and restart `rclone serve`. Only this
   step revokes the old gateway certificate: until it is done rclone still accepts anyone
   holding it (steps 1 to 3 revoke nothing). If the old key is known to be exposed, do not
   stop after step 3.

**Verify** after each step that a request through the gateway succeeds. After step 4 also check
that `GET /r` shows `writable: true` for a read-write remote and that a connection to rclone
with the old certificate fails the TLS handshake.

If the proxy-to-gateway shared secret (`identity.secret_env`) is what leaked, change the value
in the environment of both sides and **restart** the gateway: the variable is read from the
process environment, which a reload cannot change. The gateway accepts one shared secret, so
there is a short window of 401 answers between the moment one side has the new value and the
moment the other has it. Change both together; the window lasts about as long as a gateway
restart.

## What reload does not change

`-listen`, `listeners.admin` and `listeners.unix_socket` are bound at startup: change them with
a restart (a reload logs `listeners changed`). Flags (`-rclone-bin`, `-log-level`) also need a
restart.

## Objects the gateway no longer reaches (1.1)

Since 1.1 the gateway answers 400 on every route for a final path segment ending in
`.rclonelink` and for any segment starting with `.storageplane-probe-`. Objects that already
exist under such names cannot be read, renamed or removed through the gateway. Clean them on
the backend directly: list with `rclone lsf --recursive <remote>:` and filter for
`.rclonelink` or `.storageplane-probe-`, then `rclone deletefile` or `rclone purge` the
leftovers, or rename the objects. `ls` through the gateway still shows `.rclonelink` entries
(it hides only the probe prefix), so a listing is not proof the object is usable.

## Checklist

Issuing: key made by its owner, CN unique and never reused, `clientAuth` only, short lifetime,
grant added and reloaded, end-to-end request tested, inventory updated.

Revoking: grant removed and reloaded (`identity and grants reloaded` in the log), a path request with the revoked CN answers 403 and `GET /r` an empty list (`access denied` with its `cn_hash` in the log), proxy refuses the
certificate (CRL, OCSP or deny list), later requests show no activity for its `cn_hash`,
inventory updated, CN kept unused until `notAfter`.

Rotating the upstream credential: new CA, gateway trusts the bundle (reload), rclone on the new
server certificate with a client-ca bundle, gateway on the new client certificate (reload, probe
ok), old CA removed from rclone (step 4: the only revoking step), old gateway certificate refused.

## Dev mode and the admin listener

With `-dev` the admin listener (`listeners.admin`: healthz and metrics) refuses, with the same
403 as the client listener, a request whose `Host` is not loopback and any request that carries
an `Origin` header (`dev mode request refused` in the log, with `reason`). This closes DNS
rebinding against it from a browser on the developer machine. A loopback `Host` without `Origin`
(curl, a local Prometheus) is served, so a scraper must target `localhost` or a loopback IP
(`127.0.0.1`, `[::1]`): any other name, even one that resolves to loopback, is refused with 403
`host_not_loopback`. Without `-dev` the admin listener is not guarded: bind it
to loopback or an internal interface only.
