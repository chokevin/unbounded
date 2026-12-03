// Copyright (c) Microsoft Corporation.
// SPDX-License-Identifier: Apache-2.0

package signal

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

func TestWholeNodeCertificationBundle(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	renderedPath := filepath.Join(t.TempDir(), "tests.yaml")
	command := exec.Command(
		"go",
		"run",
		"./cmd/kubectl-unbounded",
		"signal",
		"render",
		"--tests-only",
		"--filename",
		"deploy/signal/certification/whole-node-24h/certification-plan.yaml",
	)
	command.Dir = repoRoot

	rendered, err := command.Output()
	if err != nil {
		t.Fatalf("render whole-node certification bundle: %v", err)
	}

	if err := os.WriteFile(renderedPath, rendered, 0o600); err != nil {
		t.Fatal(err)
	}

	objects := decodeCertificationBundle(t, rendered)
	workflow := findCertificationObject(t, objects, "WorkflowTemplate", "project-signal-whole-node-burn-v1")
	test := findCertificationObject(t, objects, "CertificationTest", "project-signal-whole-node-burn-v1")

	assertWorkflowArtifactMaterialization(t, workflow)
	assertWorkflowQualificationPublishing(t, workflow)
	assertTestArtifactDigest(t, test)

	materializer := workflowMaterializerCommand(t, workflow)
	testMaterializer(t, materializer)
}

func TestWholeNodeCertificationCriticalInvariants(t *testing.T) {
	t.Parallel()

	required := map[string][]string{
		"certification/whole-node-24h/certification-plan.yaml": {
			"minParticipants: 1",
			"maxParticipants: 1",
			"invocationTimeout: 25h",
			"maxAttempts: 1",
		},
		"certification/whole-node-24h/inputs-run.yaml": {
			`"BURN_DURATION_SECONDS":"86400"`,
			`"EXPECTED_GPU_COUNT":"8"`,
		},
		"certification/whole-node-24h/inputs-smoke.yaml": {
			`"BURN_DURATION_SECONDS":"120"`,
			`"EXPECTED_GPU_COUNT":"8"`,
		},
		"certification/whole-node-24h/workflow-template.yaml": {
			"activeDeadlineSeconds: 90000",
			"nvidia.com/gpu: '8'",
			"participants must contain exactly one entry",
		},
		"observability/base/prometheus.yaml": {
			"rule_files:",
			"--storage.tsdb.retention.time=48h",
			"mountPath: /etc/prometheus/rules",
		},
		"observability/base/project-signal.rules.yml": {
			"ProjectSignalControllerDown",
			"ProjectSignalRunProgressStale",
			"ProjectSignalGPUMetricsMissing",
			"ProjectSignalGPUUtilizationLow",
			"ProjectSignalGPUTemperatureHigh",
			"ProjectSignalGPUMemoryTemperatureHigh",
			"ProjectSignalGPURowRemapFailure",
			"ProjectSignalGPUUncorrectableRows",
			"ProjectSignalGPUCorrectableRows",
			"ProjectSignalPCIeReplayIncrease",
			"ProjectSignalRemoteWriteFailures",
			"ProjectSignalRemoteWriteStalled",
		},
		"observability/grafana/project-signal-provider-certification.json": {
			"project_signal_certification_campaign_runs",
			"project_signal_fleet_node_certification_status",
			"project_signal_fleet_certification_run_participant_info",
			"project_signal_fleet_certification_run_finished_timestamp_seconds",
			"project_signal_fleet_certification_measurement",
			"DCGM_FI_DEV_GPU_UTIL",
			"DCGM_FI_DEV_GPU_TEMP",
			"DCGM_FI_DEV_MEMORY_TEMP",
			"DCGM_FI_DEV_POWER_USAGE",
			"DCGM_FI_DEV_FB_USED",
			"DCGM_FI_DEV_ROW_REMAP_FAILURE",
			"DCGM_FI_DEV_PCIE_REPLAY_COUNTER",
			"prometheus_remote_storage_samples_total",
			"prometheus_remote_storage_samples_failed_total",
			"prometheus_remote_storage_samples_pending",
			"${DS_PROMETHEUS}",
		},
	}

	for path, values := range required {
		path := path
		values := values
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			for _, value := range values {
				if !strings.Contains(string(content), value) {
					t.Errorf("%s does not contain %q", path, value)
				}
			}
		})
	}
}

