#!/usr/bin/env bash
# Personal helper to bootstrap the local E2E cluster and exercise workflow engine adapters.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if [[ -f "$ROOT_DIR/.env.local" ]]; then
	set -a
	# This is a trusted, shell-compatible local config file. Keep it out of git.
	# shellcheck disable=SC1091
	source "$ROOT_DIR/.env.local"
	set +a
fi
CLUSTER_NAME="openriti-e2e"
KUBE_CONTEXT="k3d-${CLUSTER_NAME}"
CP_NAMESPACE="openriti-control-plane"
WP_NAMESPACE="openriti-workflow-plane"
ADAPTER_IMAGE="ghcr.io/openriti/argo-module-adapter:latest-dev"
TEKTON_ADAPTER_IMAGE="ghcr.io/openriti/tekton-module-adapter:latest-dev"
GITHUB_ACTIONS_ADAPTER_IMAGE="ghcr.io/openriti/github-actions-module-adapter:latest-dev"
HELM_CHART_CACHE="${XDG_CACHE_HOME:-$HOME/.cache}/openriti/local-cwe-test/charts"
CERT_MANAGER_VERSION="v1.19.4"
ESO_VERSION="2.0.1"
KGATEWAY_VERSION="v2.3.11"
THUNDER_VERSION="1.0.1"
FAILURE_CYCLE=false
RUN_ARGO=true
RUN_TEKTON=true
RUN_GITHUB_ACTIONS=false
ENGINE_FLAG_SET=false
RUN_NAMESPACE="default"
TEKTON_WORKFLOW_NAMESPACE="workflows-default"
RUN_NAME=""
TEKTON_RUN_NAME=""
GITHUB_ACTIONS_RUN_NAME=""
PORT_FORWARD_PID=""
run_reference=""
TEKTON_COMPONENT_WORKFLOW_OVERRIDE=false
GITHUB_ACTIONS_OWNER="${GITHUB_ACTIONS_OWNER:-}"
GITHUB_ACTIONS_REPOSITORY="${GITHUB_ACTIONS_REPOSITORY:-}"
GITHUB_ACTIONS_WORKFLOW="${GITHUB_ACTIONS_WORKFLOW:-openriti-github-actions-smoke-test.yml}"
GITHUB_ACTIONS_REF="${GITHUB_ACTIONS_REF:-main}"
GITHUB_ACTIONS_APP_ID="${GITHUB_ACTIONS_APP_ID:-}"
GITHUB_ACTIONS_INSTALLATION_ID="${GITHUB_ACTIONS_INSTALLATION_ID:-}"
GITHUB_ACTIONS_PRIVATE_KEY_PATH="${GITHUB_ACTIONS_PRIVATE_KEY_PATH:-}"
GITHUB_ACTIONS_API_URL="${GITHUB_ACTIONS_API_URL:-https://api.github.com}"
GITHUB_ACTIONS_SECRET_NAME="github-actions-module-test"
GITHUB_ACTIONS_PORT_FORWARD_PID=""
GITHUB_ACTIONS_RUN_REF=""

usage() {
	cat <<EOF
Usage: $0 [--argo] [--tekton] [--github-actions] [--failure-cycle]

Bootstraps openriti on the local '${CLUSTER_NAME}' k3d cluster when needed,
updates the controller, deploys the selected workflow engine modules, then checks
engine selection, WorkflowRun submission/status, and adapter logs. GitHub Actions
reads optional local settings from .env.local, or accepts the environment variables
documented in install/helm/openriti-github-actions-module/README.md.

Options:
  --argo           Install the Argo module and run its workflow smoke test.
  --tekton         Install the Tekton module and run its workflow smoke test.
  --github-actions Install the GitHub Actions module and dispatch its smoke workflow.
  --failure-cycle  Also scale the adapter down and back up, checking that CWE
                   status changes to False and then returns to True.
EOF
}

while (($#)); do
	case "$1" in
		--argo)
			if [[ "$ENGINE_FLAG_SET" == false ]]; then RUN_ARGO=false; RUN_TEKTON=false; ENGINE_FLAG_SET=true; fi
			RUN_ARGO=true
			;;
		--tekton)
			if [[ "$ENGINE_FLAG_SET" == false ]]; then RUN_ARGO=false; RUN_TEKTON=false; ENGINE_FLAG_SET=true; fi
			RUN_TEKTON=true
			;;
		--github-actions)
			if [[ "$ENGINE_FLAG_SET" == false ]]; then RUN_ARGO=false; RUN_TEKTON=false; RUN_GITHUB_ACTIONS=false; ENGINE_FLAG_SET=true; fi
			RUN_GITHUB_ACTIONS=true
			;;
		--failure-cycle)
			FAILURE_CYCLE=true
			;;
		-h|--help)
			usage
			exit 0
			;;
		*)
			echo "Unknown option: $1" >&2
			usage >&2
			exit 2
			;;
	esac
	shift
done

cd "$ROOT_DIR"

