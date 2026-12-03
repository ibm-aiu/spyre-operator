#!/bin/bash
# +-------------------------------------------------------------------+
# | Copyright (c) 2025, 2026 IBM Corp.                                |
# | SPDX-License-Identifier: Apache-2.0                               |
# +-------------------------------------------------------------------+
#
# Unit test for hack/propagate-version.bash
# Copies all files the script modifies into a temp directory and runs
# the script against them with a known version (7.7.7).
#
set -eu -o pipefail

readonly SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" &>/dev/null && pwd)"
readonly REPO_ROOT="${SCRIPT_DIR%/*}"
readonly YQ="${REPO_ROOT}/bin/yq"

# ── helpers ──────────────────────────────────────────────────────────────────

PASS=0
FAIL=0

pass() {
	echo "  PASS: $*"
	PASS=$((PASS + 1))
}
fail() {
	echo "  FAIL: $*"
	FAIL=$((FAIL + 1))
}

assert_eq() {
	local description="$1"
	local expected="$2"
	local actual="$3"
	if [ "${expected}" = "${actual}" ]; then
		pass "${description} = '${expected}'"
	else
		fail "${description} — expected '${expected}', got '${actual}'"
	fi
}

# ── setup ────────────────────────────────────────────────────────────────────

TMPDIR="$(mktemp -d)"
trap 'rm -rf "${TMPDIR}"' EXIT

echo "Test temp directory: ${TMPDIR}"

# Mirror the directory structure expected by propagate-version.bash
mkdir -p \
	"${TMPDIR}/hack" \
	"${TMPDIR}/bin" \
	"${TMPDIR}/config/manager" \
	"${TMPDIR}/config/olm" \
	"${TMPDIR}/config/samples" \
	"${TMPDIR}/bundle/metadata" \
	"${TMPDIR}/test"

# Symlink the script under hack/ so SCRIPT_DIR / REPO_ROOT resolve correctly
ln -s "${SCRIPT_DIR}/propagate-version.bash" "${TMPDIR}/hack/propagate-version.bash"

# Symlink tool binaries and config
ln -s "${REPO_ROOT}/bin/yq" "${TMPDIR}/bin/yq"
ln -s "${REPO_ROOT}/bin/yamlfmt" "${TMPDIR}/bin/yamlfmt"
ln -s "${REPO_ROOT}/.yamlfmt" "${TMPDIR}/.yamlfmt"

# Copy all files that the script modifies
cp "${REPO_ROOT}/config/manager/kustomization.yaml" "${TMPDIR}/config/manager/kustomization.yaml"
cp "${REPO_ROOT}/config/olm/catalog-source.yaml" "${TMPDIR}/config/olm/catalog-source.yaml"
cp "${REPO_ROOT}/config/olm/subscription.yaml" "${TMPDIR}/config/olm/subscription.yaml"
cp "${REPO_ROOT}/config/samples/spyre_v1alpha1_spyreclusterpolicy.yaml" "${TMPDIR}/config/samples/spyre_v1alpha1_spyreclusterpolicy.yaml"
cp "${REPO_ROOT}/config/samples/spyre_v1alpha1_spyreclusterpolicy_minimum.yaml" "${TMPDIR}/config/samples/spyre_v1alpha1_spyreclusterpolicy_minimum.yaml"
cp "${REPO_ROOT}/config/samples/spyre_v1alpha1_spyreclusterpolicy_skip_components.yaml" "${TMPDIR}/config/samples/spyre_v1alpha1_spyreclusterpolicy_skip_components.yaml"
cp "${REPO_ROOT}/bundle/metadata/annotations.yaml" "${TMPDIR}/bundle/metadata/annotations.yaml"
cp "${REPO_ROOT}/test/config.yaml" "${TMPDIR}/test/config.yaml"

# Copy Makefile so the script can install tools if needed
cp "${REPO_ROOT}/Makefile" "${TMPDIR}/Makefile"

# ── run the script ────────────────────────────────────────────────────────────

readonly TEST_VERSION="7.7.7"
readonly TEST_REGISTRY="test.registry.io/test-namespace"
readonly TEST_CHANNEL="stable-v7.7"

