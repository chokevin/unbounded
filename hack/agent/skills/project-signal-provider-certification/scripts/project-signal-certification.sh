#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly script_dir
repo_root="$(cd "${script_dir}/../../../../.." && pwd)"
readonly repo_root
readonly argo_values="${repo_root}/deploy/signal/argo-values.yaml"
readonly argo_chart_version="2.0.12"
readonly namespace="project-signal"
readonly authority_namespace="project-signal-authority"
readonly baseline_test_name="project-signal-gpu-inventory-v1"
readonly baseline_profile_name="project-signal-gpu-baseline-8x-v1"

usage() {
  cat <<'EOF'
Usage:
  project-signal-certification.sh preflight CONFIG
  project-signal-certification.sh install CONFIG
  project-signal-certification.sh run-once CONFIG
  project-signal-certification.sh resume CONFIG
  project-signal-certification.sh start CONFIG
  project-signal-certification.sh status CONFIG
  project-signal-certification.sh watch CONFIG
  project-signal-certification.sh report CONFIG
  project-signal-certification.sh release CONFIG
  project-signal-certification.sh closeout CONFIG
  project-signal-certification.sh uninstall CONFIG

run-once persists its intent before requesting admission. Repeating run-once or
using resume continues that exact intent and never requests a second Run.
The closeout action requires RUN and EVIDENCE_DIR in the environment.
EOF
}

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

require_command() {
  command -v "$1" >/dev/null 2>&1 || fail "required command not found: $1"
}

require_commands() {
  local commands=(kubectl yq jq go make git python3)
  if [[ -n "${REMOTE_HOST:-}" ]]; then
    commands+=(ssh)
  else
    commands+=(helm curl)
  fi

  for command_name in "${commands[@]}"; do
    require_command "${command_name}"
  done

  if [[ -n "${REMOTE_HOST:-}" ]]; then
    # shellcheck disable=SC2016
    remote_exec_retry bash -c '
      for command_name in kubectl helm jq curl awk; do
        command -v "${command_name}" >/dev/null ||
          { echo "required jumpbox command not found: ${command_name}" >&2; exit 1; }
      done
    '
  fi
}