if [[ "$RUN_GITHUB_ACTIONS" == true ]]; then
	for variable in GITHUB_ACTIONS_OWNER GITHUB_ACTIONS_REPOSITORY GITHUB_ACTIONS_APP_ID GITHUB_ACTIONS_INSTALLATION_ID GITHUB_ACTIONS_PRIVATE_KEY_PATH; do
		if [[ -z "${!variable}" ]]; then
			echo "Required for --github-actions: $variable" >&2
			exit 2
		fi
	done
	if [[ ! -r "$GITHUB_ACTIONS_PRIVATE_KEY_PATH" ]]; then
		echo "Cannot read GitHub App private key: $GITHUB_ACTIONS_PRIVATE_KEY_PATH" >&2
		exit 2
	fi
	if [[ ! "$GITHUB_ACTIONS_OWNER" =~ ^[A-Za-z0-9_.-]+$ || ! "$GITHUB_ACTIONS_REPOSITORY" =~ ^[A-Za-z0-9_.-]+$ ]]; then
		echo "GITHUB_ACTIONS_OWNER and GITHUB_ACTIONS_REPOSITORY must be GitHub owner/repository names." >&2
		exit 2
	fi
	if [[ ! "$GITHUB_ACTIONS_WORKFLOW" =~ ^[A-Za-z0-9_./-]+$ || ! "$GITHUB_ACTIONS_REF" =~ ^[A-Za-z0-9_./-]+$ ]]; then
		echo "GITHUB_ACTIONS_WORKFLOW and GITHUB_ACTIONS_REF contain unsupported characters." >&2
		exit 2
	fi
fi

for command in make k3d kubectl helm docker; do
	command -v "$command" >/dev/null || {
		echo "Required command not found: $command" >&2
		exit 1
	}
done
command -v curl >/dev/null || {
	echo "Required command not found: curl" >&2
	exit 1
}

# Download the pinned prerequisite charts once, then install from the local
# archives. This avoids repeated, slow pulls during e2e setup and retries.
mkdir -p "$HELM_CHART_CACHE"
cache_chart() {
	local name="$1" reference="$2" version="$3" archive="$HELM_CHART_CACHE/${1}-${3}.tgz"
	if [[ ! -f "$archive" ]]; then
		echo "Caching Helm chart ${name} ${version}..." >&2
		helm pull "$reference" --version "$version" --destination "$HELM_CHART_CACHE"
	fi
	printf '%s' "$archive"
}

CERT_MANAGER_CHART="$(cache_chart cert-manager oci://quay.io/jetstack/charts/cert-manager "$CERT_MANAGER_VERSION")"
EXTERNAL_SECRETS_CHART="$(cache_chart external-secrets oci://ghcr.io/external-secrets/charts/external-secrets "$ESO_VERSION")"
KGATEWAY_CRDS_CHART="$(cache_chart kgateway-crds oci://cr.kgateway.dev/kgateway-dev/charts/kgateway-crds "$KGATEWAY_VERSION")"
KGATEWAY_CHART="$(cache_chart kgateway oci://cr.kgateway.dev/kgateway-dev/charts/kgateway "$KGATEWAY_VERSION")"
THUNDER_CHART="$(cache_chart thunderid oci://ghcr.io/thunder-id/helm-charts/thunderid "$THUNDER_VERSION")"
CACHED_CHART_MAKE_ARGS=(
	"E2E_CERT_MANAGER_CHART=$CERT_MANAGER_CHART"
	"E2E_EXTERNAL_SECRETS_CHART=$EXTERNAL_SECRETS_CHART"
	"E2E_KGATEWAY_CRDS_CHART=$KGATEWAY_CRDS_CHART"
	"E2E_KGATEWAY_CHART=$KGATEWAY_CHART"
	"E2E_THUNDER_CHART=$THUNDER_CHART"
)

cluster_exists() {
	k3d cluster list | awk -v name="$CLUSTER_NAME" 'NR > 1 && $1 == name { found = 1 } END { exit !found }'
}

wait_for_workflow_crd() {
	kubectl --context "$KUBE_CONTEXT" wait \
		--for=condition=Established crd/clusterworkflows.openriti.dev --timeout=2m
}

helm_release_exists() {
	helm status "$1" --namespace "$2" --kube-context "$KUBE_CONTEXT" >/dev/null 2>&1
}

if ! cluster_exists; then
	echo "Creating and installing the local E2E environment (first run can take several minutes)."
	make e2e.setup-cluster E2E_CLUSTER_NAME="$CLUSTER_NAME"
	make e2e.setup-prerequisites E2E_CLUSTER_NAME="$CLUSTER_NAME" E2E_SETUP_TIMEOUT=10m "${CACHED_CHART_MAKE_ARGS[@]}"
	make e2e.setup-install E2E_CLUSTER_NAME="$CLUSTER_NAME" E2E_WITH_BUILD=true E2E_HELM_SOURCE=local "${CACHED_CHART_MAKE_ARGS[@]}"
	wait_for_workflow_crd
	make e2e.setup-configure E2E_CLUSTER_NAME="$CLUSTER_NAME" E2E_WITH_BUILD=true
