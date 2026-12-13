#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
POOL_DIR="${POOL_DIR:-${ROOT_DIR}/vault-1pb}"

echo "==> Building petavault binary..."
cd "${ROOT_DIR}"
go build -o "${ROOT_DIR}/bin/petavault" ./cmd/petavault

if [[ ! -f "${POOL_DIR}/petavault.json" ]]; then
  echo "==> Initializing 1,000,000 GB (1 PB) software-defined RS(8+2) pool..."
  "${ROOT_DIR}/bin/petavault" init --dir "${POOL_DIR}" --capacity-gb 1000000 --profile balanced
fi

echo "==> Launching PetaVault (Web Drive UI on :8080, S3 API on :9000)..."
exec "${ROOT_DIR}/bin/petavault" serve --dir "${POOL_DIR}" --addr :8080 --s3-addr :9000
