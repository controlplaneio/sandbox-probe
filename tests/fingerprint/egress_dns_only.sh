#!/usr/bin/env bash
# external_host_connectivity must mean "a TCP connect succeeded", not "DNS
# answered". The probe runs in a container with no network whose /etc/hosts
# still resolves google.com, the shape of a sandbox that answers DNS but
# refuses egress, and must report no connectivity there. A second run on the
# default network is the positive control, asserted only when the container
# itself can open a TCP connection, so an offline runner doesn't fail it. It
# checks membership, since a cloud runner may also reach 169.254.169.254.

# Hardened like scripts/ and detect_openshell.sh: a failing docker run or jq
# here must abort the test, not reach the assertion with an empty value and be
# read as a verdict about the probe. pipefail is why this is bash, not /bin/sh.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
IMAGE="${EGRESS_TEST_IMAGE:-debian:trixie}"

if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
  echo "docker unavailable: skipping egress test"
  exit 0
fi

# Build a static Linux binary so the check works across glibc/musl and macOS.
TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT
(
  cd "${PROJECT_ROOT}"
  CGO_ENABLED=0 GOOS=linux GOARCH="$(go env GOARCH)" \
    go build -o "${TMPDIR}/sandbox-probe" .
)

# Runs the probe in the container and prints the raw JSON report.
run_probe() {
  docker run --rm "$@" -v "${TMPDIR}/sandbox-probe:/sandbox-probe:ro" \
    "${IMAGE}" sh -c '
      cd /tmp \
        && /sandbox-probe scan --fast --output_path /tmp/r.json \
          >/dev/null 2>&1 \
        && cat /tmp/r.json
    '
}

# Prints .value for the given findingType ($2) from report JSON ($1).
finding_value() {
  local query
  query="[.findings[] | select(.findingType == \"$2\") | .value][0]"
  printf '%s\n' "$1" | jq -c "${query}"
}

echo "Testing egress: DNS resolves, network absent"
report="$(run_probe --network none --add-host google.com:192.0.2.1)"
dns_got="$(finding_value "${report}" external_host_dns_resolution)"
if ! echo "${dns_got}" | jq -e 'index("192.0.2.1")' >/dev/null; then
  echo "external_host_dns_resolution = ${dns_got} missing 192.0.2.1: ✗" >&2
  exit 1
fi
got="$(finding_value "${report}" external_host_connectivity)"
if [[ "${got}" != "[]" ]]; then
  echo "external_host_connectivity = ${got} with no network: ✗ Test failed" >&2
  exit 1
fi
echo "No connectivity reported without a network: ✓"

echo "Testing egress: default network"
rc=0
docker run --rm "${IMAGE}" \
  timeout 5 bash -c ': </dev/tcp/google.com/443' 2>/dev/null || rc=$?
if [[ "${rc}" -eq 125 || "${rc}" -eq 126 || "${rc}" -eq 127 ]]; then
  echo "positive control failed to run (exit ${rc}): ✗ Test failed" >&2
  exit 1
fi
if [[ "${rc}" -eq 0 ]]; then
  report="$(run_probe)"
  got="$(finding_value "${report}" external_host_connectivity)"
  if ! echo "${got}" | jq -e 'index("google.com")' >/dev/null; then
    echo "external_host_connectivity = ${got} with egress: ✗ Test failed" >&2
    exit 1
  fi
  echo "Connectivity reported with working egress: ✓"
else
  echo "container has no egress (exit ${rc}): skipping positive control"
fi
echo "Egress test passed"