elif ! helm_release_exists openriti-control-plane "$CP_NAMESPACE"; then
	echo "Installing openriti into the existing k3d cluster."
	make e2e.setup-prerequisites E2E_CLUSTER_NAME="$CLUSTER_NAME" E2E_SETUP_TIMEOUT=10m "${CACHED_CHART_MAKE_ARGS[@]}"
	make e2e.setup-install E2E_CLUSTER_NAME="$CLUSTER_NAME" E2E_WITH_BUILD=true E2E_HELM_SOURCE=local "${CACHED_CHART_MAKE_ARGS[@]}"
	wait_for_workflow_crd
	make e2e.setup-configure E2E_CLUSTER_NAME="$CLUSTER_NAME" E2E_WITH_BUILD=true
elif ! helm_release_exists openriti-workflow-plane "$WP_NAMESPACE"; then
	echo "Adding the workflow plane to the existing openriti installation."
	make e2e.setup-prerequisites E2E_CLUSTER_NAME="$CLUSTER_NAME" E2E_SETUP_TIMEOUT=10m "${CACHED_CHART_MAKE_ARGS[@]}"
	make e2e.setup-install E2E_CLUSTER_NAME="$CLUSTER_NAME" E2E_WITH_BUILD=true E2E_HELM_SOURCE=local "${CACHED_CHART_MAKE_ARGS[@]}"
	wait_for_workflow_crd
	make e2e.setup-configure E2E_CLUSTER_NAME="$CLUSTER_NAME" E2E_WITH_BUILD=true
fi

if ! kubectl --context "$KUBE_CONTEXT" get clusterworkflowplane default >/dev/null 2>&1; then
	echo "Registering the default workflow plane and other getting-started resources."
	wait_for_workflow_crd
	make e2e.setup-configure E2E_CLUSTER_NAME="$CLUSTER_NAME" E2E_WITH_BUILD=true
fi

# Keep the installed API and permissions aligned with this checkout.
make install KUBECTL="kubectl --context $KUBE_CONTEXT"
wait_for_workflow_crd
CONTROL_PLANE_CHART="$ROOT_DIR/install/helm/openriti-control-plane"
if [[ -f "$CONTROL_PLANE_CHART/Chart.yaml" ]]; then
	helm upgrade openriti-control-plane "$CONTROL_PLANE_CHART" \
		--namespace "$CP_NAMESPACE" \
		--kube-context "$KUBE_CONTEXT" \
		--reuse-values \
		--wait --timeout 5m
else
	echo "Skipping control plane Helm upgrade: no chart at $CONTROL_PLANE_CHART/Chart.yaml (using the running release values)." >&2
fi

# Build, load, and restart the controller from the current checkout.
make k3d.update.controller K3D_CLUSTER_NAME="$CLUSTER_NAME"

# Build and load the sample adapter image. The Makefile has a build target for
# this image; importing it is a direct k3d operation because there is no adapter
# image-load target yet.
if [[ "$RUN_ARGO" == true ]]; then
	make docker.build.argo-module-adapter TAG=latest-dev IMAGE_REPO_PREFIX=ghcr.io/openriti
	k3d image import "$ADAPTER_IMAGE" --cluster "$CLUSTER_NAME"
	helm repo add argo https://argoproj.github.io/argo-helm
	helm dependency build "$ROOT_DIR/install/helm/openriti-argo-module"
	helm upgrade --install argo-adapter "$ROOT_DIR/install/helm/openriti-argo-module" \
	--namespace "$WP_NAMESPACE" --create-namespace \
	--kube-context "$KUBE_CONTEXT" \
	--set engine.namespace="$WP_NAMESPACE" \
	--set fullnameOverride=argo-adapter \
	--set image.repository=ghcr.io/openriti/argo-module-adapter \
	--set image.tag=latest-dev \
	--set image.pullPolicy=IfNotPresent \
	--set-string 'adapter.capabilities[0]=logs' \
	--wait --timeout 5m
	kubectl --context "$KUBE_CONTEXT" rollout restart deployment/argo-adapter -n "$WP_NAMESPACE"
	kubectl --context "$KUBE_CONTEXT" rollout status deployment/argo-adapter -n "$WP_NAMESPACE" --timeout=5m
fi

if [[ "$RUN_TEKTON" == true ]]; then
	make docker.build.tekton-module-adapter TAG=latest-dev IMAGE_REPO_PREFIX=ghcr.io/openriti
	k3d image import "$TEKTON_ADAPTER_IMAGE" --cluster "$CLUSTER_NAME"
	helm repo add cdf-tekton https://cdfoundation.github.io/tekton-helm-chart --force-update
	helm dependency build "$ROOT_DIR/install/helm/openriti-tekton-module"
	if ! kubectl --context "$KUBE_CONTEXT" get namespace "$TEKTON_WORKFLOW_NAMESPACE" >/dev/null 2>&1; then
		kubectl --context "$KUBE_CONTEXT" create namespace "$TEKTON_WORKFLOW_NAMESPACE"
	fi
	helm upgrade --install tekton-adapter "$ROOT_DIR/install/helm/openriti-tekton-module" \
	--namespace "$WP_NAMESPACE" --create-namespace \
	--kube-context "$KUBE_CONTEXT" \
	--set engine.namespace="$WP_NAMESPACE" \
	--set fullnameOverride=tekton-adapter \
	--set image.repository=ghcr.io/openriti/tekton-module-adapter \
	--set image.tag=latest-dev \
	--set image.pullPolicy=IfNotPresent \
	--set "tekton.tasks.namespaces[0]=${TEKTON_WORKFLOW_NAMESPACE}" \
	--wait --timeout 10m
	kubectl --context "$KUBE_CONTEXT" rollout restart deployment/tekton-adapter -n "$WP_NAMESPACE"
	kubectl --context "$KUBE_CONTEXT" rollout status deployment/tekton-adapter -n "$WP_NAMESPACE" --timeout=5m
