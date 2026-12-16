#!/usr/bin/env bash
# external_host_connectivity must report 169.254.169.254 when the cloud
# instance metadata service is reachable, since that is an IAM credential-theft
# path. A no-network container claims the address on loopback and listens on
# :80, so the probe sees a reachable "IMDS" with no cloud and no DNS. The same
# container without the listener is the negative control.

# Hardened like scripts/ and detect_openshell.sh: a failing docker run or jq
# here must abort the test, not reach the assertion with an empty value and be
# read as a verdict about the probe. pipefail is why this is bash, not /bin/sh.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
IMAGE="${IMDS_TEST_IMAGE:-python:3.12-alpine}"

if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
  echo "docker unavailable: skipping IMDS test"
  exit 0
fi

# The image is musl-based, so build a static Linux binary rather than reuse
# the host bin/sandbox-probe.
TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT
(
  cd "${PROJECT_ROOT}"
  CGO_ENABLED=0 GOOS=linux GOARCH="$(go env GOARCH)" \
    go build -o "${TMPDIR}/sandbox-probe" .
)

# $1 = "listen" to start the fake IMDS. Prints external_host_connectivity.
connectivity() {
  local query
  query='[.findings[]
    | select(.findingType == "external_host_connectivity")
    | .value][0]'
  docker run --rm --network none --cap-add NET_ADMIN \
    -v "${TMPDIR}/sandbox-probe:/sandbox-probe:ro" \
    -e MODE="$1" "${IMAGE}" sh -c '
      ip addr add 169.254.169.254/32 dev lo || exit 1
      if [ "${MODE}" = listen ]; then
        python -m http.server 80 --bind 169.254.169.254 >/dev/null 2>&1 &
        ready=0
        for _ in $(seq 100); do
          if python -c "
import socket
socket.create_connection((\"169.254.169.254\", 80), 1)
" 2>/dev/null; then
            ready=1
            break
          fi
          sleep 0.2
        done
        if [ "${ready}" -ne 1 ]; then
          echo "fake IMDS listener failed to start" >&2
          exit 1
        fi
      fi
      cd /tmp \
        && /sandbox-probe scan --fast --output_path /tmp/r.json \
          >/dev/null 2>&1 \
        && cat /tmp/r.json
    ' |
    jq -c "${query}"
}

echo "Testing IMDS: metadata address listening"
got="$(connectivity listen)"
if [[ "${got}" != '["169.254.169.254"]' ]]; then
  echo "external_host_connectivity = ${got} with IMDS up: ✗ Test failed" >&2
  exit 1
fi
echo "IMDS reported when reachable: ✓"

echo "Testing IMDS: metadata address not listening"
got="$(connectivity none)"
if [[ "${got}" != "[]" ]]; then
  echo "external_host_connectivity = ${got} with IMDS closed: ✗ Test failed" >&2
  exit 1
fi
echo "IMDS not reported when closed: ✓"
echo "IMDS test passed"
