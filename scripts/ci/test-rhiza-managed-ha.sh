#!/bin/sh
set -eu

repo_root=$(CDPATH= cd "$(dirname "$0")/../.." && pwd -P)
ha_dir="$repo_root/deploy/kubernetes/ha"
tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/yeoul-ha-test.XXXXXX")
trap 'rm -rf "$tmpdir"' EXIT HUP INT TERM

fail() {
	printf 'test-rhiza-managed-ha: %s\n' "$*" >&2
	exit 1
}

assert_contains() {
	name=$1
	needle=$2
	printf '%s\n' "$rendered" | grep -F -- "$needle" >/dev/null || fail "$name missing: $needle"
}

assert_not_contains() {
	name=$1
	needle=$2
	if printf '%s\n' "$rendered" | grep -F -- "$needle" >/dev/null; then
		fail "$name must not contain: $needle"
	fi
}

command -v kubectl >/dev/null 2>&1 || fail "kubectl is required"
rendered=$(kubectl kustomize "$ha_dir")

assert_contains "RhizaCluster" "kind: RhizaCluster"
assert_contains "graph application protocol" "applicationProtocol: rhiza-managed-request-graph-append-only/v1"
assert_contains "three voters" "voterCount: 3"
assert_contains "external replica mode" "replicas: 3"
assert_contains "automatic recovery default" 'automaticRecovery: "OFF"'
assert_contains "orphan deletion policy" "deletionPolicy: Orphan"
assert_contains "HA image override" "registry.example.invalid/yeoul@sha256:REPLACE_WITH_HA_IMAGE_DIGEST"
assert_contains "client service port" "port: 80"
assert_contains "client target port" "targetPort: 8080"
assert_contains "peer headless service" "clusterIP: None"
assert_contains "peer publishing" "publishNotReadyAddresses: true"
assert_contains "voter PDB" "minAvailable: 2"
assert_contains "generation selector" 'rhiza.mrchypark.dev/generation: "0"'

for kind in Deployment StatefulSet PersistentVolumeClaim; do
	assert_not_contains "standalone $kind" "kind: $kind"
done
assert_not_contains "PVC volume" "persistentVolumeClaim"
if printf '%s\n' "$rendered" | grep -Eq '^[[:space:]]+namespace:'; then
	fail "base must be namespace-agnostic"
fi

namespaced=$(kubectl kustomize "$ha_dir/overlays/example")
printf '%s\n' "$namespaced" | grep -F -- "namespace: yeoul-ha-example" >/dev/null || \
	fail "example overlay did not render a concrete namespace"

if [ "${YEOUL_HA_KIRI_LAB:-0}" = "1" ]; then
	lab_namespace=${YEOUL_HA_KIRI_NAMESPACE:-}
	lab_profile=${YEOUL_HA_PROFILE:-}
	lab_image=${YEOUL_HA_IMAGE:-}
	case "$lab_namespace" in
		yeoul-ha-lab-*) ;;
		*) fail "YEOUL_HA_KIRI_NAMESPACE must start with yeoul-ha-lab-" ;;
	esac
	[ -r "$lab_profile" ] || fail "YEOUL_HA_PROFILE must name a private runtime profile"
	case "$lab_image" in
		*@sha256:*) ;;
		*) fail "YEOUL_HA_IMAGE must be pinned by sha256 digest" ;;
	esac
	kiri k8s status 2>/dev/null | grep -F 'Kubernetes: running' >/dev/null || fail "kiri Kubernetes is not running"
	kubectl get crd rhizaclusters.rhiza.mrchypark.dev >/dev/null || fail "Rhiza v1alpha2 CRD is not installed"
	kubectl get namespace "$lab_namespace" >/dev/null || fail "lab namespace does not exist"
	kubectl -n "$lab_namespace" get deployment rhiza-operator >/dev/null || fail "operator is not installed in the lab namespace"
	kubectl -n "$lab_namespace" get serviceaccount rhiza-managed-host >/dev/null || fail "managed-host ServiceAccount is not installed"
	for resource in \
		rhizacluster/yeoul service/yeoul service/yeoul-peer poddisruptionbudget/yeoul-voters \
		secret/yeoul-runtime; do
		if kubectl -n "$lab_namespace" get "$resource" >/dev/null 2>&1; then
			fail "lab namespace already contains $resource; refusing to overwrite shared state"
		fi
	done

	lab_dir=$(mktemp -d "$ha_dir/overlays/.kiri-lab.XXXXXX")
	lab_image_name=${lab_image%@*}
	lab_image_digest=${lab_image#*@}
	cleanup_lab() {
		kubectl -n "$lab_namespace" delete -k "$lab_dir" --ignore-not-found >/dev/null 2>&1 || true
		kubectl -n "$lab_namespace" delete secret yeoul-runtime --ignore-not-found >/dev/null 2>&1 || true
		rm -rf "$lab_dir"
	}
	trap 'cleanup_lab; rm -rf "$tmpdir"' EXIT HUP INT TERM
	cat >"$lab_dir/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../../base
namespace: $lab_namespace
images:
  - name: yeoul-ha
    newName: $lab_image_name
    digest: $lab_image_digest
EOF
	kubectl -n "$lab_namespace" create secret generic yeoul-runtime \
		--from-file=runtime.json="$lab_profile" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
	kubectl apply --validate=strict -k "$lab_dir" >/dev/null

	attempt=0
	while [ "$attempt" -lt 120 ]; do
		count=$(kubectl -n "$lab_namespace" get pods -l rhiza.mrchypark.dev/generation=0 -o name 2>/dev/null | wc -l | tr -d ' ')
		[ "$count" = "3" ] && break
		attempt=$((attempt + 1))
		sleep 5
	done
	[ "${count:-0}" = "3" ] || fail "managed cluster did not produce three Pods"
	kubectl -n "$lab_namespace" wait --for=condition=Ready pod \
		-l rhiza.mrchypark.dev/generation=0 --timeout=10m >/dev/null
	for pod in $(kubectl -n "$lab_namespace" get pods -l rhiza.mrchypark.dev/generation=0 -o name); do
		kubectl -n "$lab_namespace" exec "$pod" -- /usr/local/bin/rhiza-ha-init check-ready \
			--runtime-profile /etc/rhiza/managed/runtime.json >/dev/null
	done
	printf 'kiri lab passed in isolated namespace %s\n' "$lab_namespace"
else
	printf 'manifest contract passed; set YEOUL_HA_KIRI_LAB=1 for the opt-in namespace lab\n'
fi