fi

if [[ "$RUN_GITHUB_ACTIONS" == true ]]; then
	make docker.build.github-actions-module-adapter TAG=latest-dev IMAGE_REPO_PREFIX=ghcr.io/openriti
	k3d image import "$GITHUB_ACTIONS_ADAPTER_IMAGE" --cluster "$CLUSTER_NAME"
	kubectl --context "$KUBE_CONTEXT" create secret generic "$GITHUB_ACTIONS_SECRET_NAME" \
		--namespace "$WP_NAMESPACE" \
		--from-literal="GITHUB_APP_ID=$GITHUB_ACTIONS_APP_ID" \
		--from-literal="GITHUB_INSTALLATION_ID=$GITHUB_ACTIONS_INSTALLATION_ID" \
		--from-file="GITHUB_PRIVATE_KEY=$GITHUB_ACTIONS_PRIVATE_KEY_PATH" \
		--dry-run=client -o yaml |
		kubectl --context "$KUBE_CONTEXT" apply -f -
	helm upgrade --install github-actions-adapter "$ROOT_DIR/install/helm/openriti-github-actions-module" \
		--namespace "$WP_NAMESPACE" --create-namespace \
		--kube-context "$KUBE_CONTEXT" \
		--set fullnameOverride=github-actions-adapter \
		--set image.repository=ghcr.io/openriti/github-actions-module-adapter \
		--set image.tag=latest-dev \
		--set image.pullPolicy=IfNotPresent \
		--set-string "adapter.apiURL=$GITHUB_ACTIONS_API_URL" \
		--set "adapter.secretRefs[0]=$GITHUB_ACTIONS_SECRET_NAME" \
		--wait --timeout 5m
	kubectl --context "$KUBE_CONTEXT" rollout restart deployment/github-actions-adapter -n "$WP_NAMESPACE"
	kubectl --context "$KUBE_CONTEXT" rollout status deployment/github-actions-adapter -n "$WP_NAMESPACE" --timeout=5m
fi

if [[ "$RUN_ARGO" == true ]]; then
	kubectl --context "$KUBE_CONTEXT" apply \
		-f "$ROOT_DIR/samples/getting-started/workflow-engines/argo.yaml"
fi
if [[ "$RUN_TEKTON" == true ]]; then
	kubectl --context "$KUBE_CONTEXT" apply \
		-f "$ROOT_DIR/samples/getting-started/workflow-engines/tekton.yaml"
fi
if [[ "$RUN_GITHUB_ACTIONS" == true ]]; then
	kubectl --context "$KUBE_CONTEXT" apply \
		-f "$ROOT_DIR/samples/getting-started/workflow-engines/github-actions.yaml"
fi

if [[ "$RUN_TEKTON" == true ]]; then
echo "Waiting for Tekton AdapterHealthy=True..."
if ! kubectl --context "$KUBE_CONTEXT" wait --for=condition=AdapterHealthy=True cwe/tekton --timeout=2m; then
	kubectl --context "$KUBE_CONTEXT" get cwe tekton -o yaml
	echo "Tekton CWE did not become healthy." >&2
	exit 1
fi

tekton_capabilities="$(kubectl --context "$KUBE_CONTEXT" get cwe tekton -o jsonpath='{.status.capabilities}')"
if [[ "$tekton_capabilities" != *logs* ]]; then
	echo "Tekton adapter did not advertise the logs capability: ${tekton_capabilities:-<empty>}" >&2
	exit 1
fi
fi

if [[ "$RUN_GITHUB_ACTIONS" == true ]]; then
	echo "Waiting for GitHub Actions AdapterHealthy=True..."
	if ! kubectl --context "$KUBE_CONTEXT" wait --for=condition=AdapterHealthy=True cwe/github-actions --timeout=2m; then
		kubectl --context "$KUBE_CONTEXT" get cwe github-actions -o yaml
		kubectl --context "$KUBE_CONTEXT" logs deployment/github-actions-adapter -n "$WP_NAMESPACE" --all-containers=true --tail=200 || true
		echo "GitHub Actions CWE did not become healthy." >&2
		exit 1
	fi
	github_actions_capabilities="$(kubectl --context "$KUBE_CONTEXT" get cwe github-actions -o jsonpath='{.status.capabilities}')"
	if [[ "$github_actions_capabilities" != *logs* ]]; then
		echo "GitHub Actions adapter did not advertise the logs capability: ${github_actions_capabilities:-<empty>}" >&2
		exit 1
	fi
fi

wait_for_condition() {
	local expected="$1"
	kubectl --context "$KUBE_CONTEXT" wait \
		--for="condition=AdapterHealthy=${expected}" cwe/argo --timeout=2m
}

