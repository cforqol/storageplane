#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# End-to-end checks through the example proxy: mTLS at the edge, identity from
# the verified certificate, grants in the gateway, a real rclone behind it.
# Expects the stack to be up (see README.md) and ./certs to exist.
set -euo pipefail
cd "$(dirname "$0")"

base="${BASE:-https://localhost:8443}"
failed=0

# req <client cert: none | dir/name> <method> <target> [curl args...] -> HTTP status ("000" when TLS refuses)
req() {
  local who="$1" method="$2" target="$3"
  shift 3
  local args=(--silent --output /dev/null --write-out '%{http_code}' --max-time 20 --cacert certs/edge/ca.pem --request "$method")
  if [[ "$who" != none ]]; then
    args+=(--cert "certs/$who.crt" --key "certs/$who.key")
  fi
  curl "${args[@]}" "$@" "$base$target" || true
}

# body <client cert> <target> -> response body of a GET
body() {
  curl --silent --max-time 20 --cacert certs/edge/ca.pem --cert "certs/$1.crt" --key "certs/$1.key" "$base$2" || true
}

check() { # check <name> <want> <got>
  if [[ "$2" == "$3" ]]; then
    echo "ok    $1"
  else
    echo "FAIL  $1: want $2, got $3"
    failed=1
  fi
}

# refusal <status>: "refused" when the edge turned the request away, either by
# closing the TLS connection (000) or with nginx's own 400 for a missing or
# unverifiable client certificate. The request never reaches the gateway.
refusal() {
  case "$1" in
    000 | 400) echo refused ;;
    *) echo "answered $1" ;;
  esac
}

echo "waiting for the stack"
ready=0
for _ in $(seq 1 60); do
  if [[ "$(req clients/device-1 GET /r)" == 200 ]]; then ready=1; break; fi
  sleep 1
done
if [[ "$ready" != 1 ]]; then
  echo "FAIL  the stack did not become ready"
  exit 1
fi

# The edge: no certificate, or one from a CA the proxy does not trust, gets no answer.
check "no client certificate is refused" refused "$(refusal "$(req none GET /r)")"
check "certificate from an untrusted CA is refused" refused "$(refusal "$(req rogue/device-1 GET /r)")"

# A subject that needs RFC 2253 escaping (O=x\,CN=device-1) must not yield a CN (#83).
check "a certificate whose subject needs escaping is refused by the edge with 400" 400 "$(req clients/dnescape GET /r)"

# Private keys are written mode 0600 (#87, I-7).
loose="$(find certs -name '*.key' -not -perm 0600 | wc -l | tr -d ' ')"
check "every generated private key is mode 0600" 0 "$loose"

# Valid certificate, no grant: nothing visible and nothing usable.
check "stranger lists no remotes" '{"remotes":[]}' "$(body clients/stranger /r)"
check "stranger gets 403 on ls" 403 "$(req clients/stranger GET '/r/files/ls?path=/')"
check "stranger gets 403 on put" 403 "$(req clients/stranger PUT '/r/files/put?path=/x' --data-binary x)"

# A forged identity header is overwritten by the proxy with the certificate's CN.
check "forged identity header does not grant access" 403 \
  "$(req clients/stranger GET '/r/files/ls?path=/' -H 'X-Client-CN: device-1')"
check "forged identity header cannot lift a read-only grant" 403 \
  "$(req clients/reader PUT '/r/files/put?path=/forged.txt' -H 'X-Client-CN: device-1' --data-binary x)"

