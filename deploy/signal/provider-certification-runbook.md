# Project Signal provider certification runbook

This runbook takes an operator who is new to Project Signal from an active
Unbounded cluster to exactly one monitored certification Run on one approved
eight-GPU worker. It uses one user-owned certification workspace and fails closed when
the target capacity, immutable source, or metrics path is not ready.

Unbounded owns the Machine identity and provider labels. Project Signal owns
the controller, Argo integration, Prometheus and DCGM base, portable Grafana
dashboard, validation gates, execution, and cleanup. The user supplies the
CertificationPlan, scripts, WorkflowTemplates, run inputs, Grafana
resource assignments, Prometheus remote-write configuration, credentials, and
evidence retention.

Never commit kubeconfigs, private keys, tokens, protected endpoints, live
infrastructure identities, or completed deployment configuration.

## What `start` does

`ACTION=start` performs this ordered sequence:

1. Validate the exact source revision, immutable images, selected Nodes,
   Machine identity, `status.isolation: none`, eight-GPU inventory, free GPU
   capacity, jumpbox access, and metrics overlay.
2. Install pinned Argo Workflows and Project Signal.
3. Compile, approve, bind, and install the user-owned CertificationPlan,
   including its scripts and WorkflowTemplates.
4. Install one central Prometheus collector and the pinned DCGM exporter.
5. Prove controller, GPU, and remote-write metrics are healthy.
6. Persist the approved context, Suite, Profile, participant identity, and
   immutable component versions before admission.
7. Request one native Profile admission on the selected Node and bind the
   resulting Run to that intent.

The workflow stops before admission when any prerequisite or required metric
is unhealthy. It does not create a Campaign or open a repeat-admission window.

## Prerequisites

The operator workstation requires:

- an active Unbounded installation on the target cluster, including the
  Machine API and provider labels;
- a clean, reviewed checkout containing the provider-certification lifecycle
  and Project Signal runtime;
- `bash`, `git`, `make`, `kubectl`, `helm`, `jq`, `yq`, `curl`, and `awk`;
- kubeconfig access to the target cluster, directly or through a jumpbox; and
- a Prometheus remote-write endpoint, credential reference, and Grafana domain.

Every selected worker must:

- be Ready and schedulable before Signal reserves it;
- be represented by exactly one Machine reporting `status.isolation: none`;
- expose exactly eight capacity and allocatable GPUs;
- carry `unbounded-cloud.io/site`;
- have no active Pod requesting GPUs; and
- have enough CPU, memory, and local storage for the configured burn.

Stop or reconfigure any external workload reconciler that can restore GPU
replicas while certification starts. Scaling a competing Deployment once is
not sufficient when another controller owns its desired state.

## Create the certification workspace

```bash
workspace=/secure/path/project-signal-provider

make signal-provider-certification-init \
  SIGNAL_PROVIDER_CERTIFICATION_DIR="$workspace"
```

The initializer refuses to overwrite an existing workspace. It copies:

- `provider-certification.yaml`;
- a complete example `certification/` definition containing the plan, script,
  WorkflowTemplate and run inputs;
- the version-matched metrics base; and
- a Prometheus remote-write overlay template; and
- the version-matched portable Grafana dashboard.

## Complete `provider-certification.yaml`

Replace every placeholder.

