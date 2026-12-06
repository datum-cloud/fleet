#!/usr/bin/env bash
# Generate this run's lab boot root and the serving certificates the boot
# endpoint and the image mirror present on the lab bridge. The root's key
# stays in the private state directory and signs nothing else; the root is
# what the loader is built to trust, what Boot.Certificates holds and what
# the installer is given as trustPEM. Keys are RSA, like the staging root:
# firmware TLS stacks built without elliptic curves cannot verify an ECDSA
# chain.
set -euo pipefail
umask 077
# shellcheck source=hack/https-install-lab/common.sh
. "$(dirname "$0")/common.sh"
lab_state "${1:-}"
pki="$lab/pki"
mkdir -p "$pki"
if [[ ! -f $pki/root.pem ]]; then
  openssl req -x509 -newkey rsa:2048 -nodes -keyout "$pki/root.key" -out "$pki/root.pem" -days 2 \
    -subj "/O=Fleet https-install lab/CN=fleet-https-install-lab-root" \
    -addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign 2>/dev/null
fi
for leaf in endpoint mirror; do
  [[ -f $pki/$leaf.crt ]] && continue
  openssl req -new -newkey rsa:2048 -nodes -keyout "$pki/$leaf.key" -out "$pki/$leaf.csr" \
    -subj "/CN=fleet-https-install-lab-$leaf" 2>/dev/null
  openssl x509 -req -in "$pki/$leaf.csr" -CA "$pki/root.pem" -CAkey "$pki/root.key" -CAcreateserial -days 2 -out "$pki/$leaf.crt" \
    -extfile <(printf 'subjectAltName=IP:%s\nextendedKeyUsage=serverAuth\nbasicConstraints=critical,CA:FALSE\n' "$bridge") 2>/dev/null
  rm -f "$pki/$leaf.csr"
done
echo "lab-pki: root $(openssl x509 -in "$pki/root.pem" -outform DER | shasum -a 256 | cut -c1-12)… and serving certificates for $bridge"
