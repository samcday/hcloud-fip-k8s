#!/usr/bin/env bash
set -euo pipefail

HETZNER_K3S_BIN="${HETZNER_K3S_BIN:-hetzner-k3s}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
E2E_WORK_DIR="${SCRIPT_DIR}/.e2e"
E2E_CONFIG="${E2E_WORK_DIR}/hetzner-k3s.yaml"
E2E_SELECTOR="${E2E_SELECTOR:-}"

if [[ ! -f "${E2E_CONFIG}" ]]; then
  echo "No config found at ${E2E_CONFIG}; nothing to delete." >&2
  exit 1
fi

cluster_name="$(grep -m 1 "^cluster_name:" "${E2E_CONFIG}" | awk '{print $2}')"

if [[ -z "${cluster_name}" ]]; then
  echo "cluster_name missing from ${E2E_CONFIG}." >&2
  exit 1
fi

if [[ -z "${E2E_SELECTOR}" ]]; then
  E2E_SELECTOR="e2e-run=${cluster_name}"
fi

# The hcloud CLI must talk to the project the cluster lives in, not to whatever context is active.
if [[ -z "${HCLOUD_TOKEN:-}" ]]; then
  HCLOUD_TOKEN="$(grep -m 1 "^hetzner_token:" "${E2E_CONFIG}" | awk '{print $2}')"
fi
export HCLOUD_TOKEN

rc=0
printf '%s\n' "${cluster_name}" | "${HETZNER_K3S_BIN}" delete --config "${E2E_CONFIG}" || rc=$?

# A floating IP can only be deleted once it is unassigned. The controller keeps it assigned while the cluster runs, so
# this has to happen after the servers are gone.
if ! command -v hcloud >/dev/null 2>&1; then
  echo "hcloud CLI not found; floating IPs labelled ${E2E_SELECTOR} were not deleted." >&2
  exit 1
fi
for id in $(hcloud floating-ip list -l "${E2E_SELECTOR}" -o noheader -o columns=id); do
  # The IP stays locked for a moment after the server it was assigned to is deleted.
  for _ in 1 2 3 4 5 6; do
    hcloud floating-ip delete "${id}" && break
    sleep 10
  done
done
left="$(hcloud floating-ip list -l "${E2E_SELECTOR}" -o noheader -o columns=id)"
if [[ -n "${left}" ]]; then
  echo "floating IPs left behind: ${left}" >&2
  exit 1
fi

# Earlier runs may have left floating IPs behind (failed cleanup, cancelled jobs). Remove the unassigned ones that are at
# least an hour old; a younger one may belong to a run that is still starting.
hcloud floating-ip list -l e2e-run -o noheader -o columns=id,server,age | while read -r id server age; do
  if [[ "${server}" == "-" && "${age}" =~ [hd]$ ]]; then
    hcloud floating-ip delete "${id}" || true
  fi
done
exit "${rc}"