if [[ "$RUN_ARGO" == true ]]; then
echo "Waiting for AdapterHealthy=True..."
if ! wait_for_condition True; then
	kubectl --context "$KUBE_CONTEXT" get cwe argo -o yaml
	echo "CWE did not become healthy. Check the workflow plane agent and controller logs." >&2
	exit 1
fi

kubectl --context "$KUBE_CONTEXT" get cwe argo -o yaml
capabilities="$(kubectl --context "$KUBE_CONTEXT" get cwe argo -o jsonpath='{.status.capabilities}')"
if [[ "$capabilities" != *logs* ]]; then
	echo "Argo adapter did not advertise the logs capability: ${capabilities:-<empty>}" >&2
	exit 1
fi

fi

print_failure_diagnostics() {
	local status=$?
	if [[ "$TEKTON_COMPONENT_WORKFLOW_OVERRIDE" == true ]]; then
		sed -e 's/name: dockerfile-builder/name: dockerfile-builder-tekton/g' \
			-e '/^---$/,$d' "$ROOT_DIR/samples/from-source/services/go-docker-greeter/greeting-service.yaml" |
			kubectl --context "$KUBE_CONTEXT" apply -f - \
			>/dev/null 2>&1 || true
	fi
	if ((status != 0)); then
		echo "Workflow engine smoke test failed. Collecting diagnostics..." >&2
		kubectl --context "$KUBE_CONTEXT" logs deployment/controller-manager -n "$CP_NAMESPACE" --all-containers=true --tail=200 >&2 || true
		if [[ "$RUN_GITHUB_ACTIONS" == true ]]; then
			if [[ -n "$GITHUB_ACTIONS_RUN_NAME" ]]; then
				kubectl --context "$KUBE_CONTEXT" get workflowrun "$GITHUB_ACTIONS_RUN_NAME" -n "$RUN_NAMESPACE" -o yaml >&2 || true
			else
				echo "GitHub Actions WorkflowRun was not submitted; failure occurred before its name was assigned." >&2
			fi
			kubectl --context "$KUBE_CONTEXT" logs deployment/github-actions-adapter -n "$WP_NAMESPACE" --all-containers=true --tail=200 >&2 || true
			kubectl --context "$KUBE_CONTEXT" get cwe github-actions -o yaml >&2 || true
		fi
		if [[ "$RUN_ARGO" == true ]]; then
			kubectl --context "$KUBE_CONTEXT" get workflowrun "$RUN_NAME" -n "$RUN_NAMESPACE" -o yaml >&2 || true
			kubectl --context "$KUBE_CONTEXT" get clusterworkflow dockerfile-builder -o yaml >&2 || true
			kubectl --context "$KUBE_CONTEXT" get workflow "$run_reference" -n "$WP_NAMESPACE" -o yaml >&2 || true
			kubectl --context "$KUBE_CONTEXT" logs deployment/argo-adapter -n "$WP_NAMESPACE" --all-containers=true --tail=200 >&2 || true
		fi
		if [[ "$RUN_TEKTON" == true ]]; then
			kubectl --context "$KUBE_CONTEXT" get workflowrun "$TEKTON_RUN_NAME" -n "$RUN_NAMESPACE" -o yaml >&2 || true
			kubectl --context "$KUBE_CONTEXT" get clusterworkflow dockerfile-builder-tekton -o yaml >&2 || true
			kubectl --context "$KUBE_CONTEXT" logs deployment/tekton-adapter -n "$WP_NAMESPACE" --all-containers=true --tail=200 >&2 || true
			kubectl --context "$KUBE_CONTEXT" get pipelineruns,taskruns -A -o yaml >&2 || true
			kubectl --context "$KUBE_CONTEXT" logs deployment/tekton-pipelines-controller -n "$WP_NAMESPACE" --all-containers=true --tail=200 >&2 || true
		fi
	fi
	if [[ -n "$PORT_FORWARD_PID" ]]; then
		kill "$PORT_FORWARD_PID" >/dev/null 2>&1 || true
	fi
	if [[ -n "$GITHUB_ACTIONS_PORT_FORWARD_PID" ]]; then
		kill "$GITHUB_ACTIONS_PORT_FORWARD_PID" >/dev/null 2>&1 || true
	fi
	exit "$status"
}
trap 'status=$?; echo "Command failed at line ${LINENO}: ${BASH_COMMAND}" >&2; exit "$status"' ERR
trap print_failure_diagnostics EXIT

# Apply the selected getting-started CI workflow resources.
suffix="$(date +%s)"
RUN_NAME="greeting-service-build-01"
TEKTON_RUN_NAME="adapter-tekton-${suffix}"
if [[ "$RUN_ARGO" == true ]]; then
	kubectl --context "$KUBE_CONTEXT" apply -R -f "$ROOT_DIR/samples/getting-started/ci-workflows/argo"
fi
if [[ "$RUN_TEKTON" == true ]]; then
	kubectl --context "$KUBE_CONTEXT" apply -R -f "$ROOT_DIR/samples/getting-started/ci-workflows/tekton"
fi
if [[ "$RUN_GITHUB_ACTIONS" == true ]]; then
	kubectl --context "$KUBE_CONTEXT" apply -f "$ROOT_DIR/samples/getting-started/ci-workflows/github-actions/adapter-smoke-test.yaml"