| Field | Required value | How to verify |
|---|---|---|
| `metadata.name` | Stable, non-sensitive installation name | Reuse it for status and teardown |
| `spec.context` | Exact kubeconfig context | `kubectl --context <context> cluster-info` succeeds |
| `spec.cluster` | Stable identity used as the central `cluster` metric label | Must not be `cluster` or `default`; must exactly match the metrics overlay |
| `spec.environment` | Bounded environment classification | Must not contain a placeholder |
| `spec.sourceCommit` | Full 40-character controller and adapter source commit | Must identify the immutable images; install verifies the controller startup version before creating authority, and it does not need to equal the lifecycle checkout HEAD |
| `spec.nodeSelector` | Smallest labels selecting all intended Nodes and no others | Review `kubectl get nodes -l '<selector>'` |
| `spec.providerLabel` | Canonical provider label | Must remain `unbounded-cloud.io/site` |
| `spec.expectedNodeCount` | Number of selected workers | Must remain `1` |
| `spec.expectedGPUCount` | GPUs per selected worker | Must remain `8` |
| `spec.expectedGPUProductRegex` | Anchored expression for the approved GPU product | Compare with selected Node inventory |
| `spec.certification.plan` | User-owned CertificationPlan | Defines the scripts, WorkflowTemplates, Tests, Suite, and assertions |
| `spec.certification.runInputs` | Inputs for the full certification | Must define the approved qualification duration and workload shape |
| `spec.certification.profileName` | Profile created for the selected workers | Must be a stable DNS label |
| `spec.certification.intentFile` | Persisted run-once intent | Keep it with the private workspace; never delete it to retry |
| `spec.observability.grafanaDomain` | Grafana HTTPS origin | Selected before installation; do not include a path |
| `spec.observability.grafanaDatasourceUID` | Existing Prometheus datasource UID | Must identify the datasource used when importing the dashboard |
| `spec.observability.grafanaDashboardUID` | Dashboard UID | Must equal the UID embedded in the dashboard artifact |
| `spec.observability.grafanaDashboardFile` | Portable dashboard JSON | Must declare the `DS_PROMETHEUS` input and required Signal, DCGM, and transport queries |
| `spec.observability.grafanaDashboardRevision` | `sha256:` digest of the dashboard file | Preflight recomputes and requires an exact match |
| `spec.observability.grafanaRollbackRevision` | Last known-good `sha256:` dashboard digest | Record before changing the active dashboard assignment |
| `spec.observability.metricsOverlay` | Prometheus remote-write Kustomize overlay | Must contain the endpoint, credential reference, and exact cluster label |
| `spec.execution.ssh` | Jumpbox host, port, identity file, and optional existing control socket | Required only when the API is not directly reachable |
| `spec.images.controller` | Immutable controller image | Must use `@sha256:<digest>` and match `spec.sourceCommit` |
| `spec.images.adapter` | Immutable adapter image | Must use `@sha256:<digest>` and match `spec.sourceCommit` |

When `spec.execution.ssh` is configured, rendering and digest calculation stay
local. The lifecycle sends manifests over standard input and runs only
`kubectl`, Helm, `jq`, `curl`, and `awk` on the jumpbox. The jumpbox does not
need this repository or a Go toolchain.

## Define the certification and observability inputs

Edit the generated `certification/` directory or replace it with the user's
reviewed sources. The CertificationPlan is the single authoring surface. It
references scripts and WorkflowTemplate YAML relative to its `sourceRoot`; the
lifecycle compiles and applies the resulting Test and WorkflowTemplate CRDs,
then records approval for every exact Test generation and content digest.

Set the run `CertificationPlanInputs` before preflight. The
lifecycle does not invent environment-specific parameters.

In the generated `metrics-overlay/`, set:

- the same cluster identity used by `spec.cluster`;
- the user-supplied Prometheus remote-write URL;
- the approved authentication mechanism and Secret references;
- bounded queue settings; and
- any deliberate write relabeling.

Do not remove the controller, annotated Pod, Prometheus transport, or
provider-label derivation jobs. Filtering is allowed, but validation still
requires the controller target, transport metrics, and provider-attributed GPU
series for every selected GPU.

Create credentials or workload-identity bindings through the organization's
approved secret-management path. Do not place literal credentials in the
overlay or shell history.

The Grafana domain, datasource UID, dashboard UID, dashboard artifact, current
artifact revision, and rollback revision are declared before preflight.
Preflight rejects a missing query family, a UID mismatch, or a stale artifact
digest. Record the Grafana folder assignment in the certification evidence.
Follow
[the observability SOP](observability-sop.md) for the required panels and
acceptance gate.

## Run read-only preflight

```bash
config="$workspace/provider-certification.yaml"

make signal-provider-certification \
  ACTION=preflight \
  CONFIG="$config"
```

Do not continue until preflight passes. Correct the cluster or configuration;
do not weaken the host-native, eight-GPU, free-capacity, image, or metrics
requirements to get past the gate.

Common preflight and install failures:

| Failure | Required correction |
|---|---|
| No selected Nodes | Correct the selector or provider labels |
| Selector matches multiple Nodes | Narrow the selector until it identifies exactly one worker |
| Missing, duplicate, or isolated Machine | Reconcile Machine identity and require `status.isolation: none` |
| Node is unschedulable | Remove a non-Signal cordon before admission |
| GPU capacity or allocatable count differs | Fix device discovery or select the intended worker class |
| Active GPU Pod exists | Stop the workload owner and wait for its exact Pods to terminate |
| Generic or mismatched cluster label | Use the real bounded cluster identity in both config and metrics |
| Unbounded Machine API is absent | Install and verify Unbounded before Project Signal |
| Plan, inputs, or overlay still have placeholders | Complete the user-owned certification workspace |
| Source checkout is dirty | Commit or remove source changes before mutating actions |
| Controller image source commit differs from config | Use the exact full commit embedded by the pinned controller image |