# When no BOM file is given, component versions default to the given version
readonly EXPORTER_VERSION="${TEST_VERSION}"
readonly DEVICE_PLUGIN_VERSION="${TEST_VERSION}"
readonly SCHEDULER_VERSION="${TEST_VERSION}"
readonly POD_VALIDATOR_VERSION="${TEST_VERSION}"
readonly HEALTH_CHECKER_VERSION="${TEST_VERSION}"

echo ""
echo "Running propagate-version.bash ${TEST_VERSION} ${TEST_REGISTRY} ${TEST_CHANNEL} (no BOM file) ..."
# The script uses relative paths (e.g. config/manager/kustomization.yaml) that resolve
# against the current working directory, so we must cd into TMPDIR first.
(cd "${TMPDIR}" && env -u SPYRE_OPERATOR_BOMFILE "${TMPDIR}/hack/propagate-version.bash" \
	"${TEST_VERSION}" \
	"${TEST_REGISTRY}" \
	"${TEST_CHANNEL}")

# ── assertions ────────────────────────────────────────────────────────────────

echo ""
echo "=== Asserting config/manager/kustomization.yaml ==="
assert_eq "images[0].newTag" \
	"${TEST_VERSION}" \
	"$("${YQ}" -r '.images[0].newTag' "${TMPDIR}/config/manager/kustomization.yaml")"
assert_eq "labels[0].pairs.operator-version" \
	"${TEST_VERSION}" \
	"$("${YQ}" -r '.labels[0].pairs.operator-version' "${TMPDIR}/config/manager/kustomization.yaml")"

echo ""
echo "=== Asserting config/olm/catalog-source.yaml ==="
assert_eq "spec.image" \
	"${TEST_REGISTRY}/spyre-operator-catalog:${TEST_VERSION}" \
	"$("${YQ}" -r '.spec.image' "${TMPDIR}/config/olm/catalog-source.yaml")"

echo ""
echo "=== Asserting config/olm/subscription.yaml ==="
assert_eq "spec.channel" \
	"${TEST_CHANNEL}" \
	"$("${YQ}" -r '.spec.channel' "${TMPDIR}/config/olm/subscription.yaml")"

echo ""
echo "=== Asserting config/samples/spyre_v1alpha1_spyreclusterpolicy.yaml ==="
assert_eq "spec.metricsExporter.version" \
	"${EXPORTER_VERSION}" \
	"$("${YQ}" -r '.spec.metricsExporter.version' "${TMPDIR}/config/samples/spyre_v1alpha1_spyreclusterpolicy.yaml")"
assert_eq "spec.devicePlugin.version" \
	"${DEVICE_PLUGIN_VERSION}" \
	"$("${YQ}" -r '.spec.devicePlugin.version' "${TMPDIR}/config/samples/spyre_v1alpha1_spyreclusterpolicy.yaml")"
assert_eq "spec.scheduler.version" \
	"${SCHEDULER_VERSION}" \
	"$("${YQ}" -r '.spec.scheduler.version' "${TMPDIR}/config/samples/spyre_v1alpha1_spyreclusterpolicy.yaml")"
assert_eq "spec.podValidator.version" \
	"${POD_VALIDATOR_VERSION}" \
	"$("${YQ}" -r '.spec.podValidator.version' "${TMPDIR}/config/samples/spyre_v1alpha1_spyreclusterpolicy.yaml")"
assert_eq "spec.healthChecker.version" \
	"${HEALTH_CHECKER_VERSION}" \
	"$("${YQ}" -r '.spec.healthChecker.version' "${TMPDIR}/config/samples/spyre_v1alpha1_spyreclusterpolicy.yaml")"

echo ""
echo "=== Asserting config/samples/spyre_v1alpha1_spyreclusterpolicy_minimum.yaml ==="
assert_eq "spec.devicePlugin.version" \
	"${DEVICE_PLUGIN_VERSION}" \
	"$("${YQ}" -r '.spec.devicePlugin.version' "${TMPDIR}/config/samples/spyre_v1alpha1_spyreclusterpolicy_minimum.yaml")"

echo ""
echo "=== Asserting config/samples/spyre_v1alpha1_spyreclusterpolicy_skip_components.yaml ==="
assert_eq "spec.devicePlugin.version" \
	"${DEVICE_PLUGIN_VERSION}" \
	"$("${YQ}" -r '.spec.devicePlugin.version' "${TMPDIR}/config/samples/spyre_v1alpha1_spyreclusterpolicy_skip_components.yaml")"

