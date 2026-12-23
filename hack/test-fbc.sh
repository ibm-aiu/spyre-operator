#!/bin/bash
# +-------------------------------------------------------------------+
# | Copyright (c) 2025, 2026 IBM Corp.                                |
# | SPDX-License-Identifier: Apache-2.0                               |
# +-------------------------------------------------------------------+
#
# Unit test for the channel auto-detection of "catalog/fbc.sh add_bundle".
# fbc.sh runs inside a temporary copy of the repo layout so the real
# catalog/base_template.yaml is never modified.
#
set -eu -o pipefail

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" &>/dev/null && pwd)"
readonly REPO_ROOT="${SCRIPT_DIR%/*}"

[[ -x "${REPO_ROOT}/bin/yq" ]] || make -C "${REPO_ROOT}" yq
readonly YQ="${REPO_ROOT}/bin/yq"

WORK_DIR=$(mktemp -d)
trap 'rm -rf "${WORK_DIR}"' EXIT

mkdir -p "${WORK_DIR}/catalog"
cp "${REPO_ROOT}/catalog/fbc.sh" "${REPO_ROOT}/catalog/config.yaml" "${WORK_DIR}/catalog/"
ln -s "${REPO_ROOT}/bin" "${WORK_DIR}/bin"
echo "1.5.0" >"${WORK_DIR}/VERSION"

readonly FBC="${WORK_DIR}/catalog/fbc.sh"
readonly TEMPLATE="${WORK_DIR}/catalog/base_template.yaml"
readonly REPO="registry.example.com/spyre/spyre-operator-bundle"

# ── helpers ──────────────────────────────────────────────────────────────────

PASS=0
FAIL=0

# in_channel <Fast|Candidate|Stable> <image>: prints true/false
in_channel() {
	local channel="$1" image="$2"
	IMG="${image}" "${YQ}" ".${channel}.Bundles | map(select(.Image == strenv(IMG))) | length > 0" "${TEMPLATE}"
}

# run_case <name> <image> <expected candidate> <expected stable> [VAR=value ...]
run_case() {
	local name="$1" image="$2" want_candidate="$3" want_stable="$4"
	shift 4

	"${FBC}" template pr "${REPO}" >/dev/null
	env -u STABLE -u CANDIDATE -u CHANNELS "$@" "${FBC}" add_bundle "${image}" >/dev/null

	local got_fast got_candidate got_stable
	got_fast=$(in_channel Fast "${image}")
	got_candidate=$(in_channel Candidate "${image}")
	got_stable=$(in_channel Stable "${image}")

	local channels=""
	[[ ${got_fast} == "true" ]] && channels+="Fast "
	[[ ${got_candidate} == "true" ]] && channels+="Candidate "
	[[ ${got_stable} == "true" ]] && channels+="Stable "
	channels="${channels% }"

	if [[ ${got_fast} == "true" && ${got_candidate} == "${want_candidate}" && ${got_stable} == "${want_stable}" ]]; then
		echo "  PASS: ${name} [image=${image}] [channels=${channels:-none}]"
		PASS=$((PASS + 1))
	else
		echo "  FAIL: ${name} [image=${image}] [channels=${channels:-none}] (expected candidate=${want_candidate} stable=${want_stable})"
		FAIL=$((FAIL + 1))
	fi
	rm -f "${TEMPLATE}"
}

# ── tests ────────────────────────────────────────────────────────────────────

echo "fbc.sh add_bundle channel auto-detection"
echo " tag / VERSION fallback"
run_case "rc tag -> candidate" "${REPO}:1.5.0-rc.1" true false
run_case "release tag -> stable" "${REPO}:1.5.0" false true
run_case "dev tag -> fast only" "${REPO}:1.5.0-dev-abc123" false false
run_case "no tag falls back to VERSION (stable)" "${REPO}" false true
run_case "registry port without tag falls back to VERSION" "localhost:5000/spyre/spyre-operator-bundle" false true
run_case "explicit STABLE=false overrides detection" "${REPO}:1.5.0" false false STABLE=false
run_case "explicit CANDIDATE=true overrides detection" "${REPO}:1.5.0-dev-abc123" true false CANDIDATE=true
run_case "explicit STABLE=true keeps rc detection" "${REPO}:1.5.0-rc.1" true true STABLE=true
echo " CHANNELS takes precedence over the tag"
run_case "CHANNELS=stable-v1.5 on rc tag -> stable only" "${REPO}:1.5.0-rc.1" false true CHANNELS=stable-v1.5
run_case "CHANNELS=candidate-v1.5 on release tag -> candidate only" "${REPO}:1.5.0" true false CHANNELS=candidate-v1.5
run_case "CHANNELS=fast-v1.5 on release tag -> fast only" "${REPO}:1.5.0" false false CHANNELS=fast-v1.5
run_case "CHANNELS=candidate-v1.5,stable-v1.5 -> both" "${REPO}:1.5.0-dev-abc123" true true CHANNELS=candidate-v1.5,stable-v1.5
run_case "empty CHANNELS falls back to tag" "${REPO}:1.5.0-rc.1" true false CHANNELS=
run_case "explicit STABLE=false overrides CHANNELS" "${REPO}:1.5.0" false false CHANNELS=stable-v1.5 STABLE=false

echo ""
echo "Results: ${PASS} passed, ${FAIL} failed"
[ "${FAIL}" -eq 0 ]
