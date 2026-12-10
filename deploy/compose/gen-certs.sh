#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Generates the throwaway certificates of the compose example into ./certs.
# EXAMPLE ONLY: every certificate lives 30 days. Private keys are mode 0600. The
# gateway container runs as the user that ran this script (CERT_OWNER in ./.env,
# which compose reads) so it can read its key; the proxy and rclone run as root.
# Use a real CA (see the step-ca profile) for anything beyond a demo.
#
#   certs/ca/        CA private keys, mounted nowhere
#   certs/edge/      what the proxy needs: client CA + its own server certificate
#   certs/clients/   device-1 (rw), reader (ro), stranger (no grant): signed by the edge CA
#   certs/clients/dnescape  a subject that needs RFC 2253 escaping; the proxy must refuse it (#83)
#   certs/rogue/     a device-1 certificate from a CA the proxy does not trust
#   certs/rclone/    the upstream's server certificate and the CA of the gateway's client cert
#   certs/gateway/   the gateway's client certificate and the CA of the upstream's server cert
set -euo pipefail

# As root the keys would belong to root and the gateway container would run as root.
if [[ "$(id -u)" == 0 && -z "${CERT_OWNER:-}" ]]; then
  echo "gen-certs.sh: do not run as root; run it as a normal user or set CERT_OWNER=uid:gid" >&2
  exit 1
fi

out="${1:-$(dirname "$0")/certs}"
rm -rf "$out"
mkdir -p "$out"/{ca,edge,clients,rogue,rclone,gateway}
days=30

newca() { # newca <name> <subject CN>
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -keyout "$out/ca/$1.key" -out "$out/ca/$1.pem" -days "$days" -subj "/CN=$2" \
    -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" 2>/dev/null
}

leaf() { # leaf <ca name> <dir> <file base> <subject CN> <SAN or -> <clientAuth|serverAuth>
  local ca="$1" dir="$2" base="$3" cn="$4" san="$5" eku="$6" subj
  subj="/CN=$cn"
  if [[ "$cn" == /* ]]; then subj="$cn"; fi # a full subject instead of a CN
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -keyout "$out/$dir/$base.key" -out "$out/$dir/$base.csr" -subj "$subj" 2>/dev/null
  {
    echo "basicConstraints=CA:FALSE"
    echo "keyUsage=digitalSignature"
    echo "extendedKeyUsage=$eku"
    if [[ "$san" != "-" ]]; then echo "subjectAltName=$san"; fi
  } > "$out/$dir/$base.ext"
  openssl x509 -req -in "$out/$dir/$base.csr" -CA "$out/ca/$ca.pem" -CAkey "$out/ca/$ca.key" \
    -CAcreateserial -out "$out/$dir/$base.crt" -days "$days" -extfile "$out/$dir/$base.ext" 2>/dev/null
  rm -f "$out/$dir/$base.csr" "$out/$dir/$base.ext"
}

newca edge "example edge CA"
newca upstream "example upstream CA"
newca rogue "rogue CA"

cp "$out/ca/edge.pem" "$out/edge/ca.pem"
leaf edge edge proxy localhost "DNS:localhost,IP:127.0.0.1" serverAuth
for who in device-1 reader stranger; do
  leaf edge clients "$who" "$who" - clientAuth
done
# Subject O=x\,CN=device-1, no CN of its own: its RFC 2253 form contains a backslash and a
# naive CN regex would read device-1 out of it. The proxy must refuse it (#83).
leaf edge clients dnescape '/O=x\,CN=device-1' - clientAuth
leaf rogue rogue device-1 device-1 - clientAuth

cp "$out/ca/upstream.pem" "$out/rclone/ca.pem"
cp "$out/ca/upstream.pem" "$out/gateway/ca.pem"
leaf upstream rclone tls rclone "DNS:rclone" serverAuth
leaf upstream gateway tls gateway - clientAuth

find "$out" -name '*.key' -exec chmod 0600 {} +
# Compose reads .env next to compose.yaml: the gateway container runs as the owner of its
# 0600 key (#87, I-7).
envfile="$(dirname "$0")/.env"
touch "$envfile"
{ grep -v '^CERT_OWNER=' "$envfile" || true; echo "CERT_OWNER=${CERT_OWNER:-$(id -u):$(id -g)}"; } > "$envfile.new"
mv "$envfile.new" "$envfile"
find "$out" -name '*.srl' -delete
echo "certificates written to $out"