resolve_config_path() {
  local path="$1"

  if [[ -z "${path}" ]]; then
    printf '\n'
  elif [[ "${path}" == /* ]]; then
    printf '%s\n' "${path}"
  else
    printf '%s/%s\n' "$(cd "$(dirname "${CONFIG}")" && pwd)" "${path}"
  fi
}

remote_exec() {
  local remote_command

  printf -v remote_command '%q ' "$@"
  "${REMOTE_SSH[@]}" "${remote_command}"
}

remote_exec_retry() {
  local attempt status

  for attempt in 1 2 3; do
    if remote_exec "$@"; then
      return
    else
      status=$?
    fi

    if [[ "${status}" != "255" || "${attempt}" == "3" ]]; then
      return "${status}"
    fi

    sleep $((attempt * 5))
  done
}

kube() {
  if [[ -n "${REMOTE_HOST:-}" ]]; then
    remote_exec_retry kubectl --context "${CONTEXT}" "$@"
  else
    kubectl --context "${CONTEXT}" "$@"
  fi
}

kube_has_resource() {
  local resource="$1"
  local resources

  resources="$(kube api-resources --api-group=signal.unbounded-cloud.io -o name)" ||
    fail "could not discover registered Project Signal resources"
  grep -Fxq "${resource}.signal.unbounded-cloud.io" <<<"${resources}"
}

kube_delete_all_if_registered() {
  local resource="$1"
  local target_namespace="${2:-}"
  local -a namespace_args=()

  kube_has_resource "${resource}" || return 0
  if [[ -n "${target_namespace}" ]]; then
    namespace_args=(-n "${target_namespace}")
  fi

  kube "${namespace_args[@]}" delete "${resource}" --all --ignore-not-found
}

kube_apply_file() {
  local path="$1"
  local target_namespace="${2:-}"
  local -a namespace_args=()

  if [[ -n "${target_namespace}" ]]; then
    namespace_args=(-n "${target_namespace}")
  fi

  if [[ -n "${REMOTE_HOST:-}" ]]; then
    remote_exec kubectl --context "${CONTEXT}" "${namespace_args[@]}" apply -f - <"${path}"
  else
    kube "${namespace_args[@]}" apply -f "${path}"
  fi
}

kube_delete_file() {
  local path="$1"

  if [[ -n "${REMOTE_HOST:-}" ]]; then
    remote_exec kubectl --context "${CONTEXT}" delete -f - \
      --ignore-not-found <"${path}"
  else
    kube delete -f "${path}" --ignore-not-found
  fi
}

kube_apply_directory() {
  local directory="$1"
  local file

  for file in "${directory}"/*.yaml; do
    [[ -f "${file}" ]] || continue
    grep -q '[^[:space:]]' "${file}" || continue
    kube_apply_file "${file}"
  done
}

kube_delete_directory() {
  local directory="$1"
  local file

  for file in "${directory}"/*.yaml; do
    [[ -f "${file}" ]] || continue
    grep -q '[^[:space:]]' "${file}" || continue
    kube_delete_file "${file}" || true
  done
}

load_config() {
  local config_path="$1"

  [[ -f "${config_path}" ]] || fail "configuration file not found: ${config_path}"
  CONFIG="$(cd "$(dirname "${config_path}")" && pwd)/$(basename "${config_path}")"

  local config_name
  config_name="$(yq -r '.metadata.name // ""' "${CONFIG}")"
  [[ "${config_name}" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]] ||
    fail "metadata.name must be a DNS label"

  WORK_DIR="${repo_root}/tmp/project-signal-certification/${config_name}"
  mkdir -p "${WORK_DIR}"
  CONFIG_JSON="${WORK_DIR}/config.json"
  yq -o=json "${CONFIG}" >"${CONFIG_JSON}"

  CONTEXT="$(jq -r '.spec.context // ""' "${CONFIG_JSON}")"
  CLUSTER="$(jq -r '.spec.cluster // ""' "${CONFIG_JSON}")"
  ENVIRONMENT="$(jq -r '.spec.environment // ""' "${CONFIG_JSON}")"
  SOURCE_COMMIT="$(jq -r '.spec.sourceCommit // ""' "${CONFIG_JSON}")"
  EXPECTED_NODES=0
  EXPECTED_NODE_COUNT="$(jq -r '.spec.expectedNodeCount // 0' "${CONFIG_JSON}")"
  EXPECTED_GPUS="$(jq -r '.spec.expectedGPUCount // 0' "${CONFIG_JSON}")"
  PROVIDER_LABEL="$(jq -r '.spec.providerLabel // ""' "${CONFIG_JSON}")"
  PLAN="$(jq -r '.spec.certification.plan // ""' "${CONFIG_JSON}")"
  SMOKE_INPUTS="$(jq -r '.spec.certification.smokeInputs // ""' "${CONFIG_JSON}")"
  RUN_INPUTS="$(jq -r '.spec.certification.runInputs // ""' "${CONFIG_JSON}")"
  PROFILE_NAME="$(jq -r '.spec.certification.profileName // ""' "${CONFIG_JSON}")"
  INTENT_FILE="$(jq -r '.spec.certification.intentFile // ""' "${CONFIG_JSON}")"
  GRAFANA_DOMAIN="$(jq -r '.spec.observability.grafanaDomain // ""' "${CONFIG_JSON}")"
  GRAFANA_DATASOURCE_UID="$(
    jq -r '.spec.observability.grafanaDatasourceUID // ""' "${CONFIG_JSON}"
  )"
  GRAFANA_DASHBOARD_UID="$(
    jq -r '.spec.observability.grafanaDashboardUID // ""' "${CONFIG_JSON}"
  )"
  GRAFANA_DASHBOARD_FILE="$(
    jq -r '.spec.observability.grafanaDashboardFile // ""' "${CONFIG_JSON}"
  )"
  GRAFANA_DASHBOARD_REVISION="$(
    jq -r '.spec.observability.grafanaDashboardRevision // ""' "${CONFIG_JSON}"
  )"
  GRAFANA_ROLLBACK_REVISION="$(
    jq -r '.spec.observability.grafanaRollbackRevision // ""' "${CONFIG_JSON}"
  )"
  METRICS_OVERLAY="$(jq -r '.spec.observability.metricsOverlay // ""' "${CONFIG_JSON}")"
  REMOTE_HOST="$(jq -r '.spec.execution.ssh.host // ""' "${CONFIG_JSON}")"
  INSTALLATION="${config_name}"
  SELECTOR="$(
    jq -r '.spec.nodeSelector | to_entries |
      map("\(.key)=\(.value|tostring)") | join(",")' "${CONFIG_JSON}"
  )"

  PLAN="$(resolve_config_path "${PLAN}")"
  SMOKE_INPUTS="$(resolve_config_path "${SMOKE_INPUTS}")"
  RUN_INPUTS="$(resolve_config_path "${RUN_INPUTS}")"
  INTENT_FILE="$(resolve_config_path "${INTENT_FILE}")"
  GRAFANA_DASHBOARD_FILE="$(resolve_config_path "${GRAFANA_DASHBOARD_FILE}")"
  METRICS_OVERLAY="$(resolve_config_path "${METRICS_OVERLAY}")"
  PLAN_NAME="$(yq -r '.metadata.name // ""' "${PLAN}" 2>/dev/null || true)"
  SUITE_NAME="$(yq -r '.spec.suite.name // ""' "${PLAN}" 2>/dev/null || true)"
  mapfile -t TEST_NAMES < <(yq -r '.spec.tests[] | .name' "${PLAN}" 2>/dev/null || true)

  if [[ -n "${REMOTE_HOST}" ]]; then
    local remote_port identity_file control_path
    remote_port="$(jq -r '.spec.execution.ssh.port // 22' "${CONFIG_JSON}")"
    identity_file="$(jq -r '.spec.execution.ssh.identityFile // ""' "${CONFIG_JSON}")"
    control_path="$(jq -r '.spec.execution.ssh.controlPath // ""' "${CONFIG_JSON}")"
    REMOTE_SSH=(
      ssh
      -p "${remote_port}"
      -o BatchMode=yes
      -o ConnectTimeout=20
      -o IdentitiesOnly=yes
    )
    if [[ -n "${identity_file}" ]]; then
      REMOTE_SSH+=(-i "$(resolve_config_path "${identity_file}")")
    fi
    if [[ -n "${control_path}" ]]; then
      REMOTE_SSH+=(-S "$(resolve_config_path "${control_path}")")
    fi
    REMOTE_SSH+=("${REMOTE_HOST}")
  else
    REMOTE_SSH=()
  fi
}

config_value() {
  jq -r "$1 // empty" "${CONFIG_JSON}"
}

reject_placeholder() {
  local name="$1"
  local value="$2"

  [[ -n "${value}" ]] || fail "${name} is required"
  [[ "${value}" != *replace-with* ]] || fail "${name} still contains a placeholder"
}

compute_file_digest() {
  python3 - "$1" <<'PY'
import hashlib
import pathlib
import sys

path = pathlib.Path(sys.argv[1])
print("sha256:" + hashlib.sha256(path.read_bytes()).hexdigest())
PY
}

validate_grafana_dashboard() {
  local actual_revision artifact_uid dashboard_json

  [[ -f "${GRAFANA_DASHBOARD_FILE}" ]] ||
    fail "spec.observability.grafanaDashboardFile must name a dashboard JSON file"
  jq -e 'type == "object"' "${GRAFANA_DASHBOARD_FILE}" >/dev/null ||
    fail "spec.observability.grafanaDashboardFile must contain a JSON object"

  actual_revision="$(compute_file_digest "${GRAFANA_DASHBOARD_FILE}")"
  [[ "${actual_revision}" == "${GRAFANA_DASHBOARD_REVISION}" ]] ||
    fail "Grafana dashboard revision ${actual_revision} does not match ${GRAFANA_DASHBOARD_REVISION}"

  artifact_uid="$(jq -r '.uid // ""' "${GRAFANA_DASHBOARD_FILE}")"
  [[ "${artifact_uid}" == "${GRAFANA_DASHBOARD_UID}" ]] ||
    fail "Grafana dashboard UID ${artifact_uid} does not match ${GRAFANA_DASHBOARD_UID}"
  jq -e '
    any(."__inputs"[]?;
      .name == "DS_PROMETHEUS" and
      .type == "datasource" and
      .pluginId == "prometheus"
    )
  ' "${GRAFANA_DASHBOARD_FILE}" >/dev/null ||
    fail "Grafana dashboard must declare the portable DS_PROMETHEUS input"

  dashboard_json="$(jq -c . "${GRAFANA_DASHBOARD_FILE}")"
  local required_query
  for required_query in \
    project_signal_certification_campaign_runs \
    project_signal_fleet_node_certification_status \
    project_signal_fleet_certification_run_participant_info \
    project_signal_fleet_certification_run_finished_timestamp_seconds \
    project_signal_fleet_certification_measurement \
    DCGM_FI_DEV_GPU_UTIL \
    DCGM_FI_DEV_GPU_TEMP \
    DCGM_FI_DEV_MEMORY_TEMP \
    DCGM_FI_DEV_POWER_USAGE \
    DCGM_FI_DEV_FB_USED \
    DCGM_FI_DEV_ROW_REMAP_FAILURE \
    DCGM_FI_DEV_PCIE_REPLAY_COUNTER \
    prometheus_remote_storage_samples_total \
    prometheus_remote_storage_samples_failed_total \
    prometheus_remote_storage_samples_pending; do
    [[ "${dashboard_json}" == *"${required_query}"* ]] ||
      fail "Grafana dashboard is missing required query ${required_query}"
  done
}

preflight_config() {
  reject_placeholder "spec.context" "${CONTEXT}"
  reject_placeholder "spec.cluster" "${CLUSTER}"
  reject_placeholder "spec.environment" "${ENVIRONMENT}"
  reject_placeholder "spec.sourceCommit" "${SOURCE_COMMIT}"
  reject_placeholder "spec.certification.plan" "${PLAN}"
  reject_placeholder "spec.certification.runInputs" "${RUN_INPUTS}"
  reject_placeholder "spec.certification.profileName" "${PROFILE_NAME}"
  reject_placeholder "spec.certification.intentFile" "${INTENT_FILE}"
  reject_placeholder "spec.observability.grafanaDomain" "${GRAFANA_DOMAIN}"
  reject_placeholder \
    "spec.observability.grafanaDatasourceUID" \
    "${GRAFANA_DATASOURCE_UID}"
  reject_placeholder \
    "spec.observability.grafanaDashboardUID" \
    "${GRAFANA_DASHBOARD_UID}"
  reject_placeholder \
    "spec.observability.grafanaDashboardFile" \
    "${GRAFANA_DASHBOARD_FILE}"
  reject_placeholder \
    "spec.observability.grafanaDashboardRevision" \
    "${GRAFANA_DASHBOARD_REVISION}"
  reject_placeholder \
    "spec.observability.grafanaRollbackRevision" \
    "${GRAFANA_ROLLBACK_REVISION}"
  reject_placeholder "spec.observability.metricsOverlay" "${METRICS_OVERLAY}"
  [[ "${CLUSTER}" != "cluster" && "${CLUSTER}" != "default" ]] ||
    fail "spec.cluster must be the actual cluster identifier"
  [[ "${EXPECTED_GPUS}" == "8" ]] ||
    fail "spec.expectedGPUCount must be exactly 8"
  [[ "${EXPECTED_NODE_COUNT}" == "1" ]] ||
    fail "spec.expectedNodeCount must be exactly 1"
  [[ "${SOURCE_COMMIT}" =~ ^[0-9a-f]{40}$ ]] ||
    fail "spec.sourceCommit must be the exact 40-character controller image commit"
  [[ "${PROVIDER_LABEL}" == "unbounded-cloud.io/site" ]] ||
    fail "spec.providerLabel must be unbounded-cloud.io/site"
  [[ -n "${SELECTOR}" ]] || fail "spec.nodeSelector must not be empty"
  [[ -f "${PLAN}" ]] || fail "spec.certification.plan must name a CertificationPlan file"
  [[ -f "${RUN_INPUTS}" ]] ||
    fail "spec.certification.runInputs must name a CertificationPlanInputs file"
  [[ "$(yq -r '.kind // ""' "${PLAN}")" == "CertificationPlan" ]] ||
    fail "spec.certification.plan must contain kind CertificationPlan"
  [[ "$(yq -r '.kind // ""' "${RUN_INPUTS}")" == "CertificationPlanInputs" ]] ||
    fail "spec.certification.runInputs must contain kind CertificationPlanInputs"
  [[ "$(yq -r '.metadata.name // ""' "${RUN_INPUTS}")" == "${PLAN_NAME}" ]] ||
    fail "run inputs metadata.name must match CertificationPlan metadata.name"
  [[ "${INTENT_FILE}" != "${CONFIG}" ]] ||
    fail "spec.certification.intentFile must not overwrite the deployment config"
  [[ "${PROFILE_NAME}" =~ ^[a-z]([-a-z0-9]*[a-z0-9])?$ ]] ||
    fail "spec.certification.profileName must be a DNS label"
  [[ "${PLAN_NAME}" =~ ^[a-z]([-a-z0-9]*[a-z0-9])?$ ]] ||
    fail "spec.certification.plan metadata.name must be a DNS label"
  [[ "${SUITE_NAME}" =~ ^[a-z]([-a-z0-9]*[a-z0-9])?$ ]] ||
    fail "spec.certification.plan must define spec.suite.name"
  [[ "${#TEST_NAMES[@]}" -gt 0 ]] ||
    fail "spec.certification.plan must define at least one Test"
  local test_name
  for test_name in "${TEST_NAMES[@]}"; do
    [[ "${test_name}" =~ ^[a-z]([-a-z0-9]*[a-z0-9])?$ ]] ||
      fail "CertificationPlan Test name ${test_name} must be a DNS label"
  done
  [[ "${GRAFANA_DOMAIN}" =~ ^https://[^/]+/?$ ]] ||
    fail "spec.observability.grafanaDomain must be an HTTPS origin without a path"
  [[ "${GRAFANA_DATASOURCE_UID}" =~ ^[A-Za-z0-9_-]{1,40}$ ]] ||
    fail "spec.observability.grafanaDatasourceUID must be a Grafana UID"
  [[ "${GRAFANA_DASHBOARD_UID}" =~ ^[A-Za-z0-9_-]{1,40}$ ]] ||
    fail "spec.observability.grafanaDashboardUID must be a Grafana UID"
  [[ "${GRAFANA_DASHBOARD_REVISION}" =~ ^sha256:[0-9a-f]{64}$ ]] ||
    fail "spec.observability.grafanaDashboardRevision must be an immutable SHA-256 revision"
  [[ "${GRAFANA_ROLLBACK_REVISION}" =~ ^sha256:[0-9a-f]{64}$ ]] ||
    fail "spec.observability.grafanaRollbackRevision must be an immutable SHA-256 revision"
  validate_grafana_dashboard
  [[ -d "${METRICS_OVERLAY}" && -f "${METRICS_OVERLAY}/kustomization.yaml" ]] ||
    fail "spec.observability.metricsOverlay must name a Kustomize directory"

  local image
  for image_path in '.spec.images.controller' '.spec.images.adapter'; do
    image="$(config_value "${image_path}")"
    [[ "${image}" =~ @sha256:[0-9a-f]{64}$ ]] ||
      fail "${image_path} must be an immutable SHA-256 image reference"
  done
}

verify_certification_source() {
  local tracked_path
  for tracked_path in \
    deploy/signal/observability/base/kustomization.yaml \
    hack/agent/skills/project-signal-provider-certification/SKILL.md; do
    git -C "${repo_root}" ls-files --error-unmatch "${tracked_path}" >/dev/null ||
      fail "required certification source is not committed: ${tracked_path}"
  done
  git -C "${repo_root}" diff --quiet HEAD -- \
    deploy/signal/certification \
    deploy/signal/observability \
    deploy/signal/argo-values.yaml \
    hack/agent/skills/project-signal-provider-certification ||
    fail "certification source has uncommitted changes"
}

preflight_certification_definition() {
  (
    cd "${repo_root}"
    go run ./cmd/kubectl-unbounded signal render \
      --filename "${PLAN}" \
      --tests-only >"${WORK_DIR}/preflight-tests.yaml"
  )
}

preflight_unbounded() {
  local resources

  resources="$(kube api-resources --api-group=unbounded-cloud.io -o name)" ||
    fail "could not discover the active Unbounded installation"
  grep -Fxq "machines.unbounded-cloud.io" <<<"${resources}" ||
    fail "Unbounded must already be active: machines.unbounded-cloud.io is not registered"
}

preflight_context() {
  kube version --request-timeout=15s >/dev/null
}

preflight_nodes() {
  local nodes_json="${WORK_DIR}/nodes.json"
  local machines_json="${WORK_DIR}/machines.json"
  local pods_json="${WORK_DIR}/pods.json"
  kube get nodes -l "${SELECTOR}" -o json >"${nodes_json}"

  local count
  count="$(jq '.items | length' "${nodes_json}")"
  [[ "${count}" == "${EXPECTED_NODE_COUNT}" ]] ||
    fail "selector ${SELECTOR} matched ${count} provider Nodes; expected exactly ${EXPECTED_NODE_COUNT}"
  EXPECTED_NODES="${count}"

  kube get machines -o json >"${machines_json}"
  local isolation_violations
  isolation_violations="$(
    jq -r --slurpfile nodes "${nodes_json}" '
      .items as $machines |
      $nodes[0].items[].metadata.name as $node |
      [
        $machines[] |
        select((.spec.kubernetes.nodeRef.name // .metadata.name) == $node)
      ] as $matches |
      select(
        ($matches | length) != 1 or
        ($matches[0].status.isolation // "") != "none"
      ) |
      if ($matches | length) == 0 then
        "\($node): Machine not found"
      elif ($matches | length) > 1 then
        "\($node): multiple Machines found"
      else
        "\($node): Machine \($matches[0].metadata.name) reports isolation=\($matches[0].status.isolation // "unset")"
      end
    ' "${machines_json}"
  )"
  if [[ -n "${isolation_violations}" ]]; then
    printf 'error: certification requires every selected Machine to report status.isolation=none\n' >&2
    printf '%s\n' "${isolation_violations}" >&2
    exit 1
  fi

  local violations
  violations="$(
    jq -r \
      --arg providerLabel "${PROVIDER_LABEL}" \
      --arg expectedGPU "${EXPECTED_GPUS}" '
      .items[] |
      . as $node |
      ([.status.conditions[]? | select(.type == "Ready")][0].status // "Unknown") as $ready |
      (.metadata.labels[$providerLabel] // "") as $provider |
      (.status.capacity["nvidia.com/gpu"] // "0") as $capacity |
      (.status.allocatable["nvidia.com/gpu"] // "0") as $allocatable |
      select(
        $ready != "True" or
        (.spec.unschedulable // false) or
        $provider == "" or
        $capacity != $expectedGPU or
        $allocatable != $expectedGPU
      ) |
      "\(.metadata.name): ready=\($ready) unschedulable=\(.spec.unschedulable // false) provider=\($provider) capacity=\($capacity) allocatable=\($allocatable)"
      ' "${nodes_json}"
  )"
  if [[ -n "${violations}" ]]; then
    printf 'error: node preflight failed\n' >&2
    printf '%s\n' "${violations}" >&2
    exit 1
  fi

  kube get pods -A -o json >"${pods_json}"
  local gpu_consumers
  gpu_consumers="$(
    jq -r --slurpfile nodes "${nodes_json}" '
      [$nodes[0].items[].metadata.name] as $selected |
      .items[] |
      select(
        (.spec.nodeName // "") as $node |
        ($selected | index($node)) != null
      ) |
      select(.status.phase != "Succeeded" and .status.phase != "Failed") |
      ([
        .spec.containers[]?.resources.requests["nvidia.com/gpu"] // 0,
        .spec.initContainers[]?.resources.requests["nvidia.com/gpu"] // 0
      ] | map(tonumber) | add // 0) as $requested |
      select($requested > 0) |
      "\(.metadata.namespace)/\(.metadata.name): node=\(.spec.nodeName) requestedGPUs=\($requested)"
    ' "${pods_json}"
  )"
  if [[ -n "${gpu_consumers}" ]]; then
    printf 'error: provider Nodes have active GPU workloads\n' >&2
    printf '%s\n' "${gpu_consumers}" >&2
    exit 1
  fi
}

render_metrics_overlay() {
  local rendered="${WORK_DIR}/metrics-overlay.yaml"
  kubectl kustomize "${METRICS_OVERLAY}" >"${rendered}"

  local prometheus_config
  prometheus_config="$(
    yq eval-all '
      select(
        .kind == "ConfigMap" and
        .metadata.name == "project-signal-central-prometheus"
      ).data."prometheus.yml"
    ' "${rendered}"
  )"
  [[ -n "${prometheus_config}" ]] ||
    fail "metrics overlay does not define project-signal-central-prometheus"
  [[ "${prometheus_config}" == *"remote_write:"* ]] ||
    fail "metrics overlay does not configure remote_write"
  [[ "${prometheus_config}" != *"replace-with"* ]] ||
    fail "metrics overlay still contains placeholders"

  local rendered_cluster
  rendered_cluster="$(
    printf '%s\n' "${prometheus_config}" |
      yq -r '.global.external_labels.cluster // ""'
  )"
  [[ "${rendered_cluster}" == "${CLUSTER}" ]] ||
    fail "metrics cluster label ${rendered_cluster} does not match ${CLUSTER}"
  [[ "${prometheus_config}" == *"unbounded_cloud_io_site"* ]] ||
    fail "metrics overlay does not derive provider from unbounded-cloud.io/site"
}

preflight() {
  require_commands
  preflight_config
  verify_certification_source
  preflight_certification_definition
  preflight_context
  preflight_unbounded
  preflight_nodes
  render_metrics_overlay
  printf 'preflight passed: context=%s cluster=%s nodes=%s selector=%s\n' \
    "${CONTEXT}" "${CLUSTER}" "${EXPECTED_NODES}" "${SELECTOR}"
}

render_signal_phase() {
  local phase="$1"
  local output_dir="${WORK_DIR}/rendered-${phase}"
  local controller_image adapter_image
  local acceptance_enabled=false
  local authority_enabled=false
  local hard_abort=true
  local source_commit=
  local static_package_digest=
  local authority_name=project-signal-execution-authority
  local baseline_test_uid=
  local baseline_test_generation=
  local baseline_test_digest=
  local baseline_profile_uid=

  controller_image="$(config_value '.spec.images.controller')"
  adapter_image="$(config_value '.spec.images.adapter')"
  mkdir -p "${output_dir}"

  if [[ "${phase}" != "base" ]]; then
    acceptance_enabled=true
    baseline_test_uid="$(jq -r '.uid' "${WORK_DIR}/baseline-test.json")"
    baseline_test_generation="$(jq -r '.generation' "${WORK_DIR}/baseline-test.json")"
    baseline_test_digest="$(jq -r '.contentDigest' "${WORK_DIR}/baseline-test.json")"
  fi

  if [[ "${phase}" == "authority" ]]; then
    authority_enabled=true
    hard_abort=false
    source_commit="${SOURCE_COMMIT}"
    static_package_digest="$(cat "${WORK_DIR}/static-package-digest")"
    baseline_profile_uid="$(jq -r '.uid' "${WORK_DIR}/baseline-profile.json")"
    authority_name="project-signal-execution-authority-${source_commit:0:12}-${static_package_digest#sha256:}"
    authority_name="${authority_name:0:60}"
  elif [[ "${phase}" != "base" && "${phase}" != "acceptance" ]]; then
    fail "unknown Signal render phase: ${phase}"
  fi

  (
    cd "${repo_root}"
    make signal-manifests \
      SIGNAL_MANIFEST_RENDERED_DIR="${output_dir}" \
      SIGNAL_CONTROLLER_IMAGE="${controller_image}" \
      SIGNAL_ADAPTER_IMAGE="${adapter_image}" \
      SIGNAL_CERTIFICATION_RUNNER_IMAGE="projectsignalpublic.azurecr.io/premerge/project-signal-certification-runner@sha256:73f80b8659abdabc656a2534f74b03dbf3e62b28e13b13072a43182c74266c14" \
      SIGNAL_ACCEPTANCE_SUITES_ENABLED="${acceptance_enabled}" \
      SIGNAL_EXECUTION_AUTHORITY_ENABLED="${authority_enabled}" \
      SIGNAL_CUTOVER_APPROVED="${authority_enabled}" \
      SIGNAL_HARD_ABORT="${hard_abort}" \
      SIGNAL_SOURCE_COMMIT="${source_commit}" \
      SIGNAL_STATIC_PACKAGE_DIGEST="${static_package_digest}" \
      SIGNAL_AUTHORITY_NAME="${authority_name}" \
      SIGNAL_BASELINE_PROFILE_UID="${baseline_profile_uid}" \
      SIGNAL_GPU_INVENTORY_TEST_UID="${baseline_test_uid}" \
      SIGNAL_GPU_INVENTORY_TEST_GENERATION="${baseline_test_generation}" \
      SIGNAL_GPU_INVENTORY_TEST_CONTENT_DIGEST="${baseline_test_digest}" \
      SIGNAL_VLLM_CANARY_ENABLED=false \
      SIGNAL_QUALIFICATION_GATE_PROTECTED=false
  )
  RENDERED_DIR="${output_dir}"
}

install_argo() {
  if [[ -n "${REMOTE_HOST:-}" ]]; then
    remote_exec_retry helm repo add argo https://argoproj.github.io/argo-helm \
      --force-update >/dev/null
    remote_exec_retry helm repo update argo >/dev/null
    remote_exec helm upgrade --install project-signal-argo argo/argo-workflows \
      --kube-context "${CONTEXT}" \
      --namespace "${namespace}" \
      --create-namespace \
      --version "${argo_chart_version}" \
      --values - \
      --hide-notes \
      --wait \
      --timeout 10m <"${argo_values}"
  else
    helm repo add argo https://argoproj.github.io/argo-helm --force-update >/dev/null
    helm repo update argo >/dev/null
    helm upgrade --install project-signal-argo argo/argo-workflows \
      --kube-context "${CONTEXT}" \
      --namespace "${namespace}" \
      --create-namespace \
      --version "${argo_chart_version}" \
      --values "${argo_values}" \
      --hide-notes \
      --wait \
      --timeout 10m
  fi
}

install_signal_runtime() {
  render_signal_phase base
  kube_apply_directory "${RENDERED_DIR}/crd"
  kube_apply_directory "${RENDERED_DIR}"
  kube -n "${namespace}" rollout status \
    deployment/project-signal-controller --timeout=10m
}

verify_controller_source_commit_value() {
  local expected="$1"
  local version="$2"
  local actual

  actual="$(
    printf '%s\n' "${version}" |
      grep -oE '[0-9a-f]{40}' |
      tail -1 || true
  )"
  [[ -n "${actual}" ]] ||
    fail "controller image did not report an exact source commit"
  [[ "${actual}" == "${expected}" ]] ||
    fail "controller image source commit ${actual} does not match spec.sourceCommit ${expected}"
}

verify_controller_source_commit() {
  local version

  version="$(
    kube -n "${namespace}" logs deployment/project-signal-controller \
      --since=10m --tail=200 |
      jq -r \
        'select(.msg == "starting Project Signal controller") | .version // empty' |
      tail -1
  )"
  verify_controller_source_commit_value "${SOURCE_COMMIT}" "${version}"
}

approve_test_manifest() {
  local manifest="$1"
  local name="$2"
  local output="$3"
  local digest generation uid source_commit

  generation="$(kube get certificationtest "${name}" -o jsonpath='{.metadata.generation}')"
  uid="$(kube get certificationtest "${name}" -o jsonpath='{.metadata.uid}')"
  digest="$(
    cd "${repo_root}"
    go run ./hack/cmd/manifest-digest \
      --file "${manifest}" \
      --kind CertificationTest \
      --name "${name}" \
      --field spec
  )"
  source_commit="${SOURCE_COMMIT}"
  kube patch certificationtest "${name}" \
    --subresource=status \
    --type=merge \
    -p "$(
      jq -cn \
        --argjson generation "${generation}" \
        --arg digest "${digest}" \
        --arg reason "repository plan approved at ${source_commit}" \
        '{status:{observedGeneration:$generation,trust:{state:"Approved",contentDigest:$digest,reason:$reason}}}'
    )"
  jq -n \
    --arg name "${name}" \
    --arg uid "${uid}" \
    --argjson generation "${generation}" \
    --arg contentDigest "${digest}" \
    '{name:$name,uid:$uid,generation:$generation,contentDigest:$contentDigest}' >"${output}"
}

compute_static_package_digest() {
  local rendered_dir="$1"

  python3 - "${rendered_dir}" <<'PY'
import hashlib
import pathlib
import sys

root = pathlib.Path(sys.argv[1])
files = sorted(
    path
    for path in root.rglob("*.yaml")
    if path.name not in {
        "11-execution-authority.yaml",
        "12-execution-authority-transition.yaml",
    }
)
digest = hashlib.sha256()
for path in files:
    digest.update(str(path.relative_to(root)).encode())
    digest.update(b"\0")
    digest.update(path.read_bytes())
print("sha256:" + digest.hexdigest())
PY
}

install_execution_authority() {
  local baseline_test_manifest="${WORK_DIR}/rendered-base/05-gpu-inventory-tests.yaml"
  local transition
  local file

  approve_test_manifest \
    "${baseline_test_manifest}" \
    "${baseline_test_name}" \
    "${WORK_DIR}/baseline-test.json"

  render_signal_phase acceptance
  kube_apply_directory "${RENDERED_DIR}/crd"
  kube_apply_directory "${RENDERED_DIR}"
  kube get certificationprofile "${baseline_profile_name}" -o json |
    jq '{uid:.metadata.uid}' >"${WORK_DIR}/baseline-profile.json"
  compute_static_package_digest "${RENDERED_DIR}" >"${WORK_DIR}/static-package-digest"

  render_signal_phase authority
  for file in "${RENDERED_DIR}"/*.yaml; do
    [[ -f "${file}" ]] || continue
    [[ "$(basename "${file}")" == "12-execution-authority-transition.yaml" ]] && continue
    grep -q '[^[:space:]]' "${file}" || continue
    kube_apply_file "${file}"
  done

  transition="${RENDERED_DIR}/12-execution-authority-transition.yaml"
  kube patch configmap project-signal-execution-state \
    -n "${authority_namespace}" \
    --type=json \
    -p "$(cat "${transition}")" \
    --dry-run=server >/dev/null
  kube patch configmap project-signal-execution-state \
    -n "${authority_namespace}" \
    --type=json \
    -p "$(cat "${transition}")"
  kube -n "${namespace}" rollout status \
    deployment/project-signal-controller --timeout=10m
}

install_catalog() {
  local tests="${WORK_DIR}/certification-tests.yaml"
  local bindings="${WORK_DIR}/certification-bindings.yaml"
  local test_name

  (
    cd "${repo_root}"
    go run ./cmd/kubectl-unbounded signal render \
      --filename "${PLAN}" \
      --tests-only >"${tests}"
  )
  kube_apply_file "${tests}"

  for test_name in "${TEST_NAMES[@]}"; do
    approve_test_manifest \
      "${tests}" \
      "${test_name}" \
      "${WORK_DIR}/test-${test_name}.json"
  done

  (
    cd "${repo_root}"
    go run ./cmd/kubectl-unbounded signal bindings \
      --context "${CONTEXT}" \
      --filename "${PLAN}" >"${bindings}"
  )
}

install_metrics() {
  kube_apply_file "${WORK_DIR}/metrics-overlay.yaml"
  kube -n "${namespace}" delete \
    deployment/project-signal-prometheus \
    service/project-signal-prometheus \
    configmap/project-signal-prometheus-config \
    serviceaccount/project-signal-prometheus \
    --ignore-not-found
  kube delete \
    clusterrole/project-signal-prometheus-pod-discovery \
    clusterrolebinding/project-signal-prometheus-pod-discovery \
    --ignore-not-found
  kube -n "${namespace}" rollout status \
    deployment/project-signal-central-prometheus --timeout=10m
  kube -n "${namespace}" rollout status \
    daemonset/project-signal-dcgm-exporter --timeout=10m
}

prometheus_query() {
  local query="$1"
  curl -fsS --get \
    --data-urlencode "query=${query}" \
    "http://127.0.0.1:19090/api/v1/query"
}

validate_metrics_remote() {
  "${REMOTE_SSH[@]}" bash -s -- "${CONTEXT}" "${namespace}" \
    "$((EXPECTED_NODES * EXPECTED_GPUS))" <<'REMOTE'
set -euo pipefail

context="$1"
namespace="$2"
expected_gpu_series="$3"

kubectl --context "${context}" -n "${namespace}" port-forward \
  service/project-signal-central-prometheus 19090:9090 \
  >/dev/null 2>&1 &
port_forward_pid=$!
trap 'kill "${port_forward_pid}" 2>/dev/null || true' EXIT

for _ in $(seq 1 30); do
  if curl -fsS "http://127.0.0.1:19090/-/ready" >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
curl -fsS "http://127.0.0.1:19090/-/ready" >/dev/null
sleep 30

query() {
  curl -fsS --get \
    --data-urlencode "query=$1" \
    "http://127.0.0.1:19090/api/v1/query"
}

value="$(query 'sum(prometheus_remote_storage_samples_total)' |
  jq -r '.data.result[0].value[1] // "0"')"
awk -v value="${value}" 'BEGIN { exit !(value > 0) }'

value="$(query 'sum(prometheus_remote_storage_samples_failed_total)' |
  jq -r '.data.result[0].value[1] // "0"')"
awk -v value="${value}" 'BEGIN { exit !(value == 0) }'

value="$(query 'sum(up{job="project-signal-controller"} == 1)' |
  jq -r '.data.result[0].value[1] // "0"')"
awk -v value="${value}" 'BEGIN { exit !(value >= 1) }'

value="$(query 'count(DCGM_FI_DEV_GPU_UTIL{provider!=""})' |
  jq -r '.data.result[0].value[1] // "0"')"
awk -v value="${value}" -v expected="${expected_gpu_series}" \
  'BEGIN { exit !(value >= expected) }'

printf 'metrics validation passed: remote-write and %s GPU series are healthy\n' "${value}"
REMOTE
}

validate_metrics() {
  local port_forward_log="${WORK_DIR}/prometheus-port-forward.log"
  local port_forward_pid
  local response value

  kube get namespace "${namespace}" >/dev/null 2>&1 ||
    fail "Project Signal is not installed; run ACTION=install or ACTION=start first"
  kube -n "${namespace}" get service project-signal-central-prometheus >/dev/null 2>&1 ||
    fail "Project Signal metrics are not installed; run ACTION=install or ACTION=start first"

  if [[ -n "${REMOTE_HOST:-}" ]]; then
    validate_metrics_remote

    return
  fi

  kubectl --context "${CONTEXT}" -n "${namespace}" port-forward \
    service/project-signal-central-prometheus 19090:9090 \
    >"${port_forward_log}" 2>&1 &
  port_forward_pid=$!
  trap "kill ${port_forward_pid} 2>/dev/null || true; wait ${port_forward_pid} 2>/dev/null || true" EXIT

  for _ in $(seq 1 30); do
    if curl -fsS "http://127.0.0.1:19090/-/ready" >/dev/null 2>&1; then
      break
    fi
    sleep 1
  done
  curl -fsS "http://127.0.0.1:19090/-/ready" >/dev/null ||
    fail "central Prometheus did not become ready"

  sleep 30
  response="$(prometheus_query 'sum(prometheus_remote_storage_samples_total)')"
  value="$(jq -r '.data.result[0].value[1] // "0"' <<<"${response}")"
  awk -v value="${value}" 'BEGIN { exit !(value > 0) }' ||
    fail "remote-write has not sent any samples"

  response="$(prometheus_query 'sum(prometheus_remote_storage_samples_failed_total)')"
  value="$(jq -r '.data.result[0].value[1] // "0"' <<<"${response}")"
  awk -v value="${value}" 'BEGIN { exit !(value == 0) }' ||
    fail "prometheus_remote_storage_samples_failed_total is ${value}, expected 0"

  response="$(prometheus_query 'sum(up{job="project-signal-controller"} == 1)')"
  value="$(jq -r '.data.result[0].value[1] // "0"' <<<"${response}")"
  [[ "${value%.*}" -ge 1 ]] || fail "controller metrics target is not up"

  response="$(prometheus_query 'count(DCGM_FI_DEV_GPU_UTIL{provider!=""})')"
  value="$(jq -r '.data.result[0].value[1] // "0"' <<<"${response}")"
  [[ "${value%.*}" -ge $((EXPECTED_NODES * EXPECTED_GPUS)) ]] ||
    fail "only ${value} provider-attributed GPU series are visible"

  kill "${port_forward_pid}" 2>/dev/null || true
  wait "${port_forward_pid}" 2>/dev/null || true
  trap - EXIT
  printf 'metrics validation passed: remote-write and %s GPU series are healthy\n' "${value}"
}

install_all() {
  preflight
  install_argo
  install_signal_runtime
  verify_controller_source_commit
  install_execution_authority
  install_catalog
  install_metrics
  validate_metrics
}

render_run_package() {
  local mode="$1"
  local inputs
  local package="${WORK_DIR}/certification-package-${mode}.yaml"

  case "${mode}" in
    smoke)
      inputs="${SMOKE_INPUTS}"
      ;;
    full)
      inputs="${RUN_INPUTS}"
      ;;
    *)
      fail "unknown run mode: ${mode}"
      ;;
  esac

  (
    cd "${repo_root}"
    go run ./cmd/kubectl-unbounded signal render \
      --filename "${PLAN}" \
      --bindings "${WORK_DIR}/certification-bindings.yaml" \
      --inputs "${inputs}" >"${package}"
  )
  kube_apply_file "${package}" "${namespace}"
}

apply_profile() {
  local profile="${WORK_DIR}/profile.yaml"

  jq -n \
    --arg name "${PROFILE_NAME}" \
    --arg suite "${SUITE_NAME}" \
    --arg installation "${INSTALLATION}" \
    --argjson labels "$(jq '.spec.nodeSelector' "${CONFIG_JSON}")" \
    '{
      apiVersion:"signal.unbounded-cloud.io/v1alpha1",
      kind:"CertificationProfile",
      metadata:{
        name:$name,
        labels:{
          "app.kubernetes.io/part-of":"project-signal",
          "signal.unbounded-cloud.io/installation":$installation
        }
      },
      spec:{
        suite:{name:$suite},
        participants:{count:1,selector:{matchLabels:$labels}}
      }
    }' | yq -P >"${profile}"
  kube_apply_file "${profile}"
}

apply_profile_and_policy() {
  local duration="$1"
  local mode="$2"
  local policy="${WORK_DIR}/campaign-policy-${mode}.yaml"
  local campaigns empty_campaigns profile_uid policy_name

  apply_profile
  profile_uid="$(kube get certificationprofile "${PROFILE_NAME}" \
    -o jsonpath='{.metadata.uid}')"

  policy_name="project-signal-${INSTALLATION}-${mode}"
  if [[ "${mode}" == "smoke" ]] &&
    kube get certificationcampaignpolicy "${policy_name}" >/dev/null 2>&1; then
    campaigns="$(kube -n "${namespace}" get certificationcampaigns -o json)"
    empty_campaigns="$(
      jq -r --arg policy "${policy_name}" '
        [.items[] | select(.spec.policy.name == $policy)] as $campaigns |
        if ($campaigns | length) > 0 and
          all($campaigns[];
            .status.phase == "Completed" and
            ((.status.succeededRuns // 0) +
             (.status.failedRuns // 0) +
             (.status.inconclusiveRuns // 0) +
             (.status.canceledRuns // 0)) == 0
          )
        then $campaigns[].metadata.name
        else empty
        end
      ' <<<"${campaigns}"
    )"
    if [[ -n "${empty_campaigns}" ]]; then
      while IFS= read -r campaign; do
        kube -n "${namespace}" delete certificationcampaign "${campaign}" --wait=true
      done <<<"${empty_campaigns}"
      kube delete certificationcampaignpolicy "${policy_name}" --wait=true
      printf 'reset empty smoke campaigns whose admission window expired\n'
    fi
  fi

  jq -n \
    --arg name "${policy_name}" \
    --arg profile "${PROFILE_NAME}" \
    --arg profileUID "${profile_uid}" \
    --arg duration "${duration}s" \
    --arg installation "${INSTALLATION}" \
    --argjson labels "$(jq '.spec.nodeSelector' "${CONFIG_JSON}")" \
    '{
      apiVersion:"signal.unbounded-cloud.io/v1alpha1",
      kind:"CertificationCampaignPolicy",
      metadata:{
        name:$name,
        labels:{
          "app.kubernetes.io/part-of":"project-signal",
          "signal.unbounded-cloud.io/installation":$installation
        }
      },
      spec:{
        trigger:"OnNodeReady",
        duration:$duration,
        stopOnFailure:true,
        nodeSelector:{matchLabels:$labels},
        profile:{name:$profile,uid:$profileUID}
      }
    }' | yq -P >"${policy}"
  kube_apply_file "${policy}"
}

wait_for_smoke() {
  local deadline=$((SECONDS + 1800))
  local campaigns completed succeeded failed policy_name
  policy_name="project-signal-${INSTALLATION}-smoke"

  while ((SECONDS < deadline)); do
    campaigns="$(kube -n "${namespace}" get certificationcampaigns \
      -o json)"
    completed="$(
      jq --arg policy "${policy_name}" \
        '[.items[] | select(.spec.policy.name == $policy and .status.phase == "Completed")] | length' \
        <<<"${campaigns}"
    )"
    succeeded="$(
      jq --arg policy "${policy_name}" \
        '[.items[] | select(.spec.policy.name == $policy and .status.succeededRuns >= 1)] | length' \
        <<<"${campaigns}"
    )"
    failed="$(
      jq --arg policy "${policy_name}" \
        '[.items[] | select(
          .spec.policy.name == $policy and (
            (.status.failedRuns // 0) > 0 or
            (.status.inconclusiveRuns // 0) > 0 or
            (.status.canceledRuns // 0) > 0
          )
        )] | length' <<<"${campaigns}"
    )"
    if [[ "${failed}" != "0" ]]; then
      cancel_runs_for_policy "${policy_name}"
      fail "smoke produced a non-passing Run"
    fi
    if [[ "${completed}" == "${EXPECTED_NODES}" && "${succeeded}" == "${EXPECTED_NODES}" ]]; then
      printf 'smoke passed on all %s Nodes\n' "${EXPECTED_NODES}"
      return
    fi
    sleep 10
  done
  fail "smoke did not complete on all Nodes within 30 minutes"
}

stop_full_campaign_after_admission() {
  local deadline=$((SECONDS + 300))
  local campaigns policy_name
  local -a admitted=()

  policy_name="project-signal-${INSTALLATION}-full"
  while ((SECONDS < deadline)); do
    campaigns="$(kube -n "${namespace}" get certificationcampaigns -o json)"
    mapfile -t admitted < <(
      jq -r --arg policy "${policy_name}" '
        .items[] |
        select(
          .spec.policy.name == $policy and
          (.status.currentRun.name // "") != ""
        ) |
        .metadata.name
      ' <<<"${campaigns}"
    )
    if [[ "${#admitted[@]}" == "${EXPECTED_NODES}" ]]; then
      local campaign
      for campaign in "${admitted[@]}"; do
        kube -n "${namespace}" patch certificationcampaign "${campaign}" \
          --type=merge -p '{"spec":{"stop":true}}' >/dev/null
      done
      printf '24-hour campaign admitted %s Run and is stopped from admitting another\n' \
        "${EXPECTED_NODES}"
      return
    fi
    sleep 5
  done

  fail "24-hour campaign did not admit exactly ${EXPECTED_NODES} Run within 5 minutes"
}

cancel_runs_for_policy() {
  local policy_name="$1"
  local campaigns deadline runs_json run phase
  campaigns="$(
    kube -n "${namespace}" get certificationcampaigns -o json |
      jq -c --arg policy "${policy_name}" \
        '[.items[] | select(.spec.policy.name == $policy) | .metadata.name]'
  )"

  while IFS= read -r campaign; do
    [[ -n "${campaign}" ]] || continue
    kube -n "${namespace}" delete certificationcampaign "${campaign}" \
      --ignore-not-found --wait=true
  done < <(jq -r '.[]' <<<"${campaigns}")
  kube delete certificationcampaignpolicy "${policy_name}" \
    --ignore-not-found --wait=true

  deadline=$((SECONDS + 900))
  while ((SECONDS < deadline)); do
    runs_json="$(kube -n "${namespace}" get certificationruns -o json)"
    while IFS=$'\t' read -r run phase; do
      [[ -n "${run}" ]] || continue
      if [[ ! "${phase}" =~ ^(Succeeded|Failed|Inconclusive|Canceled)$ ]]; then
        kube -n "${namespace}" patch certificationrun "${run}" \
          --type=merge -p '{"spec":{"cancel":true}}'
      fi
    done < <(
      jq -r --argjson campaigns "${campaigns}" '
        .items[] |
        . as $run |
        select($campaigns | index($run.metadata.labels["signal.unbounded-cloud.io/campaign"])) |
        [.metadata.name, (.status.phase // "")] |
        @tsv
      ' <<<"${runs_json}"
    )
    if jq -e --argjson campaigns "${campaigns}" '
      all(
        .items[] |
        . as $run |
        select($campaigns | index($run.metadata.labels["signal.unbounded-cloud.io/campaign"]));
        (.status.phase // "") | test("^(Succeeded|Failed|Inconclusive|Canceled)$")
      )
    ' <<<"${runs_json}" >/dev/null; then
      break
    fi
    sleep 5
  done

  while IFS= read -r run; do
    [[ -n "${run}" ]] || continue
    kube -n "${namespace}" patch certificationrun "${run}" \
      --type=merge -p '{"spec":{"release":true}}'
  done < <(
    jq -r --argjson campaigns "${campaigns}" '
      .items[] |
      . as $run |
      select($campaigns | index($run.metadata.labels["signal.unbounded-cloud.io/campaign"])) |
      .metadata.name
    ' <<<"${runs_json}"
  )

  deadline=$((SECONDS + 900))
  while ((SECONDS < deadline)); do
    runs_json="$(kube -n "${namespace}" get certificationruns -o json)"
    if jq -e --argjson campaigns "${campaigns}" '
      [
        .items[] |
        . as $run |
        select($campaigns | index($run.metadata.labels["signal.unbounded-cloud.io/campaign"]))
      ] as $runs |
      ($runs | length) > 0 and
      all($runs[]; any(.status.conditions[]?; .type == "Released" and .status == "True"))
    ' <<<"${runs_json}" >/dev/null; then
      return
    fi
    sleep 5
  done
  fail "smoke cleanup did not release all provider Nodes within 15 minutes"
}

write_intent_file() {
  local content="$1"
  local pending="${INTENT_FILE}.pending.$$"

  mkdir -p "$(dirname "${INTENT_FILE}")"
  umask 077
  printf '%s\n' "${content}" >"${pending}"
  mv "${pending}" "${INTENT_FILE}"
}

acquire_intent_lock() {
  local process_id="${BASHPID:-$$}"
  INTENT_LOCK="${INTENT_FILE}.lock"
  INTENT_LOCK_READY="${INTENT_LOCK}.ready.${process_id}"
  local attempt status
  mkdir -p "$(dirname "${INTENT_LOCK}")"
  rm -f "${INTENT_LOCK_READY}"

  python3 - "${INTENT_LOCK}" "${INTENT_LOCK_READY}" "${process_id}" <<'PY' &
import fcntl
import os
import pathlib
import sys
import time

lock_path, ready_path, parent = sys.argv[1], pathlib.Path(sys.argv[2]), int(sys.argv[3])
ready_pending = ready_path.with_name(ready_path.name + f".{os.getpid()}")

def ready(status):
    ready_pending.write_text(status)
    os.replace(ready_pending, ready_path)

descriptor = os.open(lock_path, os.O_RDWR | os.O_CREAT, 0o600)
try:
    fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
except BlockingIOError:
    ready("busy")
    raise SystemExit(73)

ready("acquired")
while os.getppid() == parent:
    time.sleep(0.1)
PY
  INTENT_LOCK_PID=$!

  for attempt in {1..100}; do
    if [[ -f "${INTENT_LOCK_READY}" ]]; then
      status="$(<"${INTENT_LOCK_READY}")"
      rm -f "${INTENT_LOCK_READY}"
      INTENT_LOCK_READY=""
      if [[ "${status}" == "acquired" ]]; then
        return
      fi
      wait "${INTENT_LOCK_PID}" 2>/dev/null || true
      INTENT_LOCK_PID=""
      fail "another certification operator owns ${INTENT_LOCK}"
    fi
    if ! kill -0 "${INTENT_LOCK_PID}" 2>/dev/null; then
      wait "${INTENT_LOCK_PID}" 2>/dev/null || true
      INTENT_LOCK_PID=""
      fail "certification operator lock process exited before acquiring ${INTENT_LOCK}"
    fi
    sleep 0.05
  done

  release_intent_lock
  fail "timed out acquiring certification operator lock ${INTENT_LOCK}"
}

release_intent_lock() {
  if [[ -n "${INTENT_LOCK_PID:-}" ]]; then
    kill "${INTENT_LOCK_PID}" 2>/dev/null || true
    wait "${INTENT_LOCK_PID}" 2>/dev/null || true
  fi
  [[ -z "${INTENT_LOCK_READY:-}" ]] || rm -f "${INTENT_LOCK_READY}"
  INTENT_LOCK_PID=""
  INTENT_LOCK_READY=""
  INTENT_LOCK=""
}

validate_intent_namespace() {
  local intent_namespace
  intent_namespace="$(jq -r '.namespace // ""' "${INTENT_FILE}")"
  [[ "${intent_namespace}" == "${namespace}" ]] ||
    fail "persisted Run location namespace ${intent_namespace:-<missing>} does not match configured namespace ${namespace}; ownership remains locked"
}

validate_intent_identity() {
  local node_name="$1"
  local node_uid="$2"
  local profile_uid="$3"
  local suite_uid="$4"
  local controller_image adapter_image

  controller_image="$(config_value '.spec.images.controller')"
  adapter_image="$(config_value '.spec.images.adapter')"
  validate_intent_namespace
  jq -e \
    --arg context "${CONTEXT}" \
    --arg installation "${INSTALLATION}" \
    --arg namespace "${namespace}" \
    --arg profile "${PROFILE_NAME}" \
    --arg profileUID "${profile_uid}" \
    --arg suite "${SUITE_NAME}" \
    --arg suiteUID "${suite_uid}" \
    --arg node "${node_name}" \
    --arg nodeUID "${node_uid}" \
    --arg sourceCommit "${SOURCE_COMMIT}" \
    --arg controllerImage "${controller_image}" \
    --arg adapterImage "${adapter_image}" '
      .version == 1 and
      .context == $context and
      .installation == $installation and
      .namespace == $namespace and
      .profile.name == $profile and
      .profile.uid == $profileUID and
      .suite.name == $suite and
      .suite.uid == $suiteUID and
      .participant.nodeName == $node and
      .participant.nodeUID == $nodeUID and
      .components.sourceCommit == $sourceCommit and
      .components.controllerImage == $controllerImage and
      .components.adapterImage == $adapterImage and
      (.intentID | test("^run-once-[0-9a-f]{24}$")) and
      (.runName | type == "string") and
      (.runUID | type == "string")
    ' "${INTENT_FILE}" >/dev/null ||
    fail "persisted intent does not match the approved context, profile, suite, participant, or component pins"
}

ensure_run_once_intent() {
  local node_name node_uid profile_uid suite_uid seed intent_id requested_at
  local controller_image adapter_image

  node_name="$(jq -r '.items[0].metadata.name' "${WORK_DIR}/nodes.json")"
  node_uid="$(jq -r '.items[0].metadata.uid' "${WORK_DIR}/nodes.json")"
  profile_uid="$(kube get certificationprofile "${PROFILE_NAME}" -o jsonpath='{.metadata.uid}')"
  suite_uid="$(kube get certificationsuite "${SUITE_NAME}" -o jsonpath='{.metadata.uid}')"

  if [[ -f "${INTENT_FILE}" ]]; then
    validate_intent_identity "${node_name}" "${node_uid}" "${profile_uid}" "${suite_uid}"
    return
  fi

  requested_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  seed="${CONTEXT}|${INSTALLATION}|${namespace}|${PROFILE_NAME}|${profile_uid}|${SUITE_NAME}|${suite_uid}|${node_uid}|${requested_at}"
  intent_id="run-once-$(printf '%s' "${seed}" | git hash-object --stdin | cut -c1-24)"
  controller_image="$(config_value '.spec.images.controller')"
  adapter_image="$(config_value '.spec.images.adapter')"

  write_intent_file "$(
    jq -n \
      --arg intentID "${intent_id}" \
      --arg requestedAt "${requested_at}" \
      --arg context "${CONTEXT}" \
      --arg installation "${INSTALLATION}" \
      --arg namespace "${namespace}" \
      --arg profile "${PROFILE_NAME}" \
      --arg profileUID "${profile_uid}" \
      --arg suite "${SUITE_NAME}" \
      --arg suiteUID "${suite_uid}" \
      --arg node "${node_name}" \
      --arg nodeUID "${node_uid}" \
      --arg sourceCommit "${SOURCE_COMMIT}" \
      --arg controllerImage "${controller_image}" \
      --arg adapterImage "${adapter_image}" '{
        version:1,
        intentID:$intentID,
        requestedAt:$requestedAt,
        context:$context,
        installation:$installation,
        namespace:$namespace,
        profile:{name:$profile,uid:$profileUID},
        suite:{name:$suite,uid:$suiteUID},
        participant:{nodeName:$node,nodeUID:$nodeUID},
        components:{
          sourceCommit:$sourceCommit,
          controllerImage:$controllerImage,
          adapterImage:$adapterImage
        },
        runName:"",
        runUID:""
      }'
  )"
  printf 'persisted certification intent %s at %s\n' "${intent_id}" "${INTENT_FILE}"
}

persist_intent_run() {
  local run_name="$1"
  local run_uid="$2"
  local pending="${INTENT_FILE}.pending.$$"

  jq -e \
    --arg runName "${run_name}" \
    --arg runUID "${run_uid}" '
      (.runName == "" or .runName == $runName) and
      (.runUID == "" or .runUID == $runUID)
    ' "${INTENT_FILE}" >/dev/null ||
    fail "persisted Run identity conflicts with the admitted Run"
  jq \
    --arg runName "${run_name}" \
    --arg runUID "${run_uid}" '
      .runName = $runName |
      .runUID = $runUID
    ' "${INTENT_FILE}" >"${pending}"
  mv "${pending}" "${INTENT_FILE}"
}

discover_intent_run() {
  local intent_id intent_namespace runs matches count run_name run_uid

  intent_id="$(jq -r '.intentID' "${INTENT_FILE}")"
  intent_namespace="$(jq -r '.namespace' "${INTENT_FILE}")"
  runs="$(kube -n "${intent_namespace}" get certificationruns -o json)"
  matches="$(
    jq -c \
      --arg intent "${intent_id}" \
      --arg profile "${PROFILE_NAME}" \
      --arg profileUID "$(jq -r '.profile.uid' "${INTENT_FILE}")" \
      --arg suite "${SUITE_NAME}" \
      --arg suiteUID "$(jq -r '.suite.uid' "${INTENT_FILE}")" \
      --arg nodeUID "$(jq -r '.participant.nodeUID' "${INTENT_FILE}")" '
        [.items[] | select(
          .metadata.annotations["signal.unbounded-cloud.io/operator-intent"] == $intent and
          .spec.profile.name == $profile and
          .spec.profile.uid == $profileUID and
          .spec.suite.name == $suite and
          .spec.suite.uid == $suiteUID and
          any(.spec.participants[]; .nodeUID == $nodeUID)
        )]
      ' <<<"${runs}"
  )"
  count="$(jq 'length' <<<"${matches}")"
  [[ "${count}" -le 1 ]] ||
    fail "operator intent ${intent_id} resolved to ${count} Runs"
  [[ "${count}" == "1" ]] || return 1

  run_name="$(jq -r '.[0].metadata.name' <<<"${matches}")"
  run_uid="$(jq -r '.[0].metadata.uid' <<<"${matches}")"
  [[ -n "${run_uid}" ]] || fail "admitted Run ${run_name} has no UID"
  persist_intent_run "${run_name}" "${run_uid}"
  printf '%s\n' "${run_name}"
}

request_run_once_locked() {
  local intent_id node_name run_name deadline node_json request reservation node_intent patch

  ensure_run_once_intent
  run_name="$(jq -r '.runName' "${INTENT_FILE}")"
  if [[ -n "${run_name}" ]]; then
    validated_intent_run_json >/dev/null
    printf 'resuming certification Run %s\n' "${run_name}"
    return
  fi

  if run_name="$(discover_intent_run)"; then
    validated_intent_run_json >/dev/null
    printf 'resumed certification Run %s after an uncertain API response\n' "${run_name}"
    return
  fi

  intent_id="$(jq -r '.intentID' "${INTENT_FILE}")"
  node_name="$(jq -r '.participant.nodeName' "${INTENT_FILE}")"
  node_json="$(kube get node "${node_name}" -o json)"
  request="$(jq -r '.metadata.labels["signal.unbounded-cloud.io/certification-request"] // ""' <<<"${node_json}")"
  reservation="$(jq -r '.metadata.annotations["signal.unbounded-cloud.io/reserved-by"] // ""' <<<"${node_json}")"
  node_intent="$(jq -r '.metadata.annotations["signal.unbounded-cloud.io/operator-intent"] // ""' <<<"${node_json}")"

  [[ -z "${reservation}" ]] ||
    fail "participant ${node_name} is already reserved by Run ${reservation}"
  if [[ -n "${request}" && ("${request}" != "${PROFILE_NAME}" || "${node_intent}" != "${intent_id}") ]]; then
    fail "participant ${node_name} already has a different certification request"
  fi

  if [[ -z "${request}" ]]; then
    patch="$(
      jq -nc \
        --arg profile "${PROFILE_NAME}" \
        --arg intent "${intent_id}" '{
          metadata:{
            labels:{"signal.unbounded-cloud.io/certification-request":$profile},
            annotations:{"signal.unbounded-cloud.io/operator-intent":$intent}
          }
        }'
    )"
    kube patch node "${node_name}" --type=merge -p "${patch}" >/dev/null
    printf 'requested exactly one certification Run with intent %s\n' "${intent_id}"
  fi

  deadline=$((SECONDS + 300))
  while ((SECONDS < deadline)); do
    if run_name="$(discover_intent_run)"; then
      validated_intent_run_json >/dev/null
      printf 'certification Run admitted: %s\n' "${run_name}"
      return
    fi
    sleep 5
  done
  fail "certification intent ${intent_id} was not admitted within 5 minutes; rerun resume without deleting the intent"
}

request_run_once() {
  acquire_intent_lock
  trap release_intent_lock EXIT
  trap 'release_intent_lock; exit 130' INT
  trap 'release_intent_lock; exit 143' TERM
  request_run_once_locked
  release_intent_lock
  trap - EXIT INT TERM
}

run_once() {
  preflight
  validate_metrics
  render_run_package full
  apply_profile
  request_run_once
}

intent_run_name() {
  [[ -f "${INTENT_FILE}" ]] || fail "certification intent does not exist: ${INTENT_FILE}"
  local run_name
  run_name="$(jq -r '.runName // ""' "${INTENT_FILE}")"
  [[ -n "${run_name}" ]] || fail "certification intent has not been admitted; use resume"
  printf '%s\n' "${run_name}"
}

validate_intent_config() {
  validate_intent_namespace
  jq -e \
    --arg context "${CONTEXT}" \
    --arg installation "${INSTALLATION}" \
    --arg namespace "${namespace}" \
    --arg profile "${PROFILE_NAME}" \
    --arg suite "${SUITE_NAME}" \
    --arg sourceCommit "${SOURCE_COMMIT}" \
    --arg controllerImage "$(config_value '.spec.images.controller')" \
    --arg adapterImage "$(config_value '.spec.images.adapter')" '
      .context == $context and
      .installation == $installation and
      .namespace == $namespace and
      .profile.name == $profile and
      .suite.name == $suite and
      .components.sourceCommit == $sourceCommit and
      .components.controllerImage == $controllerImage and
      .components.adapterImage == $adapterImage
    ' "${INTENT_FILE}" >/dev/null ||
    fail "persisted intent does not belong to this target context and approved configuration"
}

validated_intent_run_json() {
  local intent_namespace run_name run_uid run_json
  [[ -f "${INTENT_FILE}" ]] || fail "certification intent does not exist: ${INTENT_FILE}"
  validate_intent_config
  run_name="$(jq -r '.runName // ""' "${INTENT_FILE}")"
  run_uid="$(jq -r '.runUID // ""' "${INTENT_FILE}")"
  intent_namespace="$(jq -r '.namespace // ""' "${INTENT_FILE}")"
  [[ -n "${run_name}" && -n "${run_uid}" ]] ||
    fail "certification intent has no admitted Run identity; use resume"
  if ! run_json="$(kube -n "${intent_namespace}" get certificationrun "${run_name}" -o json 2>&1)"; then
    fail "cannot read persisted Run at ${intent_namespace}/${run_name}; ownership remains locked: ${run_json}"
  fi
  jq -e \
    --arg runName "${run_name}" \
    --arg runUID "${run_uid}" \
    --arg intent "$(jq -r '.intentID' "${INTENT_FILE}")" \
    --arg profile "$(jq -r '.profile.name' "${INTENT_FILE}")" \
    --arg profileUID "$(jq -r '.profile.uid' "${INTENT_FILE}")" \
    --arg suite "$(jq -r '.suite.name' "${INTENT_FILE}")" \
    --arg suiteUID "$(jq -r '.suite.uid' "${INTENT_FILE}")" \
    --arg node "$(jq -r '.participant.nodeName' "${INTENT_FILE}")" \
    --arg nodeUID "$(jq -r '.participant.nodeUID' "${INTENT_FILE}")" '
      .metadata.name == $runName and
      .metadata.uid == $runUID and
      .metadata.annotations["signal.unbounded-cloud.io/operator-intent"] == $intent and
      .spec.profile.name == $profile and
      .spec.profile.uid == $profileUID and
      .spec.suite.name == $suite and
      .spec.suite.uid == $suiteUID and
      any(.spec.participants[]; .nodeName == $node and .nodeUID == $nodeUID)
    ' <<<"${run_json}" >/dev/null ||
    fail "live Run does not match the persisted target, UID, intent, Profile, Suite, and participant identity"
  printf '%s\n' "${run_json}"
}

status_run_once() {
  preflight_config
  validated_intent_run_json | jq '{
    run:.metadata.name,
    uid:.metadata.uid,
    phase:(.status.phase // "Pending"),
    reason:(.status.reason // ""),
    released:any(.status.conditions[]?; .type == "Released" and .status == "True")
  }'
}

watch_run_once() {
  preflight_config
  local run_json phase previous=""
  while true; do
    run_json="$(validated_intent_run_json)"
    phase="$(jq -r '.status.phase // "Pending"' <<<"${run_json}")"
    if [[ "${phase}" != "${previous}" ]]; then
      jq '{
        run:.metadata.name,
        uid:.metadata.uid,
        phase:(.status.phase // "Pending"),
        reason:(.status.reason // "")
      }' <<<"${run_json}"
      previous="${phase}"
    fi
    [[ "${phase}" =~ ^(Succeeded|Failed|Inconclusive|Canceled)$ ]] && return
    sleep 5
  done
}

report_run_once() {
  preflight_config
  local run_name run_json phase evidence_digest missing_evidence=false
  run_name="$(intent_run_name)"
  run_json="$(validated_intent_run_json)"
  phase="$(jq -r '.status.phase // "Pending"' <<<"${run_json}")"
  [[ "${phase}" =~ ^(Succeeded|Failed|Inconclusive|Canceled)$ ]] ||
    fail "Run ${run_name} is not terminal: ${phase}"

  evidence_digest="$(jq -r '.status.evidence.digest // ""' <<<"${run_json}")"
  if [[ -z "${evidence_digest}" ]] ||
    ! jq -e '.status.evidence.identity != null' <<<"${run_json}" >/dev/null; then
    missing_evidence=true
  fi
  if ! jq -e '(.status.checks | length) > 0 and all(.status.checks[]; (.verdict // "") == "Passed")' \
    <<<"${run_json}" >/dev/null; then
    missing_evidence=true
  fi

  jq -n \
    --arg run "${run_name}" \
    --arg phase "${phase}" \
    --arg evidenceDigest "${evidence_digest}" \
    --argjson released "$(
      jq 'any(.status.conditions[]?; .type == "Released" and .status == "True")' <<<"${run_json}"
    )" \
    --argjson completeEvidence "$([[ "${missing_evidence}" == "false" ]] && echo true || echo false)" '{
      run:$run,
      phase:$phase,
      verdict:(
        if $phase == "Succeeded" and $completeEvidence then "Pass"
        elif $phase == "Failed" then "Fail"
        else "Inconclusive"
        end
      ),
      evidenceDigest:$evidenceDigest,
      completeEvidence:$completeEvidence,
      released:$released
    }'

  [[ "${phase}" == "Succeeded" && "${missing_evidence}" == "false" ]]
}

release_run_once() {
  preflight_config
  local intent_namespace run_name run_uid run_json phase patch deadline
  run_name="$(intent_run_name)"
  run_uid="$(jq -r '.runUID' "${INTENT_FILE}")"
  intent_namespace="$(jq -r '.namespace' "${INTENT_FILE}")"
  run_json="$(validated_intent_run_json)"
  phase="$(jq -r '.status.phase // ""' <<<"${run_json}")"
  [[ "${phase}" =~ ^(Succeeded|Failed|Inconclusive|Canceled)$ ]] ||
    fail "Run ${run_name} is not terminal and cannot be released: ${phase}"
  patch="$(
    jq -nc --arg uid "${run_uid}" '[
      {op:"test",path:"/metadata/uid",value:$uid},
      {op:"add",path:"/spec/release",value:true}
    ]'
  )"
  kube -n "${intent_namespace}" patch certificationrun "${run_name}" \
    --type=json -p "${patch}" >/dev/null
  deadline=$((SECONDS + 900))
  while ((SECONDS < deadline)); do
    run_json="$(validated_intent_run_json)"
    if jq -e 'any(.status.conditions[]?; .type == "Released" and .status == "True")' \
      <<<"${run_json}" >/dev/null; then
      printf 'released resources owned by certification Run %s\n' "${run_name}"
      return
    fi
    sleep 5
  done
  fail "Run ${run_name} did not report Released=True within 15 minutes"
}

run_mode() {
  local mode="$1"
  local duration

  preflight
  validate_metrics
  case "${mode}" in
    smoke)
      duration=120
      ;;
    full)
      duration=86400
      ;;
    *)
      fail "unknown run mode: ${mode}"
      ;;
  esac

  render_run_package "${mode}"
  apply_profile_and_policy "${duration}" "${mode}"

  if [[ "${mode}" == "smoke" ]]; then
    wait_for_smoke
  else
    stop_full_campaign_after_admission
    printf '24-hour campaign launched for selector %s\n' "${SELECTOR}"
  fi
}

status() {
  preflight_config
  printf 'Grafana: %s\n\n' "${GRAFANA_DOMAIN}"
  printf 'Campaign policies:\n'
  kube get certificationcampaignpolicies \
    -l "signal.unbounded-cloud.io/installation=${INSTALLATION}" -o wide || true
  printf '\nCampaigns:\n'
  kube -n "${namespace}" get certificationcampaigns -o wide || true
  printf '\nRuns:\n'
  kube -n "${namespace}" get certificationruns -o wide || true
  printf '\nWorkflows:\n'
  kube -n "${namespace}" get workflows -o wide || true
  printf '\nPods:\n'
  kube -n "${namespace}" get pods -o wide || true
  validate_metrics
}

cancel_and_release_runs() {
  local runs_json run phase released deadline
  runs_json="$(kube -n "${namespace}" get certificationruns -o json 2>/dev/null || echo '{"items":[]}')"
  while IFS=$'\t' read -r run phase; do
    [[ -n "${run}" ]] || continue
    if [[ ! "${phase}" =~ ^(Succeeded|Failed|Inconclusive|Canceled)$ ]]; then
      kube -n "${namespace}" patch certificationrun "${run}" \
        --type=merge -p '{"spec":{"cancel":true}}'
    fi
  done < <(jq -r '.items[] | [.metadata.name, (.status.phase // "")] | @tsv' <<<"${runs_json}")

  deadline=$((SECONDS + 900))
  while ((SECONDS < deadline)); do
    runs_json="$(kube -n "${namespace}" get certificationruns -o json 2>/dev/null || echo '{"items":[]}')"
    if jq -e 'all(.items[]; (.status.phase // "") | test("^(Succeeded|Failed|Inconclusive|Canceled)$"))' \
      <<<"${runs_json}" >/dev/null; then
      break
    fi
    sleep 5
  done

  while IFS= read -r run; do
    [[ -n "${run}" ]] || continue
    kube -n "${namespace}" patch certificationrun "${run}" \
      --type=merge -p '{"spec":{"release":true}}'
  done < <(jq -r '.items[].metadata.name' <<<"${runs_json}")

  deadline=$((SECONDS + 900))
  while ((SECONDS < deadline)); do
    runs_json="$(kube -n "${namespace}" get certificationruns -o json 2>/dev/null || echo '{"items":[]}')"
    released="$(jq '[.items[] | select(any(.status.conditions[]?; .type == "Released" and .status == "True"))] | length' <<<"${runs_json}")"
    [[ "${released}" == "$(jq '.items | length' <<<"${runs_json}")" ]] && return
    sleep 5
  done
  fail "not all Runs released their Nodes within 15 minutes"
}

capture_run_evidence() {
  local stage="$1"
  local stage_dir="${EVIDENCE_DIR}/${stage}"
  local run_json="${stage_dir}/run.json"
  local run_uid campaign_name
  local -a participant_nodes=()

  mkdir -p "${stage_dir}"
  kube -n "${namespace}" get certificationrun "${RUN_NAME}" -o json >"${run_json}"
  run_uid="$(jq -r '.metadata.uid // ""' "${run_json}")"
  [[ -n "${run_uid}" ]] || fail "Run ${RUN_NAME} has no UID"
  campaign_name="$(jq -r '.spec.campaign.name // ""' "${run_json}")"
  mapfile -t participant_nodes < <(jq -r '.spec.participants[].nodeName' "${run_json}")
  [[ "${#participant_nodes[@]}" -gt 0 ]] ||
    fail "Run ${RUN_NAME} has no participants"

  if [[ -n "${campaign_name}" ]]; then
    kube -n "${namespace}" get certificationcampaign "${campaign_name}" -o json \
      >"${stage_dir}/campaign.json"
  fi
  kube -n "${namespace}" get workflows \
    -l "signal.unbounded-cloud.io/run-uid=${run_uid}" -o json \
    >"${stage_dir}/workflows.json"
  kube -n "${namespace}" get pods \
    -l "signal.unbounded-cloud.io/run-uid=${run_uid}" -o json \
    >"${stage_dir}/run-pods.json"
  kube get nodes "${participant_nodes[@]}" -o json >"${stage_dir}/nodes.json"
  kube get pods -A -o json >"${stage_dir}/cluster-pods.json"
  kube -n "${namespace}" get deployments,daemonsets,pods -o json \
    >"${stage_dir}/runtime.json"
}

write_evidence_manifest() {
  python3 - "${EVIDENCE_DIR}" <<'PY'
import hashlib
import pathlib
import sys

root = pathlib.Path(sys.argv[1])
manifest = root / "manifest.sha256"
lines = []
for path in sorted(root.rglob("*")):
    if not path.is_file() or path == manifest:
        continue
    digest = hashlib.sha256(path.read_bytes()).hexdigest()
    lines.append(f"{digest}  {path.relative_to(root)}")
manifest.write_text("\n".join(lines) + "\n", encoding="utf-8")
PY
}

validate_run_cleanup() {
  local stage_dir="${EVIDENCE_DIR}/post-closeout"
  local run_json="${stage_dir}/run.json"
  local run_uid

  run_uid="$(jq -r '.metadata.uid // ""' "${run_json}")"
  jq -e '
    (.status.phase // "") | test("^(Succeeded|Failed|Inconclusive|Canceled)$")
  ' "${run_json}" >/dev/null ||
    fail "Run ${RUN_NAME} is not terminal after closeout"
  jq -e '
    any(.status.conditions[]?; .type == "Released" and .status == "True")
  ' "${run_json}" >/dev/null ||
    fail "Run ${RUN_NAME} did not report Released=True"
  jq -e --arg expected "${EXPECTED_GPUS}" '
    all(
      .items[];
      ([.status.conditions[]? | select(.type == "Ready")][0].status // "Unknown") == "True" and
      (.spec.unschedulable // false) == false and
      (.status.capacity["nvidia.com/gpu"] // "0") == $expected and
      (.status.allocatable["nvidia.com/gpu"] // "0") == $expected and
      (.metadata.labels["signal.unbounded-cloud.io/reserved-node-uid"] // "") == "" and
      (.metadata.annotations["signal.unbounded-cloud.io/reserved-by"] // "") == ""
    )
  ' "${stage_dir}/nodes.json" >/dev/null ||
    fail "Run ${RUN_NAME} participants are not Ready, schedulable, unreserved, and fully allocatable"
  jq -e '
    all(.items[]; (.status.phase // "") | test("^(Succeeded|Failed)$"))
  ' "${stage_dir}/run-pods.json" >/dev/null ||
    fail "Run ${RUN_NAME} still has active Pods"
  jq -e --slurpfile run "${run_json}" '
    [$run[0].spec.participants[].nodeName] as $nodes |
    [
      .items[] |
      select(.spec.nodeName as $node | $nodes | index($node)) |
      select((.status.phase // "") | test("^(Succeeded|Failed)$") | not) |
      select(
        [
          (.spec.initContainers // [])[],
          (.spec.containers // [])[]
        ] |
        any(
          ((.resources.requests["nvidia.com/gpu"] // "0") | tonumber) > 0 or
          ((.resources.limits["nvidia.com/gpu"] // "0") | tonumber) > 0
        )
      )
    ] |
    length == 0
  ' "${stage_dir}/cluster-pods.json" >/dev/null ||
    fail "Run ${RUN_NAME} participants still host active GPU-requesting Pods"

  validate_metrics >"${stage_dir}/metrics-validation.txt"
  jq -n \
    --arg run "${RUN_NAME}" \
    --arg uid "${run_uid}" \
    --arg phase "$(jq -r '.status.phase' "${run_json}")" \
    --argjson participants "$(jq '.spec.participants | length' "${run_json}")" \
    '{
      run: $run,
      runUID: $uid,
      phase: $phase,
      released: true,
      participants: $participants,
      activeRunPods: 0,
      activeGPURequestingPods: 0,
      nodesReadySchedulableUnreserved: true,
      metricsHealthy: true
    }' >"${stage_dir}/verification.json"
}

closeout_run() {
  local evidence_parent campaign_name phase deadline

  require_commands
  preflight_config
  verify_certification_source
  preflight_context
  RUN_NAME="${RUN:-}"
  reject_placeholder "RUN" "${RUN_NAME}"
  [[ "${RUN_NAME}" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ ]] ||
    fail "RUN must be a DNS label"
  [[ -n "${EVIDENCE_DIR:-}" ]] || fail "EVIDENCE_DIR is required"
  evidence_parent="$(cd "$(dirname "${EVIDENCE_DIR}")" && pwd)"
  EVIDENCE_DIR="${evidence_parent}/$(basename "${EVIDENCE_DIR}")"
  [[ ! -e "${EVIDENCE_DIR}" ]] ||
    fail "refusing to overwrite evidence directory: ${EVIDENCE_DIR}"
  umask 077
  mkdir "${EVIDENCE_DIR}"

  capture_run_evidence pre-closeout
  campaign_name="$(
    jq -r '.spec.campaign.name // ""' "${EVIDENCE_DIR}/pre-closeout/run.json"
  )"
  if [[ -n "${campaign_name}" ]]; then
    kube -n "${namespace}" patch certificationcampaign "${campaign_name}" \
      --type=merge -p '{"spec":{"stop":true}}' >/dev/null
  fi

  phase="$(jq -r '.status.phase // ""' "${EVIDENCE_DIR}/pre-closeout/run.json")"
  if [[ ! "${phase}" =~ ^(Succeeded|Failed|Inconclusive|Canceled)$ ]]; then
    kube -n "${namespace}" patch certificationrun "${RUN_NAME}" \
      --type=merge -p '{"spec":{"cancel":true}}' >/dev/null
  fi

  deadline=$((SECONDS + 900))
  while ((SECONDS < deadline)); do
    phase="$(
      kube -n "${namespace}" get certificationrun "${RUN_NAME}" \
        -o jsonpath='{.status.phase}'
    )"
    [[ "${phase}" =~ ^(Succeeded|Failed|Inconclusive|Canceled)$ ]] && break
    sleep 5
  done
  [[ "${phase}" =~ ^(Succeeded|Failed|Inconclusive|Canceled)$ ]] ||
    fail "Run ${RUN_NAME} did not become terminal within 15 minutes"

  kube -n "${namespace}" patch certificationrun "${RUN_NAME}" \
    --type=merge -p '{"spec":{"release":true}}' >/dev/null
  kube -n "${namespace}" wait \
    --for='jsonpath={.status.conditions[?(@.type=="Released")].status}=True' \
    "certificationrun/${RUN_NAME}" --timeout=15m

  capture_run_evidence post-closeout
  validate_run_cleanup
  write_evidence_manifest
  printf 'Project Signal Run %s closed out; evidence: %s\n' \
    "${RUN_NAME}" "${EVIDENCE_DIR}"
}

clean_node_markers() {
  local nodes_json="${WORK_DIR}/nodes.json"
  kube get nodes -l "${SELECTOR}" -o json >"${nodes_json}"

  while IFS= read -r node; do
    local patch
    patch="$(
      jq -c --arg name "${node}" '
        .items[] | select(.metadata.name == $name) |
        (.metadata.annotations["signal.unbounded-cloud.io/reserved-by"] // "") as $run |
        (.metadata.labels["signal.unbounded-cloud.io/reserved-node-uid"] // "") as $nodeUID |
        select($run != "" or $nodeUID != "") |
        {
          metadata:{
            labels: (
              if $nodeUID != ""
              then {"signal.unbounded-cloud.io/reserved-node-uid":null}
              else {}
              end
            ),
            annotations: (
              if $run != ""
              then {"signal.unbounded-cloud.io/reserved-by":null}
              else {}
              end
            )
          }
        } +
        if $run != "" and $nodeUID != ""
        then {spec:{unschedulable:false}}
        else {}
        end
      ' "${nodes_json}"
    )"
    [[ -n "${patch}" ]] &&
      kube patch node "${node}" --type=merge -p "${patch}"
  done < <(jq -r '.items[].metadata.name' "${nodes_json}")
}

restart_full() {
  require_commands
  preflight_config
  verify_certification_source
  preflight_context
  cancel_runs_for_policy "project-signal-${INSTALLATION}-full"
  run_mode full
}

uninstall_all() {
  require_commands
  preflight_config
  verify_certification_source
  preflight_context
  render_signal_phase base
  render_metrics_overlay

  kube_delete_all_if_registered certificationcampaignpolicies
  kube_delete_all_if_registered certificationcampaigns "${namespace}"
  cancel_and_release_runs
  kube_delete_all_if_registered certificationprofiles
  kube_delete_all_if_registered certificationsuites
  kube_delete_all_if_registered certificationtests
  kube_delete_all_if_registered certificationpolicies

  if [[ -n "${REMOTE_HOST:-}" ]]; then
    remote_exec helm uninstall project-signal-argo \
      --kube-context "${CONTEXT}" \
      --namespace "${namespace}" \
      --wait || true
  else
    helm uninstall project-signal-argo \
      --kube-context "${CONTEXT}" \
      --namespace "${namespace}" \
      --wait || true
  fi
  kube_delete_file "${WORK_DIR}/metrics-overlay.yaml" || true
  kube_delete_directory "${RENDERED_DIR}"
  clean_node_markers
  kube delete namespace "${namespace}" "${authority_namespace}" \
    --ignore-not-found --wait
  kube_delete_directory "${RENDERED_DIR}/crd"
  kube delete clusterrole,clusterrolebinding \
    -l app.kubernetes.io/part-of=project-signal \
    --ignore-not-found
  printf 'Project Signal uninstall completed for %s\n' "${INSTALLATION}"
}

main() {
  [[ $# -eq 2 ]] || {
    usage
    exit 2
  }
  local command="$1"
  load_config "$2"

  case "${command}" in
    preflight)
      preflight
      ;;
    install)
      install_all
      ;;
    run-once | resume)
      run_once
      ;;
    start)
      install_all
      run_once
      ;;
    status)
      status_run_once
      ;;
    watch)
      watch_run_once
      ;;
    report)
      report_run_once
      ;;
    release)
      release_run_once
      ;;
    closeout)
      closeout_run
      ;;
    uninstall)
      uninstall_all
      ;;
    *)
      usage
      exit 2
      ;;
  esac
}

if [[ "${PROJECT_SIGNAL_LIB_ONLY:-false}" != "true" ]]; then
  main "$@"
fi