Read-only `status` does not require a clean checkout. Mutating actions do.

## Install and admit exactly one Run

```bash
make signal-provider-certification \
  ACTION=start \
  CONFIG="$config"
```

`start` is the normal clean-cluster path. Use individual actions when the
runtime is already installed:

```bash
make signal-provider-certification ACTION=install CONFIG="$config"
make signal-provider-certification ACTION=run-once CONFIG="$config"
```

`run-once` writes `intentFile` before it patches the native certification
request and then waits for the controller-copied intent on the Run. Repeating
`run-once`, or using `ACTION=resume`, resumes that exact Run after a lost API
response. It fails on an identity mismatch or ambiguity and never requests a
replacement Run. CertificationRun execution identity and terminal results are
immutable; a failed or Inconclusive Run remains historical evidence.

## Monitor

```bash
make signal-provider-certification \
  ACTION=status \
  CONFIG="$config"
```

The acceptance gate is:

- the exact intent identifies one Run;
- Signal owns each worker reservation and cordon;
- each burn Pod requests all eight GPUs;
- controller and GPU targets are up;
- remote-write has sent samples and has no non-recoverable failures;
- provider-attributed GPU series exist for every selected GPU; and
- the configured Grafana dashboard agrees with Campaign, Run, stage, GPU, and
  transport state.

Save exact commands and detailed logs in the protected evidence location. Shared
evidence must use role-based terms and omit infrastructure identities.

## Report and release the exact Run

```bash
make signal-provider-certification ACTION=watch CONFIG="$config"
make signal-provider-certification ACTION=report CONFIG="$config"
make signal-provider-certification ACTION=release CONFIG="$config"
```

`report` succeeds only for a terminal Succeeded Run with complete evidence and
passing stage verdicts. Missing evidence is reported as Inconclusive, never
Pass. `release` is allowed only after the Run is terminal and waits for
`Released=True`; it does not delete the immutable Run or its result.

## Diagnostic closeout

To terminate one exact reference Run while preserving the controller, metrics,
dashboard, and other Runs:

```bash
RUN=<exact-run-name> \
EVIDENCE_DIR=/secure/path/reference-closeout \
make signal-provider-certification \
  ACTION=closeout \
  CONFIG="$config"
```

`closeout` refuses to overwrite an evidence directory. It captures the exact
Run and derived Campaign, Workflows, Pods, participant Nodes, cluster Pod
inventory, and runtime state before mutation. It stops the owning Campaign
before requesting cancellation so no replacement Run is admitted, waits for a
terminal phase, requests release, and waits for `Released=True`.

The post-closeout gate requires every participant Node to be Ready, schedulable,
unreserved, and fully GPU allocatable; no active Run Pod or GPU-requesting Pod
may remain on a participant; and controller, GPU, and remote-write metrics must
remain healthy. The evidence directory contains pre- and post-closeout JSON,
the metrics validation result, a machine-readable verification summary, and a
SHA-256 manifest. A canceled Run is operational closeout evidence, not a
passing certification result.

## Teardown and clean-room retry

Do not uninstall an active certification unless the campaign is intentionally
being abandoned.

```bash
make signal-provider-certification \
  ACTION=uninstall \
  CONFIG="$config"
```

Uninstall deletes CampaignPolicies before canceling and releasing Runs, waits
for Node release, removes the metrics overlay, uninstalls Argo before deleting
namespace resources, removes Signal CRDs and cluster RBAC, and removes only
Signal-owned labels and annotations from selected Nodes.

After teardown, verify:

1. Signal and Argo namespaces are absent;
2. Signal CRDs, Campaigns, Runs, Workflows, and cluster RBAC are absent;
3. selected Nodes are schedulable and no longer reserved;
4. Grafana and transport assignments are removed when the
   cluster is being retired; and
5. displaced workloads are restored through their actual owner, not by
   creating an unmanaged replacement.

For a clean-room retry, return to this document with a new certification workspace.
Do not reuse generated bindings, live object identities, or evidence from the
previous installation.