# The read-write device: a full round trip through the real rclone.
check "device-1 sees the remote" files "$(body clients/device-1 /r | sed -n 's/.*"remotes":\[{"name":"\([^"]*\)".*/\1/p')"
check "the remote reports it is writable" true "$(body clients/device-1 /r | sed -n 's/.*"writable":\(true\|false\).*/\1/p')"
check "device-1 puts" 204 "$(req clients/device-1 PUT '/r/files/put?path=/hello.txt' --data-binary 'hello e2e')"
check "device-1 gets it back" 'hello e2e' "$(body clients/device-1 '/r/files/get?path=/hello.txt')"
check "device-1 lists it" 200 "$(req clients/device-1 GET '/r/files/ls?path=/')"
check "device-1 removes it" 204 "$(req clients/device-1 DELETE '/r/files/rm?path=/hello.txt')"
check "the object is gone" 404 "$(req clients/device-1 GET '/r/files/stat?path=/hello.txt')"
check "a reserved probe-prefix name is refused with 400" 400 "$(req clients/device-1 PUT '/r/files/put?path=/.storageplane-probe-x' --data-binary x)"
check "a .rclonelink name is refused with 400" 400 "$(req clients/device-1 PUT '/r/files/put?path=/x.rclonelink' --data-binary x)"
# Nothing was created upstream by the refused writes: the listing has no such name.
listing="$(body clients/device-1 '/r/files/ls?path=/')"
check "the listing shows a successful read" 200 "$(req clients/device-1 GET '/r/files/ls?path=/')"
check "nothing reserved was created upstream" 0 "$(printf '%s' "$listing" | grep -c -e storageplane-probe -e rclonelink || true)"
# An unknown remote and a not-granted one answer the same 403 and body; both curls must have succeeded.
unknown_status="$(req clients/device-1 GET '/r/nope/ls?path=/')"
stranger_status="$(req clients/stranger GET '/r/files/ls?path=/')"
unknown_body="$(body clients/device-1 '/r/nope/ls?path=/')"
check "an unknown remote answers 403" 403 "$unknown_status"
check "a not-granted remote answers 403" 403 "$stranger_status"
check "an unknown remote has the same body as a not-granted one" "$(body clients/stranger '/r/files/ls?path=/')" "$unknown_body"
check "the refusal body is not empty" true "$([[ -n "$unknown_body" ]] && echo true || echo false)"

# The read-only device reads but cannot write.
req clients/device-1 PUT '/r/files/put?path=/shared.txt' --data-binary shared > /dev/null
check "reader reads" shared "$(body clients/reader '/r/files/get?path=/shared.txt')"
check "reader cannot write" 403 "$(req clients/reader PUT '/r/files/put?path=/nope.txt' --data-binary x)"
check "reader cannot remove" 403 "$(req clients/reader DELETE '/r/files/rm?path=/shared.txt')"
req clients/device-1 DELETE '/r/files/rm?path=/shared.txt' > /dev/null

# The gateway trusts the identity header only together with the shared secret: a
# container on the same network that is not the proxy cannot assert a CN (#73).
# Asked from inside the proxy container, so the peer address is a trusted one.
direct() { # direct <secret or ""> -> HTTP status of GET /r straight at the gateway
  docker compose exec -T -e "S=$1" proxy sh -c \
    'wget -S -O /dev/null --header="X-Client-CN: device-1" ${S:+--header="X-Proxy-Secret: $S"} http://gateway:8080/r 2>&1 | grep -o "HTTP/[0-9.]* [0-9]*" | tail -1 | cut -d" " -f2' 2>/dev/null || true
}
check "a trusted address without the shared secret is refused" 401 "$(direct "")"
check "a wrong shared secret is refused" 401 "$(direct "not-the-secret")"
secret="$(docker compose exec -T proxy printenv PROXY_SECRET | tr -d '\r')"
check "the proxy's shared secret is accepted" 200 "$(direct "$secret")"

# The gateway image bundles the pinned rclone for -rclone-bin (ADR 0006, #35).
bundled="$(docker compose exec -T gateway /usr/local/bin/rclone version 2>/dev/null | head -1 | tr -d '\r' | cut -c1-14 || true)"
check "the gateway image bundles the pinned rclone" "rclone v1.76.1" "$bundled"

exit "$failed"