echo ""
echo "=== Asserting test/config.yaml ==="
assert_eq "operator.version" \
	"${TEST_VERSION}" \
	"$("${YQ}" -r '.operator.version' "${TMPDIR}/test/config.yaml")"
assert_eq "catalog.version" \
	"${TEST_VERSION}" \
	"$("${YQ}" -r '.catalog.version' "${TMPDIR}/test/config.yaml")"
assert_eq "bundle.version" \
	"${TEST_VERSION}" \
	"$("${YQ}" -r '.bundle.version' "${TMPDIR}/test/config.yaml")"
assert_eq "exporter.version" \
	"${EXPORTER_VERSION}" \
	"$("${YQ}" -r '.exporter.version' "${TMPDIR}/test/config.yaml")"
assert_eq "mockUser.version" \
	"${EXPORTER_VERSION}" \
	"$("${YQ}" -r '.mockUser.version' "${TMPDIR}/test/config.yaml")"
assert_eq "devicePlugin.version" \
	"${DEVICE_PLUGIN_VERSION}" \
	"$("${YQ}" -r '.devicePlugin.version' "${TMPDIR}/test/config.yaml")"
assert_eq "scheduler.version" \
	"${SCHEDULER_VERSION}" \
	"$("${YQ}" -r '.scheduler.version' "${TMPDIR}/test/config.yaml")"
assert_eq "podValidator.version" \
	"${POD_VALIDATOR_VERSION}" \
	"$("${YQ}" -r '.podValidator.version' "${TMPDIR}/test/config.yaml")"
assert_eq "healthChecker.version" \
	"${HEALTH_CHECKER_VERSION}" \
	"$("${YQ}" -r '.healthChecker.version' "${TMPDIR}/test/config.yaml")"
assert_eq "defaultChannel" \
	"${TEST_CHANNEL}" \
	"$("${YQ}" -r '.defaultChannel' "${TMPDIR}/test/config.yaml")"

echo ""
echo "=== Asserting bundle/metadata/annotations.yaml ==="
assert_eq "bundle.channels.v1" \
	"${TEST_CHANNEL}" \
	"$("${YQ}" -r '.annotations["operators.operatorframework.io.bundle.channels.v1"]' "${TMPDIR}/bundle/metadata/annotations.yaml")"
assert_eq "bundle.channel.default.v1" \
	"${TEST_CHANNEL}" \
	"$("${YQ}" -r '.annotations["operators.operatorframework.io.bundle.channel.default.v1"]' "${TMPDIR}/bundle/metadata/annotations.yaml")"

# ── run again with a BOM file given via SPYRE_OPERATOR_BOMFILE ────────────────
# Generate test-bom.yaml with a release-candidate version and a different version
# for each component, to verify the component versions are taken from the BOM.

readonly RC_VERSION="${TEST_VERSION}-rc.1"
readonly TEST_BOM="${TMPDIR}/test-bom.yaml"
readonly BOM_EXPORTER_VERSION="${RC_VERSION}"
readonly BOM_DEVICE_PLUGIN_VERSION="2.2.2"
readonly BOM_DEVICE_PLUGIN_INIT_VERSION="3.3.3"
readonly BOM_SCHEDULER_VERSION="4.4.4"
readonly BOM_POD_VALIDATOR_VERSION="5.5.5"
readonly BOM_HEALTH_CHECKER_VERSION="6.6.6"
readonly BOM_DRA_DRIVER_VERSION="8.8.8"

cat >"${TEST_BOM}" <<EOF
catalog:
  version: 0.0.1
bundle:
  version: 0.0.1
operator:
  version: 0.0.1
exporter:
  version: ${BOM_EXPORTER_VERSION}
devicePlugin:
  version: ${BOM_DEVICE_PLUGIN_VERSION}
devicePluginInit:
  version: ${BOM_DEVICE_PLUGIN_INIT_VERSION}
scheduler:
  version: ${BOM_SCHEDULER_VERSION}
podValidator:
  version: ${BOM_POD_VALIDATOR_VERSION}
healthChecker:
  version: ${BOM_HEALTH_CHECKER_VERSION}
draDriver:
  version: ${BOM_DRA_DRIVER_VERSION}