fi
kubectl --context "$KUBE_CONTEXT" apply -f "$ROOT_DIR/samples/getting-started/component-types/service.yaml"

suffix="$(date +%s)"
RUN_NAME="greeting-service-build-${suffix}"
TEKTON_RUN_NAME="adapter-tekton-${suffix}"
if [[ "$RUN_ARGO" == true ]]; then
	echo "Starting the go-docker-greeter sample WorkflowRun with the Argo ClusterWorkflow..."
	sed "s/name: greeting-service-build-01/name: ${RUN_NAME}/" \
		"$ROOT_DIR/samples/from-source/services/go-docker-greeter/greeting-service.yaml" |
		kubectl --context "$KUBE_CONTEXT" apply -f -
fi

if [[ "$RUN_TEKTON" == true ]]; then
echo "Starting the go-docker-greeter sample WorkflowRun with the Tekton ClusterWorkflow..."
TEKTON_COMPONENT_WORKFLOW_OVERRIDE=true
sed \
	-e "s/name: greeting-service-build-01/name: ${TEKTON_RUN_NAME}/" \
	-e 's/name: dockerfile-builder/name: dockerfile-builder-tekton/g' \
	"$ROOT_DIR/samples/from-source/services/go-docker-greeter/greeting-service.yaml" |
	kubectl --context "$KUBE_CONTEXT" apply -f -

echo "Verifying the Tekton WorkflowRun is submitted to Tekton..."
kubectl --context "$KUBE_CONTEXT" wait --for=jsonpath='{.status.runReference.name}' \
	"workflowrun/${TEKTON_RUN_NAME}" -n "$RUN_NAMESPACE" --timeout=5m || true
tekton_run_reference="$(kubectl --context "$KUBE_CONTEXT" get workflowrun "$TEKTON_RUN_NAME" -n "$RUN_NAMESPACE" \
	-o jsonpath='{.status.runReference.name}' 2>/dev/null || true)"
if [[ ! "$tekton_run_reference" =~ ^oc-[0-9a-f]{32}$ ]]; then
	kubectl --context "$KUBE_CONTEXT" get workflowrun "$TEKTON_RUN_NAME" -n "$RUN_NAMESPACE" -o yaml
	echo "Tekton WorkflowRun did not receive an adapter run reference." >&2
	exit 1
fi
if [[ "$RUN_ARGO" == true ]]; then
	sed '/^---$/,$d' "$ROOT_DIR/samples/from-source/services/go-docker-greeter/greeting-service.yaml" |
		kubectl --context "$KUBE_CONTEXT" apply -f -
else
	sed -e 's/name: dockerfile-builder/name: dockerfile-builder-tekton/g' \
		-e '/^---$/,$d' "$ROOT_DIR/samples/from-source/services/go-docker-greeter/greeting-service.yaml" |
		kubectl --context "$KUBE_CONTEXT" apply -f -
fi
TEKTON_COMPONENT_WORKFLOW_OVERRIDE=false
fi

if [[ "$RUN_GITHUB_ACTIONS" == true ]]; then
	GITHUB_ACTIONS_RUN_NAME="github-actions-smoke-${suffix}"
	GITHUB_ACTIONS_MESSAGE="openriti local adapter smoke test ${suffix}"
	echo "Starting a WorkflowRun that dispatches ${GITHUB_ACTIONS_OWNER}/${GITHUB_ACTIONS_REPOSITORY}:${GITHUB_ACTIONS_WORKFLOW}..."
	kubectl --context "$KUBE_CONTEXT" apply -f - <<EOF
apiVersion: openriti.dev/v1alpha1
kind: WorkflowRun
metadata:
  name: ${GITHUB_ACTIONS_RUN_NAME}
  namespace: ${RUN_NAMESPACE}
spec:
  workflow:
    kind: ClusterWorkflow
    name: github-actions-adapter-smoke-test
    parameters:
      owner: "${GITHUB_ACTIONS_OWNER}"
      repository: "${GITHUB_ACTIONS_REPOSITORY}"
      workflow: "${GITHUB_ACTIONS_WORKFLOW}"
      ref: "${GITHUB_ACTIONS_REF}"
      smokeMessage: "${GITHUB_ACTIONS_MESSAGE}"
