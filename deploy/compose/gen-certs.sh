#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Generates the throwaway certificates of the compose example into ./certs.
# EXAMPLE ONLY: keys are made world-readable so the containers' unprivileged
# users can read them, and every certificate lives 30 days. Use a real CA
# (see the step-ca profile) for anything beyond a demo.
#
#   certs/ca/        CA private keys, mounted nowhere
#   certs/edge/      what the proxy needs: client CA + its own server certificate
#   certs/clients/   device-1 (rw), reader (ro), stranger (no grant): signed by the edge CA
#   certs/rogue/     a device-1 certificate from a CA the proxy does not trust
#   certs/rclone/    the upstream's server certificate and the CA of the gateway's client cert
#   certs/gateway/   the gateway's client certificate and the CA of the upstream's server cert
set -euo pipefail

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
  local ca="$1" dir="$2" base="$3" cn="$4" san="$5" eku="$6"
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -keyout "$out/$dir/$base.key" -out "$out/$dir/$base.csr" -subj "/CN=$cn" 2>/dev/null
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
leaf rogue rogue device-1 device-1 - clientAuth

cp "$out/ca/upstream.pem" "$out/rclone/ca.pem"
cp "$out/ca/upstream.pem" "$out/gateway/ca.pem"
leaf upstream rclone tls rclone "DNS:rclone" serverAuth
leaf upstream gateway tls gateway - clientAuth

find "$out" -name '*.key' -not -path "$out/ca/*" -exec chmod 0644 {} +
find "$out" -name '*.srl' -delete
echo "certificates written to $out"