EOF

echo ""
echo "Running propagate-version.bash ${RC_VERSION} ${TEST_REGISTRY} ${TEST_CHANNEL} with BOM ${TEST_BOM} ..."
(cd "${TMPDIR}" && SPYRE_OPERATOR_BOMFILE="${TEST_BOM}" "${TMPDIR}/hack/propagate-version.bash" \
	"${RC_VERSION}" \
	"${TEST_REGISTRY}" \
	"${TEST_CHANNEL}")

echo ""
echo "=== Asserting test-bom.yaml is patched with ${RC_VERSION} ==="
assert_eq "catalog.version" \
	"${RC_VERSION}" \
	"$("${YQ}" -r '.catalog.version' "${TEST_BOM}")"
assert_eq "bundle.version" \
	"${RC_VERSION}" \
	"$("${YQ}" -r '.bundle.version' "${TEST_BOM}")"
assert_eq "operator.version" \
	"${RC_VERSION}" \
	"$("${YQ}" -r '.operator.version' "${TEST_BOM}")"

echo ""
echo "=== Asserting component versions from the BOM in config/samples ==="
readonly SAMPLE="${TMPDIR}/config/samples/spyre_v1alpha1_spyreclusterpolicy.yaml"
assert_eq "spec.metricsExporter.version" "${BOM_EXPORTER_VERSION}" "$("${YQ}" -r '.spec.metricsExporter.version' "${SAMPLE}")"
assert_eq "spec.devicePlugin.version" "${BOM_DEVICE_PLUGIN_VERSION}" "$("${YQ}" -r '.spec.devicePlugin.version' "${SAMPLE}")"
assert_eq "spec.scheduler.version" "${BOM_SCHEDULER_VERSION}" "$("${YQ}" -r '.spec.scheduler.version' "${SAMPLE}")"
assert_eq "spec.podValidator.version" "${BOM_POD_VALIDATOR_VERSION}" "$("${YQ}" -r '.spec.podValidator.version' "${SAMPLE}")"
assert_eq "spec.healthChecker.version" "${BOM_HEALTH_CHECKER_VERSION}" "$("${YQ}" -r '.spec.healthChecker.version' "${SAMPLE}")"

echo ""
echo "=== Asserting component versions from the BOM in test/config.yaml ==="
readonly TEST_CONFIG="${TMPDIR}/test/config.yaml"
assert_eq "operator.version" "${RC_VERSION}" "$("${YQ}" -r '.operator.version' "${TEST_CONFIG}")"
assert_eq "mockUser.version" "${RC_VERSION}" "$("${YQ}" -r '.mockUser.version' "${TEST_CONFIG}")"
assert_eq "exporter.version" "${BOM_EXPORTER_VERSION}" "$("${YQ}" -r '.exporter.version' "${TEST_CONFIG}")"
assert_eq "devicePlugin.version" "${BOM_DEVICE_PLUGIN_VERSION}" "$("${YQ}" -r '.devicePlugin.version' "${TEST_CONFIG}")"
assert_eq "devicePluginInit.version" "${BOM_DEVICE_PLUGIN_INIT_VERSION}" "$("${YQ}" -r '.devicePluginInit.version' "${TEST_CONFIG}")"
assert_eq "scheduler.version" "${BOM_SCHEDULER_VERSION}" "$("${YQ}" -r '.scheduler.version' "${TEST_CONFIG}")"
assert_eq "podValidator.version" "${BOM_POD_VALIDATOR_VERSION}" "$("${YQ}" -r '.podValidator.version' "${TEST_CONFIG}")"
assert_eq "healthChecker.version" "${BOM_HEALTH_CHECKER_VERSION}" "$("${YQ}" -r '.healthChecker.version' "${TEST_CONFIG}")"
assert_eq "draDriver.version" "${BOM_DRA_DRIVER_VERSION}" "$("${YQ}" -r '.draDriver.version' "${TEST_CONFIG}")"

# ── summary ───────────────────────────────────────────────────────────────────

echo ""
echo "────────────────────────────────────────────────────────────────────────"
echo "Results: ${PASS} passed, ${FAIL} failed"
echo "────────────────────────────────────────────────────────────────────────"

if [ "${FAIL}" -gt 0 ]; then
	exit 1
fi