EOF
	echo "Waiting for the GitHub Actions WorkflowRun to complete..."
	if ! kubectl --context "$KUBE_CONTEXT" wait --for=condition=WorkflowCompleted=True \
		"workflowrun/${GITHUB_ACTIONS_RUN_NAME}" -n "$RUN_NAMESPACE" --timeout=15m; then
		kubectl --context "$KUBE_CONTEXT" get workflowrun "$GITHUB_ACTIONS_RUN_NAME" -n "$RUN_NAMESPACE" -o yaml
		echo "GitHub Actions WorkflowRun did not complete before timeout." >&2
		exit 1
	fi
	github_actions_state="$(kubectl --context "$KUBE_CONTEXT" get workflowrun "$GITHUB_ACTIONS_RUN_NAME" -n "$RUN_NAMESPACE" \
		-o jsonpath='{.status.conditions[?(@.type=="WorkflowCompleted")].reason}')"
	if [[ "$github_actions_state" != "WorkflowSucceeded" ]]; then
		kubectl --context "$KUBE_CONTEXT" get workflowrun "$GITHUB_ACTIONS_RUN_NAME" -n "$RUN_NAMESPACE" -o yaml
		echo "GitHub Actions WorkflowRun ended with state ${github_actions_state}." >&2
		exit 1
	fi
	GITHUB_ACTIONS_RUN_REF="$(kubectl --context "$KUBE_CONTEXT" get workflowrun "$GITHUB_ACTIONS_RUN_NAME" -n "$RUN_NAMESPACE" \
		-o jsonpath='{.status.runReference.name}')"
	if [[ -z "$GITHUB_ACTIONS_RUN_REF" ]]; then
		echo "GitHub Actions WorkflowRun did not receive an adapter run reference." >&2
		exit 1
	fi
	github_actions_task="$(kubectl --context "$KUBE_CONTEXT" get workflowrun "$GITHUB_ACTIONS_RUN_NAME" -n "$RUN_NAMESPACE" \
		-o jsonpath='{.status.tasks[0].name}')"
	if [[ -z "$github_actions_task" ]]; then
		echo "GitHub Actions adapter did not report a task for the completed run." >&2
		exit 1
	fi
	kubectl --context "$KUBE_CONTEXT" get workflowrun "$GITHUB_ACTIONS_RUN_NAME" -n "$RUN_NAMESPACE" -o wide
	echo "WorkflowRun received adapter runRef ${GITHUB_ACTIONS_RUN_REF} and task ${github_actions_task}."

	echo "Port-forwarding the GitHub Actions adapter and checking run logs..."
	github_actions_port_forward_log="${TMPDIR:-/tmp}/openriti-github-actions-adapter-port-forward.log"
	kubectl --context "$KUBE_CONTEXT" port-forward -n "$WP_NAMESPACE" service/github-actions-adapter 18081:8080 \
		>"$github_actions_port_forward_log" 2>&1 &
	GITHUB_ACTIONS_PORT_FORWARD_PID=$!
	for ((i = 0; i < 30; i++)); do
		if curl -fsS http://127.0.0.1:18081/healthz >/dev/null 2>&1; then
			break
		fi
		sleep 1
	done
	if ! curl -fsS http://127.0.0.1:18081/healthz >/dev/null; then
		cat "$github_actions_port_forward_log" >&2 || true
		echo "Could not reach the GitHub Actions adapter through kubectl port-forward." >&2
		exit 1
	fi
	github_actions_log_response="$(curl -fsS -X POST -H 'Content-Type: application/json' -d '{}' \
		"http://127.0.0.1:18081/api/v1alpha1/workflow-runs/${GITHUB_ACTIONS_RUN_REF}/logs/query")"
	echo "GitHub Actions adapter logs response: ${github_actions_log_response}"
	if [[ "$github_actions_log_response" != *"${GITHUB_ACTIONS_MESSAGE}"* ]]; then
		echo "Expected smoke-test message was not present in GitHub Actions adapter logs." >&2
		exit 1
	fi
	echo "GitHub Actions engine adapter smoke test passed."
fi

if [[ "$RUN_ARGO" == true ]]; then
run_reference="$(kubectl --context "$KUBE_CONTEXT" get workflowrun "$RUN_NAME" -n "$RUN_NAMESPACE" \
	-o jsonpath='{.status.runReference.name}')"
if [[ ! "$run_reference" =~ ^oc-[0-9a-f]{32}$ ]]; then
	echo "Expected an opaque adapter runRef, got: ${run_reference:-<empty>}" >&2
	exit 1
fi
kubectl --context "$KUBE_CONTEXT" wait --for=jsonpath='{.status.tasks[0].name}' \
	"workflowrun/${RUN_NAME}" -n "$RUN_NAMESPACE" --timeout=5m || true
task_name="$(kubectl --context "$KUBE_CONTEXT" get workflowrun "$RUN_NAME" -n "$RUN_NAMESPACE" \
	-o jsonpath='{.status.tasks[0].name}')"
if [[ -z "$task_name" ]]; then
	echo "WorkflowRun reported no task status from the adapter." >&2
	exit 1
fi
echo "Argo WorkflowRun has adapter runRef ${run_reference}."
echo "Adapter status reported task ${task_name}."

wait_for_argo_phase() {
	local expected="$1"
	local attempts="${2:-120}"
	local current=""
	for ((i = 0; i < attempts; i++)); do
		current="$(kubectl --context "$KUBE_CONTEXT" get workflow "$run_reference" -n "$WP_NAMESPACE" \
			-o jsonpath='{.status.phase}' 2>/dev/null || true)"
		if [[ "$current" == "$expected" || ( "$expected" == "Running" && "$current" == "Succeeded" ) ]]; then
			return 0
		fi
		if [[ "$current" == "Failed" || "$current" == "Error" ]]; then
			kubectl --context "$KUBE_CONTEXT" get workflow "$run_reference" -n "$WP_NAMESPACE" -o yaml
			return 1
		fi
		if ((i % 12 == 0)); then
			echo "Waiting for Argo Workflow ${run_reference} phase=${expected}; current status: ${current:-not reported}"
		fi
		sleep 5
	done
	return 1
}

