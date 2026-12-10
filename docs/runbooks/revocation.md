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
  support in either. `rclone serve` does not read the client CN at all: it only checks the
  chain. Revocation of a device has to happen at the proxy, in the gateway's grants, or by
  expiry.
- **Access is decided by the CN in the gateway's grants** (`remotes[].grants`, default deny).
  A valid certificate whose CN has no grant sees nothing: `GET /r` lists no remotes and every
  object route answers 403.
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

### 1. Remove the grant (takes effect when the reload completes, whatever the proxy does)

Delete the device's `grants` entries (or the CN from a shared one) and reload:

```
kill -HUP <gateway pid>
```

The reload rebuilds every remote and runs each one's write probe and feature report again. The
remotes are handled together and the whole build is cut off after 45 seconds (a remote whose
upstream does not answer in time is served read-only), so a reload takes about as long as the
slowest upstream, a second or two when they are healthy. Do not assume the revocation holds
before the log line `configuration reloaded` (it carries `took`) appears.

From the moment the reload succeeds, new requests with that CN get 403 on every route and
`GET /r` lists nothing for it. A request that was already running finishes. This does not
depend on the proxy, the certificate's lifetime or any revocation list. Confirm in the log:
`configuration reloaded`, and that later requests from the device log `access denied` with
the field `cn_hash`. A CN's hash is `sha256(CN)` in hex, first 12 characters: compare it with
the hash you compute for the revoked CN to find its requests (CNs themselves are never
logged).

If the reload fails (`reload failed`), the old grants are still in force: fix the file and
reload again, or restart the gateway.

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

1. **Create a new upstream CA** and issue from it (a) the rclone server certificate (with the
   DNS name or IP the gateway dials) and (b) the gateway's client certificate (`clientAuth`).
2. **Overlap, if you need zero downtime.** rclone takes one `--client-ca` file, which may
   contain several CA certificates: set it to old CA + new CA, restart `rclone serve`
   with the new server certificate and key.
3. **Point the gateway at the new material**: `upstream.ca` (the new CA), `upstream.cert` and
   `upstream.key` for the remote. `kill -HUP` rebuilds the upstream client from the files,
   probes the write path again, and swaps. If the probe fails, the remote is served read-only
   and the log says so.
4. **Remove the old CA** from rclone's `--client-ca` file and restart `rclone serve`. From now
   on the old gateway certificate is rejected by rclone.
5. **Verify**: a request through the gateway succeeds, `GET /r` shows `writable: true` for a
   read-write remote, and a connection to rclone with the old certificate fails the TLS
   handshake.

If the proxy-to-gateway shared secret (`identity.secret_env`) is what leaked, change the value
in the environment of both sides and **restart** the gateway: the variable is read from the
process environment, which a reload cannot change.

## What reload does not change

`-listen`, `listeners.admin` and `listeners.unix_socket` are bound at startup: change them with
a restart (a reload logs `listeners changed`). Flags (`-rclone-bin`, `-log-level`) also need a
restart.

## Checklist

Issuing: key made by its owner, CN unique and never reused, `clientAuth` only, short lifetime,
grant added and reloaded, end-to-end request tested, inventory updated.

Revoking: grant removed and reloaded (`configuration reloaded` in the log), proxy refuses the
certificate (CRL, OCSP or deny list), later requests show no activity for its `cn_hash`,
inventory updated, CN kept unused until `notAfter`.

Rotating the upstream credential: new CA, overlap bundle, gateway reloaded and probe ok, old CA
removed from rclone, old gateway certificate refused.