func TestProviderCertificationInitCreatesPortableWorkspace(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(t.TempDir(), "project-signal")
	command := exec.Command(
		"bash",
		filepath.Join(
			repoRoot,
			"hack/agent/skills/project-signal-provider-certification/scripts/init.sh",
		),
		target,
	)

	command.Dir = repoRoot
	output, runErr := command.CombinedOutput()
	if runErr != nil {
		t.Fatalf("initialize provider certification workspace: %v\n%s", runErr, output)
	}

	if !strings.Contains(string(output), "ACTION=preflight") {
		t.Fatalf("initializer does not direct operators through read-only preflight:\n%s", output)
	}

	config, err := os.ReadFile(filepath.Join(target, "provider-certification.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(config), "metricsOverlay: metrics-overlay") {
		t.Fatal("generated config does not reference its local metrics overlay")
	}
	if !strings.Contains(string(config), "grafanaDomain: https://replace-with-grafana-domain") {
		t.Fatal("generated config does not require the Grafana domain up front")
	}
	for _, field := range []string{
		"grafanaDatasourceUID:",
		"grafanaDashboardUID:",
		"grafanaDashboardFile:",
		"grafanaDashboardRevision:",
		"grafanaRollbackRevision:",
	} {
		if !strings.Contains(string(config), field) {
			t.Fatalf("generated config does not contain %s", field)
		}
	}
	for _, path := range []string{
		"certification-plan.yaml",
		"gpu-burn-canary.sh",
		"inputs-run.yaml",
		"inputs-smoke.yaml",
		"workflow-template.yaml",
	} {
		if _, err := os.Stat(filepath.Join(target, "certification", path)); err != nil {
			t.Fatalf("generated workspace does not contain %s: %v", path, err)
		}
	}

	kustomization, err := os.ReadFile(filepath.Join(target, "metrics-overlay", "kustomization.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(kustomization), "../metrics-base") {
		t.Fatal("generated metrics overlay does not reference the copied metrics base")
	}

	if _, err := os.Stat(filepath.Join(target, "metrics-base", "kustomization.yaml")); err != nil {
		t.Fatalf("generated workspace does not contain its metrics base: %v", err)
	}
	if _, err := os.Stat(filepath.Join(
		target,
		"grafana",
		"project-signal-provider-certification.json",
	)); err != nil {
		t.Fatalf("generated workspace does not contain its Grafana dashboard: %v", err)
	}

	second := exec.Command(
		"bash",
		filepath.Join(
			repoRoot,
			"hack/agent/skills/project-signal-provider-certification/scripts/init.sh",
		),
		target,
	)

	second.Dir = repoRoot
	if output, runErr := second.CombinedOutput(); runErr == nil {
		t.Fatalf("initializer overwrote an existing workspace:\n%s", output)
	}
}

func TestProviderCertificationRunbookDocumentsCompleteLifecycle(t *testing.T) {
	t.Parallel()

	runbook, err := os.ReadFile("provider-certification-runbook.md")
	if err != nil {
		t.Fatal(err)
	}

	required := []string{
		"spec.context",
		"spec.cluster",
		"spec.environment",
		"spec.sourceCommit",
		"spec.nodeSelector",
		"spec.providerLabel",
		"spec.expectedNodeCount",
		"spec.expectedGPUCount",
		"spec.expectedGPUProductRegex",
		"spec.certification.plan",
		"spec.certification.runInputs",
		"spec.certification.profileName",
		"spec.certification.intentFile",
		"spec.observability.grafanaDomain",
		"spec.observability.grafanaDatasourceUID",
		"spec.observability.grafanaDashboardUID",
		"spec.observability.grafanaDashboardFile",
		"spec.observability.grafanaDashboardRevision",
		"spec.observability.grafanaRollbackRevision",
		"spec.observability.metricsOverlay",
		"spec.execution.ssh",
		"spec.images.controller",
		"spec.images.adapter",
		"ACTION=preflight",
		"ACTION=start",
		"ACTION=run-once",
		"ACTION=resume",
		"ACTION=status",
		"ACTION=report",
		"ACTION=release",
		"ACTION=closeout",
		"ACTION=uninstall",
		"status.isolation: none",
		"remote-write",
		"Grafana",
		"clean-room retry",
	}
	for _, value := range required {
		if !strings.Contains(string(runbook), value) {
			t.Errorf("provider certification runbook does not document %q", value)
		}
	}
}

func TestProviderCertificationCloseoutTargetsOneRunAndPreservesRuntime(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	source := string(script)
	closeoutStart := strings.Index(source, "closeout_run() {")
	if closeoutStart == -1 {
		t.Fatal("closeout function not found")
	}
	closeoutEnd := strings.Index(source[closeoutStart:], "\n}\n")
	if closeoutEnd == -1 {
		t.Fatal("closeout function end not found")
	}
	closeout := source[closeoutStart : closeoutStart+closeoutEnd]

	for _, required := range []string{
		"capture_run_evidence pre-closeout",
		`patch certificationcampaign "${campaign_name}"`,
		`patch certificationrun "${RUN_NAME}"`,
		`'{"spec":{"cancel":true}}'`,
		`'{"spec":{"release":true}}'`,
		`"certificationrun/${RUN_NAME}" --timeout=15m`,
		"capture_run_evidence post-closeout",
		"validate_run_cleanup",
		"write_evidence_manifest",
	} {
		if !strings.Contains(closeout, required) {
			t.Errorf("closeout does not contain %q", required)
		}
	}
	for _, forbidden := range []string{
		"helm uninstall",
		"kube_delete_directory",
		"kube_delete_all_if_registered",
		"clean_node_markers",
	} {
		if strings.Contains(closeout, forbidden) {
			t.Errorf("exact-Run closeout unexpectedly contains %q", forbidden)
		}
	}

	stopCampaign := strings.Index(closeout, `patch certificationcampaign "${campaign_name}"`)
	cancelRun := strings.Index(closeout, `'{"spec":{"cancel":true}}'`)
	if stopCampaign == -1 || cancelRun == -1 || stopCampaign > cancelRun {
		t.Fatal("closeout can cancel a Run before stopping its owning Campaign")
	}
}

func TestProviderCertificationCloseoutCleanupGateIsFailClosed(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	source := string(script)
	for _, required := range []string{
		`Run ${RUN_NAME} did not report Released=True`,
		`Run ${RUN_NAME} participants are not Ready, schedulable, unreserved, and fully allocatable`,
		`Run ${RUN_NAME} still has active Pods`,
		`Run ${RUN_NAME} participants still host active GPU-requesting Pods`,
		`validate_metrics >"${stage_dir}/metrics-validation.txt"`,
		`fail "refusing to overwrite evidence directory: ${EVIDENCE_DIR}"`,
	} {
		if !strings.Contains(source, required) {
			t.Errorf("closeout cleanup gate does not contain %q", required)
		}
	}
}

func TestProviderCertificationCloseoutCleanupGateEvaluatesEvidence(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	evidenceDir := t.TempDir()
	postDir := filepath.Join(evidenceDir, "post-closeout")
	if err := os.Mkdir(postDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtures := map[string]string{
		"run.json": `{
  "metadata":{"name":"run-a","uid":"run-uid"},
  "spec":{"participants":[{"nodeName":"node-a","nodeUID":"node-uid"}]},
  "status":{
    "phase":"Canceled",
    "conditions":[{"type":"Released","status":"True"}]
  }
}`,
		"nodes.json": `{"items":[{
  "metadata":{"name":"node-a","labels":{},"annotations":{}},
  "spec":{"unschedulable":false},
  "status":{
    "capacity":{"nvidia.com/gpu":"8"},
    "allocatable":{"nvidia.com/gpu":"8"},
    "conditions":[{"type":"Ready","status":"True"}]
  }
}]}`,
		"run-pods.json": `{"items":[{
  "metadata":{"name":"completed-run-pod"},
  "status":{"phase":"Succeeded"}
}]}`,
		"cluster-pods.json": `{"items":[{
  "metadata":{"name":"non-gpu-agent"},
  "spec":{
    "nodeName":"node-a",
    "containers":[{"resources":{"requests":{"cpu":"1"}}}]
  },
  "status":{"phase":"Running"}
}]}`,
	}
	for name, content := range fixtures {
		if err := os.WriteFile(filepath.Join(postDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	command := exec.Command(
		"bash",
		"-c",
		`set -euo pipefail
PROJECT_SIGNAL_LIB_ONLY=true source "$1"
EVIDENCE_DIR="$2"
RUN_NAME=run-a
EXPECTED_GPUS=8
validate_metrics() { printf 'healthy\n'; }
validate_run_cleanup`,
		"closeout-cleanup-test",
		script,
		evidenceDir,
	)
	command.Dir = repoRoot
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("validate clean closeout evidence: %v\n%s", err, output)
	}
	verification, err := os.ReadFile(filepath.Join(postDir, "verification.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(verification), `"activeGPURequestingPods": 0`) {
		t.Fatalf("verification summary omits GPU cleanup: %s", verification)
	}

	activeGPU := `{"items":[{
  "metadata":{"name":"residual-gpu-pod"},
  "spec":{
    "nodeName":"node-a",
    "containers":[{
      "resources":{"requests":{"nvidia.com/gpu":"1"}}
    }]
  },
  "status":{"phase":"Running"}
}]}`
	if err := os.WriteFile(
		filepath.Join(postDir, "cluster-pods.json"),
		[]byte(activeGPU),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	command = exec.Command(
		"bash",
		"-c",
		`set -euo pipefail
PROJECT_SIGNAL_LIB_ONLY=true source "$1"
EVIDENCE_DIR="$2"
RUN_NAME=run-a
EXPECTED_GPUS=8
validate_metrics() { printf 'healthy\n'; }
validate_run_cleanup`,
		"closeout-cleanup-test",
		script,
		evidenceDir,
	)
	command.Dir = repoRoot
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatalf("cleanup gate accepted a residual GPU consumer:\n%s", output)
	}
	if !strings.Contains(string(output), "still host active GPU-requesting Pods") {
		t.Fatalf("residual GPU failure is unclear:\n%s", output)
	}
}

func TestProviderCertificationPreflightDiscoversSelectedNodes(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	metricsDir := filepath.Join(tempDir, "metrics")

	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(metricsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(metricsDir, "kustomization.yaml"), []byte(
		"apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	writeExecutable(t, filepath.Join(binDir, "git"), `#!/usr/bin/env bash
exit 0
`)
	writeExecutable(t, filepath.Join(binDir, "kubectl"), `#!/usr/bin/env bash
set -euo pipefail

case "$*" in
  *"config current-context")
    printf 'preflight must not depend on the current context\n' >&2
    exit 42
    ;;
  *" version --request-timeout=15s")
    printf 'ok\n'
    ;;
  *" api-resources --api-group=unbounded-cloud.io -o name")
    if [[ "${MOCK_UNBOUNDED_MISSING:-false}" != "true" ]]; then
      printf 'machines.unbounded-cloud.io\n'
    fi
    ;;
  *" get nodes "*)
    if [[ "${MOCK_NODE_COUNT:-1}" == "0" ]]; then
      printf '{"items":[]}\n'
      exit
    fi
    if [[ "${MOCK_NODE_COUNT:-1}" == "1" ]]; then
      cat <<'EOF'
{"items":[
  {"metadata":{"name":"provider-node-a","labels":{"unbounded-cloud.io/site":"provider-a"}},"spec":{"unschedulable":false},"status":{"conditions":[{"type":"Ready","status":"True"}],"capacity":{"nvidia.com/gpu":"8"},"allocatable":{"nvidia.com/gpu":"8"}}}
]}
EOF
      exit
    fi
    cat <<'EOF'
{"items":[
  {"metadata":{"name":"provider-node-a","labels":{"unbounded-cloud.io/site":"provider-a"}},"spec":{"unschedulable":false},"status":{"conditions":[{"type":"Ready","status":"True"}],"capacity":{"nvidia.com/gpu":"8"},"allocatable":{"nvidia.com/gpu":"8"}}},
  {"metadata":{"name":"provider-node-b","labels":{"unbounded-cloud.io/site":"provider-a"}},"spec":{"unschedulable":false},"status":{"conditions":[{"type":"Ready","status":"True"}],"capacity":{"nvidia.com/gpu":"8"},"allocatable":{"nvidia.com/gpu":"8"}}}
]}
EOF
    ;;
  *" get machines -o json")
    if [[ "${MOCK_MISSING_MACHINE:-false}" == "true" ]]; then
      printf '{"items":[]}\n'
      exit
    fi
    cat <<EOF
{"items":[
  {"metadata":{"name":"provider-machine-a"},"spec":{"kubernetes":{"nodeRef":{"name":"provider-node-a"}}},"status":{"isolation":"${MOCK_ISOLATION_MODE:-none}"}},
  {"metadata":{"name":"provider-machine-b"},"spec":{"kubernetes":{"nodeRef":{"name":"provider-node-b"}}},"status":{"isolation":"${MOCK_ISOLATION_MODE:-none}"}}
]}
EOF
    ;;
  *" get pods -A -o json")
    if [[ "${MOCK_ACTIVE_GPU_WORKLOAD:-false}" == "true" ]]; then
      cat <<'EOF'
{"items":[{"metadata":{"namespace":"serving","name":"busy"},"spec":{"nodeName":"provider-node-a","containers":[{"resources":{"requests":{"nvidia.com/gpu":"8"}}}]},"status":{"phase":"Running"}}]}
EOF
    else
      printf '{"items":[]}\n'
    fi
    ;;
  kustomize*)
    cat <<'EOF'
apiVersion: v1
kind: ConfigMap
metadata:
  name: project-signal-central-prometheus
data:
  prometheus.yml: |
    global:
      external_labels:
        cluster: test-cluster
    scrape_configs:
      - job_name: test
        metric_relabel_configs:
          - target_label: unbounded_cloud_io_site
    remote_write:
      - url: https://metrics.example.invalid
EOF
    ;;
  *)
    printf 'unexpected kubectl invocation: %s\n' "$*" >&2
    exit 1
    ;;
esac
`)

	configPath := filepath.Join(tempDir, "config.yaml")
	dashboardPath := filepath.Join(
		repoRoot,
		"deploy/signal/observability/grafana/project-signal-provider-certification.json",
	)
	dashboard, err := os.ReadFile(dashboardPath)
	if err != nil {
		t.Fatal(err)
	}
	dashboardDigest := sha256.Sum256(dashboard)

	config := fmt.Sprintf(`apiVersion: signal.unbounded-cloud.io/v1alpha1
kind: CertificationDeployment
metadata:
  name: dynamic-provider-test
spec:
  context: test-context
  cluster: test-cluster
  environment: certification
  sourceCommit: %s
  nodeSelector:
    unbounded-cloud.io/site: provider-a
  providerLabel: unbounded-cloud.io/site
  expectedNodeCount: 1
  expectedGPUCount: 8
  expectedGPUProductRegex: "^NVIDIA B200$"
  certification:
    plan: %s
    runInputs: %s
    profileName: dynamic-provider-test
    intentFile: %s
  observability:
    grafanaDomain: https://grafana.example.invalid
    grafanaDatasourceUID: prometheus-test
    grafanaDashboardUID: project-signal-fleet-certification
    grafanaDashboardFile: %s
    grafanaDashboardRevision: sha256:%s
    grafanaRollbackRevision: sha256:%s
    metricsOverlay: %s
  images:
    controller: example.invalid/controller@sha256:%s
    adapter: example.invalid/adapter@sha256:%s
`,
		strings.Repeat("c", 40),
		filepath.Join(repoRoot, "deploy/signal/certification/whole-node-24h/certification-plan.yaml"),
		filepath.Join(repoRoot, "deploy/signal/certification/whole-node-24h/inputs-run.yaml"),
		filepath.Join(tempDir, "intent.json"),
		dashboardPath,
		hex.EncodeToString(dashboardDigest[:]),
		strings.Repeat("d", 64),
		metricsDir,
		strings.Repeat("a", 64),
		strings.Repeat("b", 64),
	)
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	command := exec.Command(script, "preflight", configPath)
	command.Dir = repoRoot

	command.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))

	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("preflight one discovered Node: %v\n%s", err, output)
	}

	if !strings.Contains(string(output), "nodes=1") {
		t.Fatalf("preflight output does not report discovered Nodes:\n%s", output)
	}

	command = exec.Command(script, "preflight", configPath)
	command.Dir = repoRoot
	command.Env = append(
		os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"MOCK_NODE_COUNT=2",
	)

	output, err = command.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight unexpectedly accepted multiple provider Nodes:\n%s", output)
	}

	if !strings.Contains(string(output), "matched 2 provider Nodes; expected exactly 1") {
		t.Fatalf("multiple-node failure is unclear:\n%s", output)
	}

	command = exec.Command(script, "preflight", configPath)
	command.Dir = repoRoot

	command.Env = append(
		os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"MOCK_NODE_COUNT=0",
	)

	output, err = command.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight unexpectedly accepted an empty provider selector:\n%s", output)
	}

	if !strings.Contains(string(output), "matched 0 provider Nodes; expected exactly 1") {
		t.Fatalf("empty-selector failure is unclear:\n%s", output)
	}

	command = exec.Command(script, "preflight", configPath)
	command.Dir = repoRoot

	command.Env = append(
		os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"MOCK_ACTIVE_GPU_WORKLOAD=true",
	)

	output, err = command.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight unexpectedly accepted an active GPU workload:\n%s", output)
	}

	if !strings.Contains(string(output), "provider Nodes have active GPU workloads") {
		t.Fatalf("active GPU workload failure is unclear:\n%s", output)
	}

	command = exec.Command(script, "preflight", configPath)
	command.Dir = repoRoot

	command.Env = append(
		os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"MOCK_ISOLATION_MODE=nspawn",
	)

	output, err = command.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight unexpectedly accepted nspawn isolation:\n%s", output)
	}

	if !strings.Contains(string(output), "status.isolation=none") {
		t.Fatalf("nspawn isolation failure is unclear:\n%s", output)
	}

	command = exec.Command(script, "preflight", configPath)
	command.Dir = repoRoot

	command.Env = append(
		os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"MOCK_MISSING_MACHINE=true",
	)

	output, err = command.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight unexpectedly accepted a Node without a Machine:\n%s", output)
	}

	if !strings.Contains(string(output), "Machine not found") {
		t.Fatalf("missing Machine failure is unclear:\n%s", output)
	}

	command = exec.Command(script, "preflight", configPath)
	command.Dir = repoRoot

	command.Env = append(
		os.Environ(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
		"MOCK_UNBOUNDED_MISSING=true",
	)

	output, err = command.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight unexpectedly accepted a cluster without Unbounded:\n%s", output)
	}

	if !strings.Contains(string(output), "Unbounded must already be active") {
		t.Fatalf("missing-Unbounded failure is unclear:\n%s", output)
	}

	badRevision := strings.Replace(
		config,
		"grafanaDashboardRevision: sha256:"+hex.EncodeToString(dashboardDigest[:]),
		"grafanaDashboardRevision: sha256:"+strings.Repeat("e", 64),
		1,
	)
	if err := os.WriteFile(configPath, []byte(badRevision), 0o600); err != nil {
		t.Fatal(err)
	}
	command = exec.Command(script, "preflight", configPath)
	command.Dir = repoRoot
	command.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
	output, err = command.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight unexpectedly accepted a stale dashboard revision:\n%s", output)
	}
	if !strings.Contains(string(output), "Grafana dashboard revision") {
		t.Fatalf("dashboard revision failure is unclear:\n%s", output)
	}

	badUID := strings.Replace(
		config,
		"grafanaDashboardUID: project-signal-fleet-certification",
		"grafanaDashboardUID: wrong-dashboard",
		1,
	)
	if err := os.WriteFile(configPath, []byte(badUID), 0o600); err != nil {
		t.Fatal(err)
	}
	command = exec.Command(script, "preflight", configPath)
	command.Dir = repoRoot
	command.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"))
	output, err = command.CombinedOutput()
	if err == nil {
		t.Fatalf("preflight unexpectedly accepted a mismatched dashboard UID:\n%s", output)
	}
	if !strings.Contains(string(output), "Grafana dashboard UID") {
		t.Fatalf("dashboard UID failure is unclear:\n%s", output)
	}
}

func TestProviderCertificationCleanupPreservesUnownedNodeMetadata(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	tempDir := t.TempDir()
	nodesPath := filepath.Join(tempDir, "nodes-source.json")
	patchPath := filepath.Join(tempDir, "patch.json")
	if err := os.WriteFile(nodesPath, []byte(`{"items":[{
  "metadata":{
    "name":"provider-node-a",
    "labels":{
      "signal.unbounded-cloud.io/reserved-node-uid":"node-uid",
      "signal.unbounded-cloud.io/keep-label":"keep"
    },
    "annotations":{
      "signal.unbounded-cloud.io/reserved-by":"run-a",
      "signal.unbounded-cloud.io/keep-annotation":"keep"
    }
  },
  "spec":{"unschedulable":true}
}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	command := exec.Command(
		"bash",
		"-c",
		`set -euo pipefail
PROJECT_SIGNAL_LIB_ONLY=true source "$1"
WORK_DIR="$2"
SELECTOR="unbounded-cloud.io/site=provider-a"
NODES_SOURCE="$3"
PATCH_OUTPUT="$4"
kube() {
  if [[ "$1 $2" == "get nodes" ]]; then
    cat "${NODES_SOURCE}"
    return
  fi
  local previous=""
  for argument in "$@"; do
    if [[ "${previous}" == "-p" ]]; then
      printf "%s" "${argument}" >"${PATCH_OUTPUT}"
      return
    fi
    previous="${argument}"
  done
  return 1
}
clean_node_markers`,
		"cleanup-test",
		script,
		tempDir,
		nodesPath,
		patchPath,
	)
	command.Dir = repoRoot
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("clean node markers: %v\n%s", err, output)
	}

	var patch map[string]any
	content, err := os.ReadFile(patchPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(content, &patch); err != nil {
		t.Fatalf("decode cleanup patch: %v\n%s", err, content)
	}

	encoded := string(content)
	for _, value := range []string{
		`"signal.unbounded-cloud.io/reserved-node-uid":null`,
		`"signal.unbounded-cloud.io/reserved-by":null`,
		`"unschedulable":false`,
	} {
		if !strings.Contains(encoded, value) {
			t.Errorf("cleanup patch does not contain %s: %s", value, encoded)
		}
	}
	for _, value := range []string{"keep-label", "keep-annotation"} {
		if strings.Contains(encoded, value) {
			t.Errorf("cleanup patch modifies unowned metadata %q: %s", value, encoded)
		}
	}
}

func TestProviderCertificationUsesSingleNativeAdmission(t *testing.T) {
	t.Parallel()

	source, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	text := string(source)
	if !strings.Contains(text, `"signal.unbounded-cloud.io/certification-request":$profile`) ||
		!strings.Contains(text, `"signal.unbounded-cloud.io/operator-intent":$intent`) {
		t.Fatal("run-once does not atomically request native Profile admission with its persisted intent")
	}
	if !strings.Contains(text, "ensure_run_once_intent") ||
		!strings.Contains(text, "discover_intent_run") {
		t.Fatal("run-once does not persist and resolve its exact admission intent")
	}
	if strings.Contains(text, "run_mode smoke\n      run_mode full") {
		t.Fatal("start still launches separate smoke and full Runs")
	}
	if !strings.Contains(text, "elif $phase == \"Failed\" then \"Fail\"") ||
		!strings.Contains(text, `else "Inconclusive"`) {
		t.Fatal("terminal report does not fail closed for missing or non-passing evidence")
	}
}

func TestProviderCertificationUsesConfiguredCertificationPlan(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	source := string(script)
	if strings.Contains(source, `readonly plan="${repo_root}`) {
		t.Fatal("provider lifecycle still hardcodes the repository certification plan")
	}
	if strings.Count(source, `--filename "${PLAN}"`) < 2 {
		t.Fatal("catalog and run rendering do not both use the configured CertificationPlan")
	}
	if !strings.Contains(source, `for test_name in "${TEST_NAMES[@]}"`) {
		t.Fatal("provider lifecycle does not approve every Test in the configured plan")
	}
	if !strings.Contains(source, `inputs="${RUN_INPUTS}"`) {
		t.Fatal("provider lifecycle does not use the configured run inputs")
	}
	if !strings.Contains(source, `INTENT_FILE="$(resolve_config_path "${INTENT_FILE}")"`) {
		t.Fatal("provider lifecycle does not persist intent in the operator workspace")
	}
	if !strings.Contains(source, `run-once | resume)`) ||
		!strings.Contains(source, "request_run_once") {
		t.Fatal("provider lifecycle does not expose idempotent run-once and resume actions")
	}
}

func TestProviderCertificationReportFailsClosedWithoutEvidence(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	work := t.TempDir()
	intent := filepath.Join(work, "intent.json")
	run := filepath.Join(work, "run.json")
	if err := os.WriteFile(intent, []byte(`{
  "intentID":"run-once-aaaaaaaaaaaaaaaaaaaaaaaa",
	  "namespace":"project-signal",
  "profile":{"name":"profile","uid":"profile-uid"},
  "suite":{"name":"suite","uid":"suite-uid"},
  "participant":{"nodeName":"worker","nodeUID":"node-uid"},
  "runName":"run-a",
  "runUID":"run-uid"
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run, []byte(`{
  "metadata":{"name":"run-a","uid":"run-uid","annotations":{"signal.unbounded-cloud.io/operator-intent":"run-once-aaaaaaaaaaaaaaaaaaaaaaaa"}},
  "spec":{"profile":{"name":"profile","uid":"profile-uid"},"suite":{"name":"suite","uid":"suite-uid"},"participants":[{"nodeName":"worker","nodeUID":"node-uid"}]},
  "status":{"phase":"Succeeded","checks":[{"verdict":"Passed"}],"evidence":{}}
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	command := exec.Command(
		"bash",
		"-c",
		`set -euo pipefail
PROJECT_SIGNAL_LIB_ONLY=true source "$1"
INTENT_FILE="$2"
RUN_JSON="$3"
preflight_config() { :; }
validate_intent_config() { :; }
kube() { cat "${RUN_JSON}"; }
report_run_once`,
		"report-test",
		script,
		intent,
		run,
	)
	command.Dir = repoRoot
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatal("report accepted a Succeeded Run with missing evidence")
	}
	if !strings.Contains(string(output), `"verdict": "Inconclusive"`) {
		t.Fatalf("report did not classify missing evidence as Inconclusive:\n%s", output)
	}

	if err := os.WriteFile(run, []byte(`{
  "metadata":{"name":"run-a","uid":"run-uid","annotations":{"signal.unbounded-cloud.io/operator-intent":"run-once-aaaaaaaaaaaaaaaaaaaaaaaa"}},
  "spec":{"profile":{"name":"profile","uid":"profile-uid"},"suite":{"name":"suite","uid":"suite-uid"},"participants":[{"nodeName":"worker","nodeUID":"node-uid"}]},
  "status":{
    "phase":"Succeeded",
    "checks":[{"verdict":"Passed"}],
    "evidence":{"digest":"sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","identity":{"planDigest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	command = exec.Command(
		"bash",
		"-c",
		`set -euo pipefail
PROJECT_SIGNAL_LIB_ONLY=true source "$1"
INTENT_FILE="$2"
RUN_JSON="$3"
preflight_config() { :; }
validate_intent_config() { :; }
kube() { cat "${RUN_JSON}"; }
report_run_once`,
		"report-test",
		script,
		intent,
		run,
	)
	command.Dir = repoRoot
	output, err = command.CombinedOutput()
	if err != nil {
		t.Fatalf("report rejected complete passing evidence: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), `"verdict": "Pass"`) {
		t.Fatalf("report did not classify complete evidence as Pass:\n%s", output)
	}
}

func TestProviderCertificationResolvesUncertainAdmissionByIntent(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	work := t.TempDir()
	intent := filepath.Join(work, "intent.json")
	runs := filepath.Join(work, "runs.json")
	if err := os.WriteFile(intent, []byte(`{
  "intentID":"run-once-aaaaaaaaaaaaaaaaaaaaaaaa",
	  "namespace":"project-signal",
  "profile":{"name":"profile","uid":"profile-uid"},
  "suite":{"name":"suite","uid":"suite-uid"},
  "participant":{"nodeUID":"node-uid"},
  "runName":"",
  "runUID":""
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run := `{"metadata":{"name":"run-a","uid":"run-uid","annotations":{"signal.unbounded-cloud.io/operator-intent":"run-once-aaaaaaaaaaaaaaaaaaaaaaaa"}},"spec":{"profile":{"name":"profile","uid":"profile-uid"},"suite":{"name":"suite","uid":"suite-uid"},"participants":[{"nodeUID":"node-uid"}]}}`
	if err := os.WriteFile(runs, []byte(`{"items":[`+run+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	command := exec.Command(
		"bash",
		"-c",
		`set -euo pipefail
PROJECT_SIGNAL_LIB_ONLY=true source "$1"
INTENT_FILE="$2"
RUNS_JSON="$3"
PROFILE_NAME=profile
SUITE_NAME=suite
kube() { cat "${RUNS_JSON}"; }
discover_intent_run >/dev/null
[[ "$(jq -r .runName "${INTENT_FILE}")" == run-a ]]`,
		"intent-test",
		script,
		intent,
		runs,
	)
	command.Dir = repoRoot
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("resolve uncertain admission: %v\n%s", err, output)
	}

	if err := os.WriteFile(intent, []byte(`{
  "intentID":"run-once-aaaaaaaaaaaaaaaaaaaaaaaa",
	  "namespace":"project-signal",
  "profile":{"name":"profile","uid":"profile-uid"},
  "suite":{"name":"suite","uid":"suite-uid"},
  "participant":{"nodeUID":"node-uid"},
  "runName":"",
  "runUID":""
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runs, []byte(`{"items":[`+run+`,`+strings.Replace(run, "run-a", "run-b", 1)+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	command = exec.Command(
		"bash",
		"-c",
		`set -euo pipefail
PROJECT_SIGNAL_LIB_ONLY=true source "$1"
INTENT_FILE="$2"
RUNS_JSON="$3"
PROFILE_NAME=profile
SUITE_NAME=suite
kube() { cat "${RUNS_JSON}"; }
discover_intent_run`,
		"intent-test",
		script,
		intent,
		runs,
	)
	command.Dir = repoRoot
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatalf("ambiguous intent unexpectedly resolved:\n%s", output)
	}
}

func TestProviderCertificationIntentLockSerializesAndRecovers(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	work := t.TempDir()
	intent := filepath.Join(work, "intent.json")
	acquired := filepath.Join(work, "acquired")
	command := exec.Command(
		"bash",
		"-c",
		`set -euo pipefail
script="$1"
intent="$2"
acquired="$3"
(
  PROJECT_SIGNAL_LIB_ONLY=true source "${script}"
  INTENT_FILE="${intent}"
  acquire_intent_lock
  : >"${acquired}"
  while :; do :; done
) &
holder=$!
for _ in {1..100}; do [[ -f "${acquired}" ]] && break; sleep 0.05; done
[[ -f "${acquired}" ]]
if (
  PROJECT_SIGNAL_LIB_ONLY=true source "${script}"
  INTENT_FILE="${intent}"
  acquire_intent_lock
); then
  exit 1
fi
kill -9 "${holder}"
wait "${holder}" 2>/dev/null || true
for _ in {1..100}; do
  if (
    PROJECT_SIGNAL_LIB_ONLY=true source "${script}"
    INTENT_FILE="${intent}"
    acquire_intent_lock
    release_intent_lock
  ); then
    exit 0
  fi
  sleep 0.05
done
exit 1`,
		"lock-test",
		script,
		intent,
		acquired,
	)
	command.Dir = repoRoot
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("intent lock concurrency/crash recovery: %v\n%s", err, output)
	}
}

func TestProviderCertificationSignalExitsWithoutAdmission(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	work := t.TempDir()
	intent := filepath.Join(work, "intent.json")
	started := filepath.Join(work, "started")
	admitted := filepath.Join(work, "admitted")
	command := exec.Command(
		"bash",
		"-c",
		`set -euo pipefail
script="$1"
intent="$2"
started="$3"
admitted="$4"
(
  PROJECT_SIGNAL_LIB_ONLY=true source "${script}"
  INTENT_FILE="${intent}"
  request_run_once_locked() {
    : >"${started}"
    while :; do :; done
    : >"${admitted}"
  }
  request_run_once
) &
operator=$!
for _ in {1..100}; do [[ -f "${started}" ]] && break; sleep 0.05; done
[[ -f "${started}" ]]
kill -TERM "${operator}"
set +e
wait "${operator}"
status=$?
set -e
[[ "${status}" == "143" ]]
[[ ! -e "${admitted}" ]]
PROJECT_SIGNAL_LIB_ONLY=true source "${script}"
INTENT_FILE="${intent}"
acquire_intent_lock
release_intent_lock`,
		"signal-test",
		script,
		intent,
		started,
		admitted,
	)
	command.Dir = repoRoot
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("signal cleanup and exit: %v\n%s", err, output)
	}
}

func TestProviderCertificationReleaseRejectsRecreatedRunName(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	work := t.TempDir()
	intent := filepath.Join(work, "intent.json")
	run := filepath.Join(work, "run.json")
	patchMarker := filepath.Join(work, "patched")
	if err := os.WriteFile(intent, []byte(`{
  "intentID":"run-once-aaaaaaaaaaaaaaaaaaaaaaaa",
	  "namespace":"project-signal",
  "profile":{"name":"profile","uid":"profile-uid"},
  "suite":{"name":"suite","uid":"suite-uid"},
  "participant":{"nodeName":"worker","nodeUID":"node-uid"},
  "runName":"run-a",
  "runUID":"original-run-uid"
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run, []byte(`{
  "metadata":{"name":"run-a","uid":"foreign-run-uid","annotations":{"signal.unbounded-cloud.io/operator-intent":"run-once-aaaaaaaaaaaaaaaaaaaaaaaa"}},
  "spec":{"profile":{"name":"profile","uid":"profile-uid"},"suite":{"name":"suite","uid":"suite-uid"},"participants":[{"nodeName":"worker","nodeUID":"node-uid"}]},
  "status":{"phase":"Succeeded"}
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(
		"bash",
		"-c",
		`set -euo pipefail
PROJECT_SIGNAL_LIB_ONLY=true source "$1"
INTENT_FILE="$2"
RUN_JSON="$3"
PATCH_MARKER="$4"
preflight_config() { :; }
validate_intent_config() { :; }
kube() {
  if [[ "$*" == *" patch certificationrun "* ]]; then
    : >"${PATCH_MARKER}"
  else
    cat "${RUN_JSON}"
  fi
}
release_run_once`,
		"release-test",
		script,
		intent,
		run,
		patchMarker,
	)
	command.Dir = repoRoot
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatalf("release mutated a recreated Run:\n%s", output)
	}
	if _, err := os.Stat(patchMarker); !os.IsNotExist(err) {
		t.Fatal("release issued a patch before validating the persisted Run UID")
	}
}

func TestProviderCertificationRunLocationFailsClosed(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	work := t.TempDir()
	intent := filepath.Join(work, "intent.json")
	kubeMarker := filepath.Join(work, "kube-called")
	writeIntent := func(context, namespace string) {
		t.Helper()
		content := fmt.Sprintf(`{
  "context":%q,
  "installation":"installation-a",
  "namespace":%q,
  "intentID":"run-once-aaaaaaaaaaaaaaaaaaaaaaaa",
  "profile":{"name":"profile","uid":"profile-uid"},
  "suite":{"name":"suite","uid":"suite-uid"},
  "participant":{"nodeName":"worker","nodeUID":"node-uid"},
  "components":{"sourceCommit":"%s","controllerImage":"controller@sha256:%s","adapterImage":"adapter@sha256:%s"},
  "runName":"run-a",
  "runUID":"run-uid"
}`, context, namespace, strings.Repeat("a", 40), strings.Repeat("b", 64), strings.Repeat("c", 64))
		if err := os.WriteFile(intent, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	command := func() ([]byte, error) {
		cmd := exec.Command(
			"bash",
			"-c",
			`set -euo pipefail
PROJECT_SIGNAL_LIB_ONLY=true source "$1"
INTENT_FILE="$2"
KUBE_MARKER="$3"
CONTEXT=context-a
INSTALLATION=installation-a
PROFILE_NAME=profile
SUITE_NAME=suite
SOURCE_COMMIT=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
config_value() {
  case "$1" in
    .spec.images.controller) printf 'controller@sha256:%064d\n' 0 | tr 0 b ;;
    .spec.images.adapter) printf 'adapter@sha256:%064d\n' 0 | tr 0 c ;;
  esac
}
kube() {
  : >"${KUBE_MARKER}"
  printf 'Error from server (NotFound): certificationruns.signal.unbounded-cloud.io "run-a" not found\n' >&2
  return 1
}
validated_intent_run_json`,
			"namespace-test",
			script,
			intent,
			kubeMarker,
		)
		cmd.Dir = repoRoot
		return cmd.CombinedOutput()
	}

	writeIntent("foreign-context", "project-signal")
	output, err := command()
	if err == nil {
		t.Fatal("wrong persisted context was accepted")
	}
	if !strings.Contains(string(output), "persisted intent does not belong to this target context") {
		t.Fatalf("wrong context failure was unclear:\n%s", output)
	}
	if _, err := os.Stat(kubeMarker); !os.IsNotExist(err) {
		t.Fatal("wrong context reached the Kubernetes API")
	}

	writeIntent("context-a", "default")
	output, err = command()
	if err == nil {
		t.Fatal("wrong persisted namespace was accepted")
	}
	if !strings.Contains(string(output), "namespace default does not match configured namespace project-signal") {
		t.Fatalf("wrong namespace failure omitted the precise location:\n%s", output)
	}
	if _, err := os.Stat(kubeMarker); !os.IsNotExist(err) {
		t.Fatal("wrong namespace reached the Kubernetes API")
	}

	writeIntent("context-a", "project-signal")
	output, err = command()
	if err == nil {
		t.Fatal("missing persisted Run was treated as safe")
	}
	if !strings.Contains(string(output), "cannot read persisted Run at project-signal/run-a; ownership remains locked") {
		t.Fatalf("NotFound failure omitted the persisted Run location:\n%s", output)
	}
}

func TestProviderCertificationVerifiesControllerSourceCommit(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	source, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(
		string(source),
		"install_signal_runtime\n  verify_controller_source_commit\n  install_execution_authority",
	) {
		t.Fatal("install does not verify controller provenance before creating execution authority")
	}

	expected := strings.Repeat("a", 40)

	command := exec.Command(
		"bash",
		"-c",
		`PROJECT_SIGNAL_LIB_ONLY=true source "$1"; verify_controller_source_commit_value "$2" "$3"`,
		"provider-provenance-test",
		script,
		expected,
		`dev-aaaaaaaaaaaa (commit: `+expected+`, built: 2026-11-19T23:18:09Z)`,
	)
	command.Dir = repoRoot
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("verify matching controller source commit: %v\n%s", err, output)
	}

	command = exec.Command(
		"bash",
		"-c",
		`PROJECT_SIGNAL_LIB_ONLY=true source "$1"; verify_controller_source_commit_value "$2" "$3"`,
		"provider-provenance-test",
		script,
		expected,
		`dev-bbbbbbbbbbbb (commit: `+strings.Repeat("b", 40)+`, built: 2026-11-19T23:18:09Z)`,
	)
	command.Dir = repoRoot
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatalf("source commit mismatch was accepted:\n%s", output)
	}
	if !strings.Contains(string(output), "does not match spec.sourceCommit") {
		t.Fatalf("source commit mismatch does not explain the authoritative values:\n%s", output)
	}

	command = exec.Command(
		"bash",
		"-c",
		`PROJECT_SIGNAL_LIB_ONLY=true source "$1"; verify_controller_source_commit_value "$2" "$3"`,
		"provider-provenance-test",
		script,
		expected,
		"dev-without-provenance",
	)
	command.Dir = repoRoot
	output, err = command.CombinedOutput()
	if err == nil {
		t.Fatalf("controller version without an exact commit was accepted:\n%s", output)
	}
	if !strings.Contains(string(output), "did not report an exact source commit") {
		t.Fatalf("missing controller source commit failure is unclear:\n%s", output)
	}
}

func TestProviderCertificationBindingsUseConfiguredContext(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	bindingsStart := strings.Index(string(script), "go run ./cmd/kubectl-unbounded signal bindings")
	if bindingsStart == -1 {
		t.Fatal("Signal bindings invocation not found")
	}

	bindingsEnd := strings.Index(string(script)[bindingsStart:], `--filename "${PLAN}"`)
	if bindingsEnd == -1 {
		t.Fatal("Signal bindings filename argument not found")
	}

	invocation := string(script)[bindingsStart : bindingsStart+bindingsEnd]
	if !strings.Contains(invocation, `--context "${CONTEXT}"`) {
		t.Fatal("Signal bindings can silently use the kubeconfig current context")
	}
}

func TestProviderCertificationAllowsIntentionalRemoteWriteFiltering(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(script), "prometheus_remote_storage_samples_dropped_total") {
		t.Fatal("remote-write validation rejects samples intentionally filtered by write relabeling")
	}

	if !strings.Contains(string(script), "prometheus_remote_storage_samples_failed_total") {
		t.Fatal("remote-write validation no longer checks non-recoverable failures")
	}
}

func TestProviderCertificationMetricsRequireInstallation(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "kubectl"), `#!/usr/bin/env bash
exit 1
`)

	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	command := exec.Command(
		"bash",
		"-c",
		`source "$1"; CONTEXT=test-context; REMOTE_HOST=""; WORK_DIR="$2"; validate_metrics`,
		"bash",
		script,
		t.TempDir(),
	)
	command.Dir = repoRoot
	command.Env = append(
		os.Environ(),
		"PROJECT_SIGNAL_LIB_ONLY=true",
		"PATH="+binDir+":"+os.Getenv("PATH"),
	)

	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatalf("metrics validation unexpectedly accepted a missing installation:\n%s", output)
	}

	if !strings.Contains(string(output), "run ACTION=install or ACTION=start first") {
		t.Fatalf("missing-installation failure is unclear:\n%s", output)
	}
}

func TestProviderCertificationMetricsCleanUpFailedPortForward(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	tempDir := t.TempDir()
	binDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}

	pidFile := filepath.Join(tempDir, "port-forward.pid")
	writeExecutable(t, filepath.Join(binDir, "kubectl"), `#!/usr/bin/env bash
set -euo pipefail

case "$*" in
  *" get namespace project-signal"|*" get service project-signal-central-prometheus")
    exit 0
    ;;
  *" port-forward service/project-signal-central-prometheus 19090:9090")
    printf '%s\n' "$$" >"${MOCK_PID_FILE}"
    sleep 300
    ;;
  *)
    printf 'unexpected kubectl invocation: %s\n' "$*" >&2
    exit 1
    ;;
esac
`)
	writeExecutable(t, filepath.Join(binDir, "curl"), `#!/usr/bin/env bash
exit 1
`)
	writeExecutable(t, filepath.Join(binDir, "seq"), `#!/usr/bin/env bash
printf '1\n'
`)

	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	command := exec.Command(
		"bash",
		"-c",
		`source "$1"; CONTEXT=test-context; REMOTE_HOST=""; WORK_DIR="$2"; validate_metrics`,
		"bash",
		script,
		tempDir,
	)
	command.Dir = repoRoot
	command.Env = append(
		os.Environ(),
		"PROJECT_SIGNAL_LIB_ONLY=true",
		"MOCK_PID_FILE="+pidFile,
		"PATH="+binDir+":"+os.Getenv("PATH"),
	)

	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatalf("metrics validation unexpectedly succeeded:\n%s", output)
	}

	pidBytes, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("read port-forward PID: %v\n%s", readErr, output)
	}

	pid := strings.TrimSpace(string(pidBytes))
	if pid == "" {
		t.Fatalf("mock port-forward did not record its PID:\n%s", output)
	}

	if processErr := exec.Command("kill", "-0", pid).Run(); processErr == nil {
		_ = exec.Command("kill", pid).Run()
		t.Fatalf("failed metrics validation leaked port-forward process %s", pid)
	}
}

func TestProviderCertificationStatusDoesNotRequireCleanSource(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	source := string(script)
	statusStart := strings.Index(source, "status() {")
	if statusStart == -1 {
		t.Fatal("status function not found")
	}

	statusEnd := strings.Index(source[statusStart:], "\n}\n")
	if statusEnd == -1 {
		t.Fatal("status function end not found")
	}

	status := source[statusStart : statusStart+statusEnd]
	if !strings.Contains(status, "preflight_config") {
		t.Fatal("status no longer validates its deployment configuration")
	}

	if strings.Contains(status, "verify_certification_source") {
		t.Fatal("read-only status requires a clean certification source checkout")
	}

	preflightStart := strings.Index(source, "preflight() {")
	if preflightStart == -1 {
		t.Fatal("preflight function not found")
	}

	preflightEnd := strings.Index(source[preflightStart:], "\n}\n")
	if preflightEnd == -1 {
		t.Fatal("preflight function end not found")
	}

	preflight := source[preflightStart : preflightStart+preflightEnd]
	if !strings.Contains(preflight, "verify_certification_source") {
		t.Fatal("mutating certification lifecycle no longer verifies clean source")
	}
}

func TestProviderCertificationHidesGenericArgoNotes(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	if count := strings.Count(string(script), "--hide-notes"); count != 2 {
		t.Fatalf("expected local and remote Argo installs to hide generic chart notes, found %d", count)
	}
}

func TestProviderCertificationUninstallStopsCampaignsBeforeRuns(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	source := string(script)
	uninstallStart := strings.Index(source, "uninstall_all() {")
	if uninstallStart == -1 {
		t.Fatal("uninstall function not found")
	}

	uninstallEnd := strings.Index(source[uninstallStart:], "\n}\n")
	if uninstallEnd == -1 {
		t.Fatal("uninstall function end not found")
	}

	uninstall := source[uninstallStart : uninstallStart+uninstallEnd]
	deleteCampaigns := strings.Index(
		uninstall,
		`kube_delete_all_if_registered certificationcampaigns "${namespace}"`,
	)
	cancelRuns := strings.Index(uninstall, "cancel_and_release_runs")
	if deleteCampaigns == -1 || cancelRuns == -1 {
		t.Fatal("uninstall campaign or Run cleanup step not found")
	}

	if deleteCampaigns > cancelRuns {
		t.Fatal("uninstall can let an active Campaign replace a canceled Run")
	}

	uninstallArgo := strings.Index(uninstall, "helm uninstall project-signal-argo")
	deleteMetrics := strings.Index(uninstall, `kube_delete_file "${WORK_DIR}/metrics-overlay.yaml"`)
	deleteRuntime := strings.Index(uninstall, `kube_delete_directory "${RENDERED_DIR}"`)
	if uninstallArgo == -1 || deleteMetrics == -1 || deleteRuntime == -1 {
		t.Fatal("uninstall Argo, metrics, or runtime cleanup step not found")
	}

	if uninstallArgo > deleteMetrics || uninstallArgo > deleteRuntime {
		t.Fatal("uninstall deletes Helm release metadata before uninstalling Argo")
	}
}

func TestProviderCertificationUninstallToleratesMissingSignalCRDs(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	source := string(script)
	for _, resource := range []string{
		"certificationcampaignpolicies",
		"certificationcampaigns",
		"certificationprofiles",
		"certificationsuites",
		"certificationtests",
		"certificationpolicies",
	} {
		if !strings.Contains(source, "kube_delete_all_if_registered "+resource) {
			t.Fatalf("uninstall deletes %s without checking that its CRD is registered", resource)
		}
	}
	if strings.Contains(source, `kube_delete_file "${manifest}"`) {
		t.Fatal("uninstall retries generated manifests that may reference removed CRDs")
	}

	helperStart := strings.Index(source, "kube_delete_all_if_registered() {")
	if helperStart == -1 {
		t.Fatal("registered-resource deletion helper not found")
	}

	helperEnd := strings.Index(source[helperStart:], "\n}\n")
	if helperEnd == -1 {
		t.Fatal("registered-resource deletion helper end not found")
	}

	helper := source[helperStart : helperStart+helperEnd]
	if !strings.Contains(helper, `kube_has_resource "${resource}" || return 0`) {
		t.Fatal("registered-resource deletion helper does not tolerate a missing CRD")
	}
}

func TestProviderCertificationRegisteredResourceDeletion(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}

	script := filepath.Join(
		repoRoot,
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	)
	for _, test := range []struct {
		name        string
		mode        string
		wantDelete  bool
		wantFailure string
	}{
		{
			name:       "registered",
			mode:       "registered",
			wantDelete: true,
		},
		{
			name: "missing",
			mode: "missing",
		},
		{
			name:        "discovery failure",
			mode:        "failure",
			wantFailure: "could not discover registered Project Signal resources",
		},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			tempDir := t.TempDir()
			binDir := filepath.Join(tempDir, "bin")
			if err := os.MkdirAll(binDir, 0o700); err != nil {
				t.Fatal(err)
			}

			logPath := filepath.Join(tempDir, "kubectl.log")
			writeExecutable(t, filepath.Join(binDir, "kubectl"), `#!/usr/bin/env bash
set -euo pipefail

case "$*" in
  *" api-resources --api-group=signal.unbounded-cloud.io -o name")
    case "${MOCK_MODE}" in
      registered)
        printf 'certificationcampaigns.signal.unbounded-cloud.io\n'
        ;;
      missing)
        ;;
      failure)
        exit 1
        ;;
    esac
    ;;
  *" delete certificationcampaigns --all --ignore-not-found")
    printf 'delete\n' >>"${MOCK_LOG}"
    ;;
  *)
    printf 'unexpected kubectl invocation: %s\n' "$*" >&2
    exit 1
    ;;
esac
`)

			command := exec.Command(
				"bash",
				"-c",
				`source "$1"; CONTEXT=test-context; REMOTE_HOST=""; kube_delete_all_if_registered certificationcampaigns`,
				"bash",
				script,
			)
			command.Dir = repoRoot
			command.Env = append(
				os.Environ(),
				"PROJECT_SIGNAL_LIB_ONLY=true",
				"MOCK_LOG="+logPath,
				"MOCK_MODE="+test.mode,
				"PATH="+binDir+":"+os.Getenv("PATH"),
			)

			output, err := command.CombinedOutput()
			if test.wantFailure != "" {
				if err == nil {
					t.Fatalf("resource discovery unexpectedly succeeded:\n%s", output)
				}
				if !strings.Contains(string(output), test.wantFailure) {
					t.Fatalf("resource discovery failure is unclear:\n%s", output)
				}
				return
			}
			if err != nil {
				t.Fatalf("registered-resource deletion failed: %v\n%s", err, output)
			}

			log, readErr := os.ReadFile(logPath)
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				t.Fatal(readErr)
			}
			deleted := strings.Contains(string(log), "delete")
			if deleted != test.wantDelete {
				t.Fatalf("delete called = %t, want %t", deleted, test.wantDelete)
			}
		})
	}
}

func TestProviderCertificationAuthorityUsesImageSourceCommit(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	authorityStart := strings.Index(string(script), `if [[ "${phase}" == "authority" ]]`)
	if authorityStart == -1 {
		t.Fatal("authority render phase not found")
	}

	authorityEnd := strings.Index(string(script)[authorityStart:], `elif [[ "${phase}"`)
	if authorityEnd == -1 {
		t.Fatal("authority render phase end not found")
	}

	authority := string(script)[authorityStart : authorityStart+authorityEnd]
	if !strings.Contains(authority, `source_commit="${SOURCE_COMMIT}"`) {
		t.Fatal("execution authority does not use the source commit embedded in the images")
	}

	if strings.Contains(authority, "git -C") {
		t.Fatal("execution authority incorrectly uses the lifecycle checkout commit")
	}
}

func TestProviderCertificationApprovalUsesImageSourceCommit(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	approvalStart := strings.Index(string(script), "approve_test_manifest()")
	if approvalStart == -1 {
		t.Fatal("Test approval function not found")
	}

	approvalEnd := strings.Index(string(script)[approvalStart:], "\n}\n")
	if approvalEnd == -1 {
		t.Fatal("Test approval function end not found")
	}

	approval := string(script)[approvalStart : approvalStart+approvalEnd]
	if !strings.Contains(approval, `source_commit="${SOURCE_COMMIT}"`) {
		t.Fatal("Test approval does not use the source commit embedded in the images")
	}

	if strings.Contains(approval, "rev-parse HEAD") {
		t.Fatal("Test approval incorrectly uses the lifecycle checkout commit")
	}
}

func TestProviderCertificationResetsOnlyEmptyExpiredSmokeCampaigns(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	source := string(script)
	if !strings.Contains(source, `.status.phase == "Completed"`) {
		t.Fatal("smoke retry does not require the prior campaign to be completed")
	}

	for _, field := range []string{
		".status.succeededRuns",
		".status.failedRuns",
		".status.inconclusiveRuns",
		".status.canceledRuns",
	} {
		if !strings.Contains(source, field) {
			t.Fatalf("smoke retry does not guard %s", field)
		}
	}

	if !strings.Contains(source, "reset empty smoke campaigns whose admission window expired") {
		t.Fatal("empty expired smoke campaign reset is missing")
	}
}

func TestProviderCertificationAppliesCompiledPackageToSignalNamespace(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"..",
		"..",
		"hack/agent/skills/project-signal-provider-certification/scripts/project-signal-certification.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(script), `kube_apply_file "${package}" "${namespace}"`) {
		t.Fatal("compiled certification package is not applied to the Signal namespace")
	}
}

func TestWholeNodeBurnProducesQualificationFingerprint(t *testing.T) {
	t.Parallel()

	script, err := os.ReadFile(filepath.Join(
		"certification/whole-node-24h/gpu-burn-canary.sh",
	))
	if err != nil {
		t.Fatal(err)
	}

	source := string(script)
	for _, required := range []string{
		"--query-gpu=driver_version",
		"gpuInventoryDigest",
		"visibleDevices",
		"coveredDevices",
		"/results/qualification.json",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("qualification fingerprint is missing %q", required)
		}
	}
}

func TestWholeNodeBurnCommandsInvokeScriptsOnSeparateLines(t *testing.T) {
	t.Parallel()

	manifest, err := os.ReadFile(filepath.Join(
		"certification/whole-node-24h/workflow-template.yaml",
	))
	if err != nil {
		t.Fatal(err)
	}

	objects := decodeCertificationBundle(t, manifest)
	if len(objects) != 1 {
		t.Fatalf("got %d workflow objects, want 1", len(objects))
	}

	templates, found, err := unstructured.NestedSlice(objects[0].Object, "spec", "templates")
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("workflow templates are missing")
	}

	wantComponents := map[string]string{
		"main":              "gpu-burn",
		"cpu-stress":        "cpu-stress",
		"memory-integrity":  "memory-integrity",
		"storage-integrity": "storage-integrity",
	}
	checked := 0

	for _, templateValue := range templates {
		template, ok := templateValue.(map[string]any)
		if !ok {
			continue
		}

		containers, found, err := unstructured.NestedSlice(template, "containerSet", "containers")
		if err != nil {
			t.Fatal(err)
		}

		if !found {
			continue
		}

		for _, containerValue := range containers {
			container, ok := containerValue.(map[string]any)
			if !ok {
				t.Fatal("workflow container has an invalid shape")
			}

			name, _, _ := unstructured.NestedString(container, "name")

			component, ok := wantComponents[name]
			if !ok {
				continue
			}

			args, found, err := unstructured.NestedStringSlice(container, "args")
			if err != nil {
				t.Fatal(err)
			}

			if !found || len(args) != 1 {
				t.Fatalf("container %q has invalid shell arguments", name)
			}

			want := ". /scripts/parameters.env\n/scripts/gpu-burn-canary.sh " + component
			if !strings.Contains(args[0], want) {
				t.Fatalf("container %q does not invoke its script on a separate line", name)
			}

			checked++
		}
	}

	if checked != len(wantComponents) {
		t.Fatalf("checked %d burn containers, want %d", checked, len(wantComponents))
	}
}

func TestWholeNodeBurnOutputsDoNotOverlapSharedVolume(t *testing.T) {
	t.Parallel()

	manifest, err := os.ReadFile(filepath.Join(
		"certification/whole-node-24h/workflow-template.yaml",
	))
	if err != nil {
		t.Fatal(err)
	}

	objects := decodeCertificationBundle(t, manifest)
	if len(objects) != 1 {
		t.Fatalf("got %d workflow objects, want 1", len(objects))
	}

	templates, found, err := unstructured.NestedSlice(objects[0].Object, "spec", "templates")
	if err != nil {
		t.Fatal(err)
	}

	if !found {
		t.Fatal("workflow templates are missing")
	}

	wantPaths := map[string]string{
		"verdict":       "/tmp/project-signal-output/verdict",
		"reason":        "/tmp/project-signal-output/reason",
		"exit-code":     "/tmp/project-signal-output/gpu-burn-exit-code",
		"qualification": "/tmp/project-signal-output/qualification.json",
	}
	checked := 0

	for _, templateValue := range templates {
		template, ok := templateValue.(map[string]any)
		if !ok {
			continue
		}

		name, _, _ := unstructured.NestedString(template, "name")
		if name != "burn" {
			continue
		}

		parameters, found, err := unstructured.NestedSlice(template, "outputs", "parameters")
		if err != nil {
			t.Fatal(err)
		}

		if !found {
			t.Fatal("burn output parameters are missing")
		}

		for _, parameterValue := range parameters {
			parameter, ok := parameterValue.(map[string]any)
			if !ok {
				t.Fatal("burn output parameter has an invalid shape")
			}

			parameterName, _, _ := unstructured.NestedString(parameter, "name")

			wantPath, ok := wantPaths[parameterName]
			if !ok {
				continue
			}

			path, _, _ := unstructured.NestedString(parameter, "valueFrom", "path")
			if path != wantPath {
				t.Fatalf("output %q path = %q, want %q", parameterName, path, wantPath)
			}

			if strings.HasPrefix(path, "/results/") {
				t.Fatalf("output %q overlaps the shared results volume", parameterName)
			}

			checked++
		}
	}

	if checked != len(wantPaths) {
		t.Fatalf("checked %d burn outputs, want %d", checked, len(wantPaths))
	}
}

func TestGrafanaRemoteWritePanelIgnoresTransientBatches(t *testing.T) {
	t.Parallel()

	content, err := os.ReadFile(
		"observability/grafana/project-signal-provider-certification.json",
	)
	if err != nil {
		t.Fatal(err)
	}

	var dashboard struct {
		Panels []struct {
			Title       string `json:"title"`
			Description string `json:"description"`
			Targets     []struct {
				Expression string `json:"expr"`
				Legend     string `json:"legendFormat"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(content, &dashboard); err != nil {
		t.Fatal(err)
	}

	for _, panel := range dashboard.Panels {
		if panel.Title != "Remote-write failures and persistent backlog" {
			continue
		}
		if !strings.Contains(panel.Description, "scrape-sized queue pulses") {
			t.Fatal("remote-write panel must explain transient queue batches")
		}
		for _, target := range panel.Targets {
			if target.Legend == "persistent pending / 5m" {
				const expected = `min_over_time((sum(prometheus_remote_storage_samples_pending{cluster=~"$cluster"}))[5m:15s])`
				if target.Expression != expected {
					t.Fatalf("persistent backlog query = %q, want %q", target.Expression, expected)
				}

				return
			}
		}
		t.Fatal("remote-write panel is missing the persistent backlog target")
	}
	t.Fatal("remote-write persistent backlog panel not found")
}

func TestGrafanaProviderDashboardRendersInViewMode(t *testing.T) {
	t.Parallel()

	content, err := os.ReadFile(
		"observability/grafana/project-signal-provider-certification.json",
	)
	if err != nil {
		t.Fatal(err)
	}

	var dashboard struct {
		Editable bool              `json:"editable"`
		Panels   []json.RawMessage `json:"panels"`
	}
	if err := json.Unmarshal(content, &dashboard); err != nil {
		t.Fatal(err)
	}
	if !dashboard.Editable {
		t.Fatal("provider dashboard must remain editable so Managed Grafana initializes panels in view mode")
	}
	if len(dashboard.Panels) == 0 {
		t.Fatal("provider dashboard must contain visible panels")
	}
}

func TestGrafanaProviderDashboardLinksEncodeVariables(t *testing.T) {
	t.Parallel()

	content, err := os.ReadFile(
		"observability/grafana/project-signal-provider-certification.json",
	)
	if err != nil {
		t.Fatal(err)
	}

	text := string(content)
	if strings.Contains(text, "var-cluster=${cluster}&") {
		t.Fatal("provider dashboard links must percent-encode regex all-values such as .+")
	}
	if strings.Contains(text, "var-active_run=&") {
		t.Fatal("provider dashboard links must not force an empty Active Run")
	}

	for _, interpolation := range []string{
		"${__data.fields.Cluster:percentencode}",
		"${__data.fields.Namespace:percentencode}",
		"${__value.text:percentencode}",
		"${__data.fields.Campaign:percentencode}",
		"${__data.fields.Run:percentencode}",
	} {
		if !strings.Contains(text, interpolation) {
			t.Fatalf("provider dashboard links do not safely encode %q", interpolation)
		}
	}
	for _, queryFragment := range []string{
		`"refId": "A"`,
		`"refId": "B"`,
		`"id": "joinByField"`,
		`"byField": "participant_key"`,
		`"participant_key"`,
		"label_join",
		"project_signal_fleet_certification_run_participant_info",
	} {
		if !strings.Contains(text, queryFragment) {
			t.Fatalf("node matrix does not bind its active Run row through %q", queryFragment)
		}
	}
	if !strings.Contains(text, `"options": "/Participant key|Cluster|Campaign|Run/"`) ||
		!strings.Contains(text, `"id": "custom.hidden"`) {
		t.Fatal("node matrix must retain row link fields while hiding them from the table")
	}
}

func TestGrafanaNodeDashboardUsesFleetStatusAndNamesCurrentStage(t *testing.T) {
	t.Parallel()

	content, err := os.ReadFile(
		"observability/grafana/project-signal-node-certification.json",
	)
	if err != nil {
		t.Fatal(err)
	}

	text := string(content)
	if strings.Contains(text, "project_signal_node_certification_status") {
		t.Fatal("node dashboard must use the deployed fleet node certification status metric")
	}
	if !strings.Contains(text, "project_signal_fleet_node_certification_status") {
		t.Fatal("node dashboard does not use the deployed fleet node certification status metric")
	}
	for _, variable := range []string{
		"cluster",
		"namespace",
		"node",
		"campaign",
		"active_run",
		"run",
		"stage",
	} {
		if !strings.Contains(text, "${"+variable+"}") &&
			!strings.Contains(text, "${"+variable+":regex}") {
			t.Fatalf("node dashboard does not use datasource interpolation for %q", variable)
		}
	}

	var dashboard struct {
		UID     string `json:"uid"`
		Refresh string `json:"refresh"`
		Panels  []struct {
			ID          int    `json:"id"`
			Title       string `json:"title"`
			Type        string `json:"type"`
			Description string `json:"description"`
			Options     struct {
				TextMode string `json:"textMode"`
			} `json:"options"`
			Targets []struct {
				Expression string `json:"expr"`
				Legend     string `json:"legendFormat"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(content, &dashboard); err != nil {
		t.Fatal(err)
	}
	if dashboard.UID != "project-signal-node-certification" || len(dashboard.Panels) == 0 {
		t.Fatalf("node dashboard identity = %#v", dashboard)
	}
	if dashboard.Refresh != "30s" {
		t.Fatalf("node dashboard refresh = %q, want supported 30s interval", dashboard.Refresh)
	}

	requiredRegexVariables := map[int][]string{
		3:   {"cluster", "namespace", "campaign"},
		6:   {"cluster", "namespace", "node", "stage"},
		302: {"cluster", "namespace", "campaign"},
	}
	for _, panel := range dashboard.Panels {
		variables, ok := requiredRegexVariables[panel.ID]
		if !ok {
			continue
		}
		if len(panel.Targets) != 1 {
			t.Fatalf("panel %d must have exactly one target: %#v", panel.ID, panel)
		}
		for _, variable := range variables {
			if !strings.Contains(panel.Targets[0].Expression, "${"+variable+":regex}") {
				t.Fatalf("panel %d must use explicit regex interpolation for %q: %s", panel.ID, variable, panel.Targets[0].Expression)
			}
		}
		delete(requiredRegexVariables, panel.ID)
	}
	if len(requiredRegexVariables) != 0 {
		t.Fatalf("missing regex-selector panels: %#v", requiredRegexVariables)
	}

	for _, panel := range dashboard.Panels {
		if panel.Title != "Current stage" {
			continue
		}
		if panel.Type != "stat" || panel.Options.TextMode != "name" ||
			len(panel.Targets) != 1 ||
			!strings.Contains(panel.Targets[0].Legend, "{{stage}}") {
			t.Fatalf("current stage panel must render its semantic stage label: %#v", panel)
		}

		return
	}
	t.Fatal("current stage panel not found")
}

func TestGrafanaNodeDashboardDistinguishesActiveAndTerminalCampaignState(t *testing.T) {
	t.Parallel()

	content, err := os.ReadFile(
		"observability/grafana/project-signal-node-certification.json",
	)
	if err != nil {
		t.Fatal(err)
	}

	var dashboard struct {
		Panels []struct {
			ID          int    `json:"id"`
			Title       string `json:"title"`
			Description string `json:"description"`
			FieldConfig struct {
				Defaults struct {
					NoValue string `json:"noValue"`
				} `json:"defaults"`
			} `json:"fieldConfig"`
			Targets []struct {
				Expression string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
		Templating struct {
			List []struct {
				Name  string `json:"name"`
				Label string `json:"label"`
			} `json:"list"`
		} `json:"templating"`
	}
	if err := json.Unmarshal(content, &dashboard); err != nil {
		t.Fatal(err)
	}

	panels := make(map[int]struct {
		Title       string
		Description string
		NoValue     string
		Expression  string
	})
	for _, panel := range dashboard.Panels {
		expression := ""
		if len(panel.Targets) == 1 {
			expression = panel.Targets[0].Expression
		}
		panels[panel.ID] = struct {
			Title       string
			Description string
			NoValue     string
			Expression  string
		}{
			Title:       panel.Title,
			Description: panel.Description,
			NoValue:     panel.FieldConfig.Defaults.NoValue,
			Expression:  expression,
		}
	}

	admission := panels[3]
	if admission.Title != "Campaign admission window" ||
		!strings.Contains(admission.NoValue, "Run may still be active") ||
		strings.Contains(admission.Expression, "clamp_min") ||
		!strings.HasSuffix(admission.Expression, " > 0") {
		t.Fatalf("campaign admission panel can misreport an active Run: %#v", admission)
	}

	passRate := panels[302]
	if passRate.Title != "Terminal Run pass rate" ||
		!strings.Contains(passRate.NoValue, "active work is pending") ||
		strings.Contains(passRate.Expression, "clamp_min") ||
		!strings.Contains(passRate.Expression, " and (") {
		t.Fatalf("pass-rate panel can report 0%% before a terminal Run: %#v", passRate)
	}

	history := panels[14]
	if history.Title != "Historical retained Run evidence" ||
		!strings.Contains(history.Description, "does not describe or replace the Active Run") {
		t.Fatalf("historical evidence is not isolated from active Run state: %#v", history)
	}

	labels := map[string]string{}
	for _, variable := range dashboard.Templating.List {
		labels[variable.Name] = variable.Label
	}
	if labels["run"] != "Historical retained Run" {
		t.Fatalf("retained Run selector is not explicitly historical: %#v", labels)
	}
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
}

func decodeCertificationBundle(t *testing.T, rendered []byte) []unstructured.Unstructured {
	t.Helper()

	decoder := utilyaml.NewYAMLOrJSONDecoder(strings.NewReader(string(rendered)), 64*1024)
	objects := make([]unstructured.Unstructured, 0, 2)

	for {
		var object unstructured.Unstructured

		err := decoder.Decode(&object.Object)
		if errors.Is(err, io.EOF) {
			return objects
		}

		if err != nil {
			t.Fatalf("decode certification bundle: %v", err)
		}

		if len(object.Object) != 0 {
			objects = append(objects, object)
		}
	}
}

func findCertificationObject(
	t *testing.T,
	objects []unstructured.Unstructured,
	kind string,
	name string,
) unstructured.Unstructured {
	t.Helper()

	for index := range objects {
		if objects[index].GetKind() == kind && objects[index].GetName() == name {
			return objects[index]
		}
	}

	t.Fatalf("%s/%s not found", kind, name)

	return unstructured.Unstructured{}
}

func assertWorkflowArtifactMaterialization(t *testing.T, workflow unstructured.Unstructured) {
	t.Helper()

	parameters, found, err := unstructured.NestedSlice(
		workflow.Object,
		"spec",
		"arguments",
		"parameters",
	)
	if err != nil || !found {
		t.Fatalf("read WorkflowTemplate parameters: found=%v err=%v", found, err)
	}

	names := make(map[string]bool, len(parameters))
	for index := range parameters {
		parameter, ok := parameters[index].(map[string]any)
		if !ok {
			t.Fatalf("parameter %d has type %T", index, parameters[index])
		}

		name, _ := parameter["name"].(string)
		names[name] = true
	}

	for _, name := range []string{"script-name", "script-content-b64", "script-digest"} {
		if !names[name] {
			t.Errorf("WorkflowTemplate parameter %q is missing", name)
		}
	}

	volumes, found, err := unstructured.NestedSlice(workflow.Object, "spec", "volumes")
	if err != nil || !found {
		t.Fatalf("read WorkflowTemplate volumes: found=%v err=%v", found, err)
	}

	for volumeIndex := range volumes {
		volume, volumeOK := volumes[volumeIndex].(map[string]any)
		if !volumeOK || volume["name"] != "scripts" {
			continue
		}

		if _, emptyDir := volume["emptyDir"]; !emptyDir {
			t.Fatal("scripts volume is not an emptyDir")
		}

		if _, configMap := volume["configMap"]; configMap {
			t.Fatal("scripts volume still depends on a pre-created ConfigMap")
		}

		return
	}

	t.Fatal("WorkflowTemplate scripts volume not found")
}

func assertTestArtifactDigest(t *testing.T, test unstructured.Unstructured) {
	t.Helper()

	artifacts, found, err := unstructured.NestedSlice(test.Object, "spec", "artifacts")
	if err != nil || !found || len(artifacts) != 1 {
		t.Fatalf("read CertificationTest artifacts: count=%d found=%v err=%v", len(artifacts), found, err)
	}

	artifact, ok := artifacts[0].(map[string]any)
	if !ok {
		t.Fatalf("artifact has type %T", artifacts[0])
	}

	content, _ := artifact["content"].(string)
	digest, _ := artifact["digest"].(string)
	sum := sha256.Sum256([]byte(content))

	expected := "sha256:" + hex.EncodeToString(sum[:])
	if digest != expected {
		t.Fatalf("artifact digest = %q, want %q", digest, expected)
	}
}

func workflowMaterializerCommand(t *testing.T, workflow unstructured.Unstructured) string {
	t.Helper()

	templates, found, err := unstructured.NestedSlice(workflow.Object, "spec", "templates")
	if err != nil || !found {
		t.Fatalf("read WorkflowTemplate templates: found=%v err=%v", found, err)
	}

	for index := range templates {
		template, ok := templates[index].(map[string]any)
		if !ok || template["name"] != "burn" {
			continue
		}

		initContainers, ok := template["initContainers"].([]any)
		if !ok || len(initContainers) != 1 {
			t.Fatalf("burn initContainers count = %d, want 1", len(initContainers))
		}

		initContainer, ok := initContainers[0].(map[string]any)
		if !ok || initContainer["name"] != "materialize-script" {
			t.Fatalf("unexpected materializer: %#v", initContainers[0])
		}

		command, ok := initContainer["command"].([]any)
		if !ok || len(command) != 3 {
			t.Fatalf("materializer command = %#v", initContainer["command"])
		}

		script, _ := command[2].(string)
		if !strings.Contains(script, "script digest mismatch") ||
			!strings.Contains(script, "environmentJson keys mismatch") {
			t.Fatal("materializer does not fail closed on digest and parameter schema")
		}

		return script
	}

	t.Fatal("burn template not found")

	return ""
}

func assertWorkflowQualificationPublishing(t *testing.T, workflow unstructured.Unstructured) {
	t.Helper()

	templates, found, err := unstructured.NestedSlice(workflow.Object, "spec", "templates")
	if err != nil || !found {
		t.Fatalf("read WorkflowTemplate templates: found=%v err=%v", found, err)
	}

	for index := range templates {
		template, ok := templates[index].(map[string]any)
		if !ok || template["name"] != "publish-result" {
			continue
		}

		container, ok := template["container"].(map[string]any)
		if !ok {
			t.Fatalf("publish-result container = %#v", template["container"])
		}

		args, ok := container["args"].([]any)
		if !ok || len(args) != 1 {
			t.Fatalf("publish-result args = %#v", container["args"])
		}

		script, _ := args[0].(string)
		for _, required := range []string{
			`"visibleDevices": qualification_start["visibleDevices"]`,
			`"coveredDevices": qualification_start["coveredDevices"]`,
		} {
			if !strings.Contains(script, required) {
				t.Fatalf("publisher does not copy participant qualification field %s", required)
			}
		}

		return
	}

	t.Fatal("publish-result template not found")
}

func testMaterializer(t *testing.T, materializer string) {
	t.Helper()

	allowed := map[string]string{
		"BURN_DURATION_SECONDS":           "120",
		"CPU_WORKERS":                     "32",
		"EXPECTED_GPU_COUNT":              "8",
		"EXPECTED_GPU_PRODUCT_REGEX":      "^NVIDIA B200$",
		"MEMORY_MIB":                      "8192",
		"OBSERVED_GPU_ALLOCATABLE":        "8",
		"OBSERVED_GPU_CAPACITY":           "8",
		"POWER_LIMIT_CONSECUTIVE_SAMPLES": "3",
		"POWER_LIMIT_TOLERANCE_PERCENT":   "5",
		"SAMPLE_INTERVAL_SECONDS":         "10",
		"STORAGE_MIB":                     "8192",
	}
	parameters := materializerParameters(t, allowed)
	content := []byte("#!/usr/bin/env bash\necho ok\n")
	sum := sha256.Sum256(content)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	t.Run("success", func(t *testing.T) {
		scriptsDir := t.TempDir()
		runMaterializer(
			t,
			materializer,
			scriptsDir,
			base64.StdEncoding.EncodeToString(content),
			digest,
			parameters,
			true,
		)

		materialized, err := os.ReadFile(filepath.Join(scriptsDir, "burn.sh"))
		if err != nil {
			t.Fatal(err)
		}

		if string(materialized) != string(content) {
			t.Fatalf("materialized script = %q, want %q", materialized, content)
		}

		environment, err := os.ReadFile(filepath.Join(scriptsDir, "parameters.env"))
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(string(environment), "export EXPECTED_GPU_COUNT=8") {
			t.Fatalf("parameters.env does not contain expected GPU count:\n%s", environment)
		}
	})

	t.Run("digest mismatch", func(t *testing.T) {
		output := runMaterializer(
			t,
			materializer,
			t.TempDir(),
			base64.StdEncoding.EncodeToString(content),
			"sha256:"+strings.Repeat("0", 64),
			parameters,
			false,
		)
		if !strings.Contains(output, "script digest mismatch") {
			t.Fatalf("digest failure output = %q", output)
		}
	})

	t.Run("missing parameter", func(t *testing.T) {
		delete(allowed, "STORAGE_MIB")

		output := runMaterializer(
			t,
			materializer,
			t.TempDir(),
			base64.StdEncoding.EncodeToString(content),
			digest,
			materializerParameters(t, allowed),
			false,
		)
		if !strings.Contains(output, "environmentJson keys mismatch") {
			t.Fatalf("parameter failure output = %q", output)
		}
	})
}

func materializerParameters(t *testing.T, environment map[string]string) string {
	t.Helper()

	environmentJSON, err := json.Marshal(environment)
	if err != nil {
		t.Fatal(err)
	}

	parametersJSON, err := json.Marshal([]any{map[string]any{
		"name": "environmentJson",
		"value": map[string]any{
			"type":        "String",
			"stringValue": string(environmentJSON),
		},
	}})
	if err != nil {
		t.Fatal(err)
	}

	return string(parametersJSON)
}

func runMaterializer(
	t *testing.T,
	materializer string,
	scriptsDir string,
	content string,
	digest string,
	parameters string,
	wantSuccess bool,
) string {
	t.Helper()

	materializer = strings.ReplaceAll(materializer, "/scripts/", scriptsDir+"/")
	command := exec.Command("/bin/bash", "-c", materializer)

	command.Env = append(
		os.Environ(),
		"PROJECT_SIGNAL_SCRIPT_NAME=burn.sh",
		"PROJECT_SIGNAL_SCRIPT_CONTENT_B64="+content,
		"PROJECT_SIGNAL_SCRIPT_DIGEST="+digest,
		"PROJECT_SIGNAL_PARAMETERS_JSON="+parameters,
	)

	output, err := command.CombinedOutput()
	if wantSuccess && err != nil {
		t.Fatalf("materializer failed: %v\n%s", err, output)
	}

	if !wantSuccess && err == nil {
		t.Fatalf("materializer unexpectedly succeeded:\n%s", output)
	}

	return string(output)
}