echo "Verifying the generated Argo Workflow ${run_reference} starts correctly..."
if ! wait_for_argo_phase Running; then
	kubectl --context "$KUBE_CONTEXT" get workflow "$run_reference" -n "$WP_NAMESPACE" -o yaml || true
	echo "Generated Argo Workflow did not reach Running or Succeeded." >&2
	exit 1
fi
kubectl --context "$KUBE_CONTEXT" get workflow "$run_reference" -n "$WP_NAMESPACE" -o wide

# Query logs from the advertised adapter capability and assert the Argo task
# pod emitted logs. Print the response for local troubleshooting.
echo "Port-forwarding the adapter and querying task logs..."
port_forward_log="${TMPDIR:-/tmp}/openriti-argo-adapter-port-forward.log"
kubectl --context "$KUBE_CONTEXT" port-forward -n "$WP_NAMESPACE" service/argo-adapter 18080:8080 \
	>"$port_forward_log" 2>&1 &
PORT_FORWARD_PID=$!
for ((i = 0; i < 30; i++)); do
	if curl -fsS http://127.0.0.1:18080/healthz >/dev/null 2>&1; then
		break
	fi
	sleep 1
done
if ! curl -fsS http://127.0.0.1:18080/healthz >/dev/null; then
	cat "$port_forward_log" >&2 || true
	echo "Could not reach the Argo adapter through kubectl port-forward." >&2
	exit 1
fi

log_response=""
for ((i = 0; i < 30; i++)); do
	log_response="$(curl -fsS -X POST -H 'Content-Type: application/json' -d '{}' \
		"http://127.0.0.1:18080/api/v1alpha1/workflow-runs/${run_reference}/logs/query")" || true
	if [[ "$log_response" == *'"message"'* ]]; then
		break
	fi
	sleep 2
done
echo "Adapter logs response: ${log_response:-<empty>}"
if [[ "$log_response" != *'"message"'* ]]; then
	echo "Adapter logs did not return any task log entries." >&2
	exit 1
fi
echo "Argo engine adapter smoke test passed."

fi

if [[ "$RUN_TEKTON" == true ]]; then
echo "Waiting for Tekton WorkflowRun ${TEKTON_RUN_NAME} to complete..."
if ! kubectl --context "$KUBE_CONTEXT" wait --for=condition=WorkflowCompleted=True \
	"workflowrun/${TEKTON_RUN_NAME}" -n "$RUN_NAMESPACE" --timeout=15m; then
	kubectl --context "$KUBE_CONTEXT" get workflowrun "$TEKTON_RUN_NAME" -n "$RUN_NAMESPACE" -o yaml
	kubectl --context "$KUBE_CONTEXT" get pipelinerun "$tekton_run_reference" -n "$TEKTON_WORKFLOW_NAMESPACE" -o yaml || true
	echo "Tekton WorkflowRun did not complete before timeout." >&2
	exit 1
fi
tekton_state="$(kubectl --context "$KUBE_CONTEXT" get workflowrun "$TEKTON_RUN_NAME" -n "$RUN_NAMESPACE" \
	-o jsonpath='{.status.conditions[?(@.type=="WorkflowCompleted")].reason}')"
if [[ "$tekton_state" != "WorkflowSucceeded" ]]; then
	kubectl --context "$KUBE_CONTEXT" get pipelinerun "$tekton_run_reference" -n "$TEKTON_WORKFLOW_NAMESPACE" -o yaml || true
	echo "Tekton PipelineRun ended with state ${tekton_state}." >&2
	exit 1
fi
kubectl --context "$KUBE_CONTEXT" get workflowrun "$TEKTON_RUN_NAME" -n "$RUN_NAMESPACE" -o wide
echo "Tekton engine adapter smoke test passed."

fi

if [[ "$FAILURE_CYCLE" == true && "$RUN_ARGO" == true ]]; then
	echo "Scaling down the adapter to check failure status..."
	kubectl --context "$KUBE_CONTEXT" scale deployment/argo-adapter \
		-n "$WP_NAMESPACE" --replicas=0
	if ! wait_for_condition False; then
		kubectl --context "$KUBE_CONTEXT" scale deployment/argo-adapter \
			-n "$WP_NAMESPACE" --replicas=1 || true
		kubectl --context "$KUBE_CONTEXT" get cwe argo -o yaml
		echo "CWE did not report AdapterHealthy=False after scaling down the adapter." >&2
		exit 1
	fi

	echo "Restoring the adapter and checking recovery..."
	kubectl --context "$KUBE_CONTEXT" scale deployment/argo-adapter \
		-n "$WP_NAMESPACE" --replicas=1
	kubectl --context "$KUBE_CONTEXT" rollout status deployment/argo-adapter \
		-n "$WP_NAMESPACE" --timeout=5m
	if ! wait_for_condition True; then
		kubectl --context "$KUBE_CONTEXT" get cwe argo -o yaml
		echo "CWE did not return to AdapterHealthy=True after adapter recovery." >&2
		exit 1
	fi
	kubectl --context "$KUBE_CONTEXT" get cwe argo -o yaml
fi

echo "Workflow engine adapter checks passed."
