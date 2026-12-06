#!/usr/bin/env bash
# Download the pinned OS image to DEST and fail unless it has DIGEST
# (sha256:<hex>). The mirror then serves these exact bytes.
set -euo pipefail
dest=${1:?usage: fetch-image.sh DEST URL DIGEST}
url=${2:?usage: fetch-image.sh DEST URL DIGEST}
digest=${3:?usage: fetch-image.sh DEST URL DIGEST}
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "DIGEST must be sha256:<hex>" >&2; exit 1; }
[[ $url == https://* ]] || { echo "URL must be https" >&2; exit 1; }
if [[ ! -f $dest ]]; then
  curl -fsSL --proto =https --max-time 3600 -o "$dest.part" "$url"
  mv "$dest.part" "$dest"
fi
got=sha256:$(shasum -a 256 "$dest" | cut -d' ' -f1)
[[ $got == "$digest" ]] || { echo "the image at $dest is $got, not $digest" >&2; exit 1; }
echo "fetch-image: $(basename "$dest") verified as $digest"
