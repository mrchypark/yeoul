#!/bin/sh
set -eu
umask 077

CDPATH=
export CDPATH
repo_root=$(cd "$(dirname "$0")/../.." && pwd -P)
ha_dir="$repo_root/deploy/kubernetes/ha"
tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/yeoul-ha-test.XXXXXX")
trap_status=0
trap 'trap_status=$?; rm -rf "$tmpdir"; exit "$trap_status"' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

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

assert_count() {
	name=$1
	needle=$2
	expected=$3
	actual=$(printf '%s\n' "$rendered" | grep -F -c -- "$needle" || true)
	[ "$actual" = "$expected" ] || fail "$name expected $expected occurrence(s) of '$needle', found $actual"
}

command -v kubectl >/dev/null 2>&1 || fail "kubectl is required"
rendered=$(kubectl kustomize "$ha_dir")

assert_contains "RhizaCluster" "kind: RhizaCluster"
assert_contains "graph application protocol" "applicationProtocol: rhiza-managed-request-graph-append-only/v1"
assert_contains "external replica mode" "replicas: 3"
assert_contains "runtime profile reference" "runtimeProfileRef:"
assert_contains "runtime profile name" "name: yeoul-runtime"
assert_not_contains "removed legacy voterCount" "voterCount:"
assert_contains "automatic recovery default" 'automaticRecovery: "OFF"'
assert_contains "orphan deletion policy" "deletionPolicy: Orphan"
assert_contains "HA image override" "registry.example.invalid/yeoul@sha256:REPLACE_WITH_HA_IMAGE_DIGEST"

assert_contains "embedded application command" "/yeould"
assert_contains "managed mode argument" "--managed"
assert_contains "main listener argument" "0.0.0.0:8080"
assert_contains "health listener argument" "0.0.0.0:8081"
assert_contains "http container port" "containerPort: 8080"
assert_contains "peer QUIC container port" "containerPort: 9000"
assert_contains "peer QUIC port name" "name: peer-quic"
assert_contains "peer QUIC protocol" "protocol: UDP"
assert_contains "HTTP readiness path" "path: /readyz"
assert_contains "HTTP readiness health port" "port: 8081"
assert_contains "HTTP readiness period" "periodSeconds: 5"
assert_contains "HTTP readiness timeout" "timeoutSeconds: 2"
assert_contains "HTTP readiness success threshold" "successThreshold: 1"
assert_contains "HTTP readiness failure threshold" "failureThreshold: 3"
assert_count "embedded application command block" "command:" 1
assert_count "HTTP readiness probe" "readinessProbe:" 1
assert_count "HTTP readiness probe method" "httpGet:" 1

assert_not_contains "reference-host main command" "rhiza-ha-init"
assert_not_contains "reference-host serve command" "serve-managed-sql"
assert_count "client Service" "kind: Service" 1
assert_not_contains "static peer Service" "yeoul-peer"
assert_not_contains "headless peer Service" "clusterIP: None"
assert_not_contains "peer Service publish policy" "publishNotReadyAddresses:"
assert_count "no static PDB" "kind: PodDisruptionBudget" 0
assert_not_contains "static PDB budget" "minAvailable: 2"
assert_contains "client service port" "port: 80"
assert_contains "client target port" "targetPort: 8080"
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
printf '%s\n' "$namespaced" | grep -F -- "/yeould" >/dev/null || \
	fail "example overlay lost the embedded application command"
printf '%s\n' "$namespaced" | grep -F -- "port: 8081" >/dev/null || \
	fail "example overlay lost the health readiness probe"

guarded=$(kubectl kustomize "$ha_dir/overlays/guarded")
for field in 'automaticRecovery: A' 'path: /health/ready' 'port: 8080' 'name: YEOUL_HTTP_TOKEN' 'name: yeoul-client'; do
	printf '%s\n' "$guarded" | grep -F -- "$field" >/dev/null || fail "guarded overlay missing $field"
done
if printf '%s\n' "$guarded" | grep -q '^kind: Service$'; then
	fail "guarded overlay must not overwrite the operator-managed Service selector"
fi

if [ "${YEOUL_HA_KIRI_LAB:-0}" = "1" ]; then
	command -v jq >/dev/null 2>&1 || fail "jq is required for the opt-in Kiri lab"
	command -v curl >/dev/null 2>&1 || fail "curl is required for the opt-in Kiri lab"

	lab_namespace=${YEOUL_HA_KIRI_NAMESPACE:-}
	lab_profile=${YEOUL_HA_PROFILE:-}
	lab_image=${YEOUL_HA_IMAGE:-}
	lab_context=${YEOUL_HA_KUBECTL_CONTEXT:-}

	case "$lab_namespace" in
		yeoul-ha-lab-*) ;;
		*) fail "YEOUL_HA_KIRI_NAMESPACE must start with yeoul-ha-lab-" ;;
	esac
	[ -f "$lab_profile" ] && [ -r "$lab_profile" ] || fail "YEOUL_HA_PROFILE must name a readable private runtime profile"
	case "$lab_image" in
		*@sha256:*) ;;
		*) fail "YEOUL_HA_IMAGE must be pinned by sha256 digest" ;;
	esac
	[ -n "$lab_context" ] || fail "YEOUL_HA_KUBECTL_CONTEXT must select the isolated Kubernetes context"

	lab_image_name=${lab_image%@*}
	lab_image_digest=${lab_image#*@}
	case "$lab_image_name" in
		""|*@*) fail "YEOUL_HA_IMAGE must be an image reference with one digest" ;;
	esac
	case "$lab_image_digest" in
		sha256:*) ;;
		*) fail "YEOUL_HA_IMAGE must be pinned by sha256 digest" ;;
	esac
	lab_digest_hex=${lab_image_digest#sha256:}
	[ "${#lab_digest_hex}" -eq 64 ] || fail "YEOUL_HA_IMAGE digest must contain 64 hexadecimal characters"
	case "$lab_digest_hex" in
		*[!0-9a-f]*) fail "YEOUL_HA_IMAGE digest must be lowercase hexadecimal" ;;
	esac

	rhiza_operator_repository=ghcr.io/mrchypark/rhiza-operator
	rhiza_operator_version=v0.49.1
	rhiza_operator_digest=sha256:22d67207b08f823ea8af599318515c547615377d8687cbb5cdfdd555dfd5be1f

	jq -e '
		.ProfileSecretName == "yeoul-runtime"
		and .ApplicationProtocol == "rhiza-managed-request-graph-append-only/v1"
		and .EvidenceFormat == "rhiza-managed-request-graph-append-only/v1"
		and .PeerPort == 9000
		and (.InitImage | type == "string" and length > 0)
		and .Storage.enable_reconfiguration == true
		and .Storage.objstore_durability == "before-ack"
		and .Storage.local_graph_node_property_indexes == [{"label":"YeoulRecord","property":"key"}]
		and (.Storage.admin_token | type == "string" and length > 0 and (test("[[:space:]]") | not))
	' "$lab_profile" >/dev/null 2>&1 || \
		fail "runtime profile must declare only the YeoulRecord.key Graph index and contain the Yeoul managed contract with a non-whitespace admin token"

	expected_init_image=$(jq -er '.InitImage' "$lab_profile" 2>/dev/null) || \
		fail "runtime profile must contain InitImage"
	case "$expected_init_image" in
		"$rhiza_operator_repository@$rhiza_operator_digest"|"$rhiza_operator_repository:$rhiza_operator_version") ;;
		*) fail "runtime profile InitImage must be $rhiza_operator_repository:$rhiza_operator_version or $rhiza_operator_repository@$rhiza_operator_digest" ;;
	esac

	auth_header="$tmpdir/auth.header"
	lab_token_file="$tmpdir/admin.token"
	jq -jer '.Storage.admin_token' "$lab_profile" >"$lab_token_file" 2>/dev/null || \
		fail "runtime profile is missing Storage.admin_token"
	{
		printf 'Authorization: Bearer '
		cat "$lab_token_file"
		printf '\n'
	} >"$auth_header"
	rm -f "$lab_token_file"

	kctl() { kubectl --context "$lab_context" "$@"; }

	kctl get nodes -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' | \
		grep -qx True || fail "Kubernetes node is not Ready"
	kctl get crd rhizaclusters.rhiza.mrchypark.dev >/dev/null || fail "Rhiza v1alpha2 CRD is not installed"
	kctl get validatingadmissionpolicy rhiza-protect-writer-replicas >/dev/null || \
		fail "Rhiza ValidatingAdmissionPolicy rhiza-protect-writer-replicas is not installed"
	kctl get namespace "$lab_namespace" >/dev/null || fail "lab namespace does not exist"
	kctl -n "$lab_namespace" get deployment rhiza-operator >/dev/null || \
		fail "operator is not installed in the lab namespace"
	kctl -n "$lab_namespace" get serviceaccount rhiza-managed-host >/dev/null || \
		fail "managed-host ServiceAccount is not installed"

	operator_image=$(kctl -n "$lab_namespace" get deployment rhiza-operator \
		-o jsonpath='{range .spec.template.spec.containers[?(@.name=="operator")]}{.image}{end}')
	[ -n "$operator_image" ] || fail "operator Deployment does not define the operator container image"
	case "$operator_image" in
		"$rhiza_operator_repository:$rhiza_operator_version"|"$rhiza_operator_repository@$rhiza_operator_digest") ;;
		*) fail "operator image must be $rhiza_operator_repository:$rhiza_operator_version or $rhiza_operator_repository@$rhiza_operator_digest (found $operator_image)" ;;
	esac
	kctl -n "$lab_namespace" rollout status deployment/rhiza-operator --timeout=2m >/dev/null

	kctl get crd rhizaclusters.rhiza.mrchypark.dev -o json | jq -e '
		[.spec.versions[] | select(.name == "v1alpha2")] as $versions
		| ($versions | length) == 1
			and ($versions[0].schema.openAPIV3Schema.properties.spec.properties | has("replicas"))
			and ($versions[0].schema.openAPIV3Schema.properties.status.properties | has("appliedVoterIDs"))
			and ($versions[0].subresources.scale.specReplicasPath == ".spec.replicas")
			and (($versions[0].schema.openAPIV3Schema.properties.spec.properties | has("voterCount")) | not)
			and ((($versions[0].schema.openAPIV3Schema.properties.spec.required // []) | index("replicas")) != null)
			and ($versions[0].schema.openAPIV3Schema.properties.spec.properties.workload.properties.podTemplate.properties.spec.properties.containers.items.properties | has("command"))
			and ($versions[0].schema.openAPIV3Schema.properties.spec.properties.workload.properties.podTemplate.properties.spec.properties.containers.items.properties | has("args"))
			and ($versions[0].schema.openAPIV3Schema.properties.spec.properties.workload.properties.podTemplate.properties.spec.properties.containers.items.properties | has("readinessProbe"))
	' >/dev/null || fail "Install the matching Rhiza $rhiza_operator_version CRD with /scale, status.appliedVoterIDs, spec.replicas and embedded container fields, without spec.voterCount"

	for resource in \
		rhizacluster/yeoul service/yeoul service/yeoul-peer secret/yeoul-runtime; do
		if kctl -n "$lab_namespace" get "$resource" >/dev/null 2>&1; then
			fail "lab namespace already contains $resource; refusing to overwrite shared state"
		fi
	done
	existing_clusters=$(kctl -n "$lab_namespace" get rhizaclusters.rhiza.mrchypark.dev \
		-o name 2>/dev/null || true)
	[ -z "$existing_clusters" ] || fail "lab namespace already contains a RhizaCluster; use a dedicated namespace"
	existing_services=$(kctl -n "$lab_namespace" get services -o json | \
		jq '[.items[] | select(.spec.selector["rhiza.mrchypark.dev/generation"] == "0")] | length') || \
		fail "could not inspect existing Services"
	[ "$existing_services" = "0" ] || fail "lab namespace already has a generation-zero Service"
	existing_pdbs=$(kctl -n "$lab_namespace" get poddisruptionbudgets \
		-l "rhiza.mrchypark.dev/generation=0" -o name 2>/dev/null || true)
	[ -z "$existing_pdbs" ] || fail "lab namespace already contains a generation-zero PDB"

	lab_apply_started=0
	lab_dir=
	lab_cluster_uid=
	lab_deployment=
	lab_pdb=
	lab_pdb_uid=
	port_forward_pid=
	port_forward_log=
	lab_port=
	lab_base_url=

	stop_port_forward() {
		if [ -n "$port_forward_pid" ]; then
			kill "$port_forward_pid" 2>/dev/null || true
			wait "$port_forward_pid" 2>/dev/null || true
		fi
		port_forward_pid=
		lab_port=
		lab_base_url=
	}

	cleanup_operator_pdb() {
		[ -n "$lab_cluster_uid" ] || return 0
		cleanup_pdb_status=0
		pdb_selector="rhiza.mrchypark.dev/cluster-uid=$lab_cluster_uid,rhiza.mrchypark.dev/generation=0"
		for pdb in $(kctl -n "$lab_namespace" get poddisruptionbudgets \
			-l "$pdb_selector" \
			-o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null || true); do
			case "$pdb" in
				*-pdb) ;;
				*) continue ;;
			esac
			pdb_json=$(kctl -n "$lab_namespace" get poddisruptionbudget "$pdb" \
				-o json 2>/dev/null || true)
			[ -n "$pdb_json" ] || continue
			pdb_uid=$(printf '%s' "$pdb_json" | jq -r '.metadata.uid // ""' 2>/dev/null || true)
			pdb_identity=$(printf '%s' "$pdb_json" | jq -r '
				(.metadata.labels["rhiza.mrchypark.dev/cluster-uid"] // "")
				+ "/" + (.metadata.labels["rhiza.mrchypark.dev/generation"] // "")
			' 2>/dev/null || true)
			[ "$pdb_identity" = "$lab_cluster_uid/0" ] || continue
			if [ -n "$lab_pdb" ] && [ -n "$lab_pdb_uid" ] && \
				[ "$pdb" = "$lab_pdb" ] && [ "$pdb_uid" != "$lab_pdb_uid" ]; then
				continue
			fi
			if ! kctl -n "$lab_namespace" delete poddisruptionbudget "$pdb" \
				--ignore-not-found --wait=true --timeout=1m >/dev/null 2>&1; then
				cleanup_pdb_status=1
			fi
		done
		remaining_pdb=$(kctl -n "$lab_namespace" get poddisruptionbudgets \
			-l "$pdb_selector" -o name 2>/dev/null || true)
		if [ -n "$remaining_pdb" ]; then
			printf 'test-rhiza-managed-ha: operator PDB still present: %s\n' "$remaining_pdb" >&2
			cleanup_pdb_status=1
		fi
		return "$cleanup_pdb_status"
	}

	cleanup_lab() {
		cleanup_failed=0
		stop_port_forward
		if [ "$lab_apply_started" = "1" ]; then
			if [ -z "$lab_cluster_uid" ]; then
				lab_cluster_uid=$(kctl -n "$lab_namespace" get rhizacluster yeoul \
					-o jsonpath='{.metadata.uid}' 2>/dev/null || true)
			fi
			if ! kctl -n "$lab_namespace" delete rhizacluster yeoul --ignore-not-found \
				--wait=true --timeout=2m >/dev/null 2>&1; then
				cleanup_failed=1
			fi
			if ! kctl -n "$lab_namespace" delete service yeoul --ignore-not-found \
				--wait=true --timeout=1m >/dev/null 2>&1; then
				cleanup_failed=1
			fi
			if ! kctl -n "$lab_namespace" delete secret yeoul-runtime --ignore-not-found \
				--wait=true --timeout=1m >/dev/null 2>&1; then
				cleanup_failed=1
			fi
			cleanup_operator_pdb || cleanup_failed=1

			cleanup_selector=
			if [ -n "$lab_cluster_uid" ]; then
				cleanup_selector="rhiza.mrchypark.dev/cluster-uid=$lab_cluster_uid,rhiza.mrchypark.dev/generation=0"
			fi
			attempt=0
			while [ "$attempt" -lt 60 ]; do
				remaining_cr=$(kctl -n "$lab_namespace" get rhizacluster yeoul \
					--ignore-not-found -o name 2>/dev/null || true)
				remaining_workload=
				if [ -n "$cleanup_selector" ]; then
					remaining_workload=$(kctl -n "$lab_namespace" get \
						deployment,replicaset,pod,poddisruptionbudget \
						-l "$cleanup_selector" -o name 2>/dev/null || true)
				fi
				remaining_service=$(kctl -n "$lab_namespace" get service yeoul \
					--ignore-not-found -o name 2>/dev/null || true)
				remaining_secret=$(kctl -n "$lab_namespace" get secret yeoul-runtime \
					--ignore-not-found -o name 2>/dev/null || true)
				if [ -z "$remaining_cr" ] && [ -z "$remaining_workload" ] && \
					[ -z "$remaining_service" ] && [ -z "$remaining_secret" ]; then
					break
				fi
				attempt=$((attempt + 1))
				sleep 2
			done
			if [ -n "$remaining_cr" ] || [ -n "$remaining_workload" ] || \
				[ -n "$remaining_service" ] || [ -n "$remaining_secret" ]; then
				printf 'test-rhiza-managed-ha: lab cleanup left resources behind: cr=%s workload=%s service=%s secret=%s\n' \
					"${remaining_cr:-none}" "${remaining_workload:-none}" \
					"${remaining_service:-none}" "${remaining_secret:-none}" >&2
				cleanup_failed=1
			fi
			if [ "$cleanup_failed" != "0" ]; then
				printf 'test-rhiza-managed-ha: lab cleanup failed\n' >&2
			fi
		fi
		if [ -n "$lab_dir" ] && [ -d "$lab_dir" ]; then
			rm -rf "$lab_dir"
		fi
		return "$cleanup_failed"
	}

	trap 'trap_status=$?; cleanup_lab || true; rm -rf "$tmpdir"; exit "$trap_status"' EXIT
	trap 'exit 129' HUP
	trap 'exit 130' INT
	trap 'exit 143' TERM

	assert_deployment_contract() {
		deployment_json=$(kctl -n "$lab_namespace" get deployment "$lab_deployment" -o json)
		printf '%s' "$deployment_json" | jq -e \
			--arg image "$lab_image" \
			--arg init_image "$expected_init_image" \
			--arg uid "$lab_cluster_uid" '
			. as $d
			| $d.spec.template.spec as $p
			| $p.containers[0] as $c
			| $p.initContainers[0] as $i0
			| $p.initContainers[1] as $i1
			| ($d.spec.replicas == 3)
				and ($d.spec.template.metadata.labels["rhiza.mrchypark.dev/cluster-uid"] == $uid)
				and ($d.spec.template.metadata.labels["rhiza.mrchypark.dev/generation"] == "0")
				and ([$d.metadata.ownerReferences[]? | select(.kind == "RhizaCluster" and .name == "yeoul" and .uid == $uid)] | length == 1)
				and ($p.serviceAccountName == "rhiza-managed-host")
				and ($p.automountServiceAccountToken == true)
				and ($p.terminationGracePeriodSeconds == 30)
				and ($p.securityContext.runAsNonRoot == true)
				and ($p.securityContext.runAsUser == 65532)
				and ($p.securityContext.runAsGroup == 65532)
				and ($p.securityContext.fsGroup == 65532)
				and (($p.containers | length) == 1)
				and ($c.name == "yeoul")
				and ($c.image == $image)
				and ($c.command == ["/yeould"])
				and ($c.args == ["--managed", "--listen", "0.0.0.0:8080", "--health-listen", "0.0.0.0:8081"])
				and ([$c.ports[]? | select(.name == "http" and .containerPort == 8080 and .protocol == "TCP")] | length == 1)
				and ([$c.ports[]? | select(.name == "peer-quic" and .containerPort == 9000 and .protocol == "UDP")] | length == 1)
				and (($c.ports | length) == 2)
				and (($c.env | length) == 5)
				and (($c.volumeMounts | length) == 3)
				and ($c.readinessProbe.httpGet.path == "/readyz")
				and ($c.readinessProbe.httpGet.port == 8081)
				and ($c.readinessProbe.periodSeconds == 5)
				and ($c.readinessProbe.timeoutSeconds == 2)
				and ($c.readinessProbe.successThreshold == 1)
				and ($c.readinessProbe.failureThreshold == 3)
				and (($c.readinessProbe | has("exec")) | not)
				and ($c.securityContext.readOnlyRootFilesystem == true)
				and ($c.securityContext.allowPrivilegeEscalation == false)
				and (any($c.env[]?; .name == "POD_UID" and .valueFrom.fieldRef.fieldPath == "metadata.uid"))
				and (any($c.env[]?; .name == "POD_NAME" and .valueFrom.fieldRef.fieldPath == "metadata.name"))
				and (any($c.env[]?; .name == "POD_NAMESPACE" and .valueFrom.fieldRef.fieldPath == "metadata.namespace"))
				and (any($c.env[]?; .name == "RHIZA_CLUSTER_NAME" and .value == "yeoul"))
				and (any($c.env[]?; .name == "RHIZA_CLUSTER_UID" and .value == $uid))
				and (any($c.volumeMounts[]?; .name == "rhiza-data" and .mountPath == "/var/lib/rhiza"))
				and (any($c.volumeMounts[]?; .name == "tmp" and .mountPath == "/tmp"))
				and (any($c.volumeMounts[]?; .name == "rhiza-runtime-profile" and .mountPath == "/etc/rhiza/managed" and .readOnly == true))
				and (($p.initContainers | length) == 2)
				and ($i0.name == "rhiza-prepare-identity")
				and ($i1.name == "rhiza-await-bootstrap-plan")
				and (all($p.initContainers[]?; .image == $init_image))
				and (all($p.initContainers[]?; .command == ["/usr/local/bin/rhiza-ha-init"]))
				and (all($p.initContainers[]?; ((.env | length) == 4)))
				and (all($p.initContainers[]?; ((.volumeMounts | length) == 1)))
				and ($i0.args == ["prepare-identity", "--cr-uid", $uid, "--generation", "0", "--pod-uid", "$(POD_UID)", "--identity-file", "/var/lib/rhiza/identity.json", "--termination-message", "/dev/termination-log"])
				and ($i1.args == ["await-bootstrap-plan", "--cr-uid", $uid, "--generation", "0", "--pod-uid", "$(POD_UID)", "--identity-file", "/var/lib/rhiza/identity.json"])
				and (all($p.initContainers[]?; any(.env[]?; .name == "POD_UID" and .valueFrom.fieldRef.fieldPath == "metadata.uid")))
				and (all($p.initContainers[]?; any(.env[]?; .name == "POD_NAME" and .valueFrom.fieldRef.fieldPath == "metadata.name")))
				and (all($p.initContainers[]?; any(.env[]?; .name == "POD_NAMESPACE" and .valueFrom.fieldRef.fieldPath == "metadata.namespace")))
				and (all($p.initContainers[]?; any(.env[]?; .name == "RHIZA_CLUSTER_NAME" and .value == "yeoul")))
				and (all($p.initContainers[]?; any(.volumeMounts[]?; .name == "rhiza-data" and .mountPath == "/var/lib/rhiza")))
				and (($p.volumes | length) == 3)
				and (any($p.volumes[]?; .name == "rhiza-data" and (.emptyDir != null)))
				and (any($p.volumes[]?; .name == "tmp" and (.emptyDir != null)))
				and (any($p.volumes[]?; .name == "rhiza-runtime-profile" and .secret.secretName == "yeoul-runtime" and (any(.secret.items[]?; .key == "runtime.json" and .path == "runtime.json"))))
		' >/dev/null || fail "generated Deployment does not match the Rhiza v0.49.1 embedded runtime contract"
	}

	assert_pod_runtime() {
		checked_pod=$1
		checked_json=$(kctl -n "$lab_namespace" get "$checked_pod" -o json)
		printf '%s' "$checked_json" | jq -e \
			--arg image "$lab_image" \
			--arg init_image "$expected_init_image" \
			--arg uid "$lab_cluster_uid" '
			(.metadata.labels["rhiza.mrchypark.dev/cluster-uid"] == $uid)
				and (.metadata.labels["rhiza.mrchypark.dev/generation"] == "0")
				and (.spec.serviceAccountName == "rhiza-managed-host")
				and ((.spec.containers | length) == 1)
				and (.spec.containers[0].name == "yeoul")
				and (.spec.containers[0].image == $image)
				and (.spec.containers[0].command == ["/yeould"])
				and (.spec.containers[0].args == ["--managed", "--listen", "0.0.0.0:8080", "--health-listen", "0.0.0.0:8081"])
				and (.spec.containers[0].readinessProbe.httpGet.path == "/readyz")
				and (.spec.containers[0].readinessProbe.httpGet.port == 8081)
				and ((.spec.initContainers | length) == 2)
				and ([.spec.initContainers[].name] == ["rhiza-prepare-identity", "rhiza-await-bootstrap-plan"])
				and (all(.spec.initContainers[]?; .image == $init_image and .command == ["/usr/local/bin/rhiza-ha-init"]))
				and (any(.status.conditions[]?; .type == "Ready" and .status == "True"))
				and (((.status.initContainerStatuses // []) | length) == 2)
				and ([(.status.initContainerStatuses // [])[].name] == ["rhiza-prepare-identity", "rhiza-await-bootstrap-plan"])
				and (all(.status.initContainerStatuses[]?; (.state.terminated.exitCode // -1) == 0))
				and ((.status.containerStatuses // []) | length == 1)
				and (.status.containerStatuses[0].name == "yeoul")
				and (.status.containerStatuses[0].ready == true)
		' >/dev/null || fail "$checked_pod does not match the embedded voter runtime contract"
	}

	wait_for_ready_pods() {
		selector=$1
		want=$2
		exclude_name=$3
		attempt=0
		while [ "$attempt" -lt 120 ]; do
			if kctl -n "$lab_namespace" get pods -l "$selector" -o json 2>/dev/null | jq -e \
				--argjson want "$want" --arg exclude "$exclude_name" '
				[.items[]
					| select(.metadata.deletionTimestamp == null)
					| select($exclude == "" or .metadata.name != $exclude)] as $pods
				| ($pods | length) == $want
					and ([$pods[]
						| select(any(.status.conditions[]?; .type == "Ready" and .status == "True"))]
						| length) == $want
			' >/dev/null 2>&1; then
				return 0
			fi
			attempt=$((attempt + 1))
			sleep 5
		done
		return 1
	}

	assert_service_contract() {
		kctl -n "$lab_namespace" get services -o json | jq -e '
			[.items[] | select(.spec.selector["rhiza.mrchypark.dev/generation"] == "0")] as $services
			| ($services | length) == 1
				and $services[0].metadata.name == "yeoul"
				and (($services[0].spec.ports | length) == 1)
				and $services[0].spec.ports[0].name == "http"
				and $services[0].spec.ports[0].port == 80
				and $services[0].spec.ports[0].targetPort == 8080
				and $services[0].spec.ports[0].protocol == "TCP"
		' >/dev/null || fail "client Service contract mismatch or an extra generation-zero Service exists"
		if kctl -n "$lab_namespace" get service yeoul-peer >/dev/null 2>&1; then
			fail "static peer Service yeoul-peer must not exist"
		fi
	}

	wait_for_pdb() {
		lab_pdb="${lab_deployment}-pdb"
		attempt=0
		while ! kctl -n "$lab_namespace" get poddisruptionbudget "$lab_pdb" >/dev/null 2>&1; do
			attempt=$((attempt + 1))
			[ "$attempt" -lt 60 ] || fail "operator did not create expected PDB $lab_pdb"
			sleep 2
		done
		pdb_json=$(kctl -n "$lab_namespace" get poddisruptionbudget "$lab_pdb" -o json)
		lab_pdb_uid=$(printf '%s' "$pdb_json" | jq -er '.metadata.uid' 2>/dev/null) || \
			fail "could not read generated PDB UID"
		printf '%s' "$pdb_json" | jq -e --arg uid "$lab_cluster_uid" '
			.metadata.labels["rhiza.mrchypark.dev/cluster-uid"] == $uid
			and .metadata.labels["rhiza.mrchypark.dev/generation"] == "0"
			and ((.metadata.ownerReferences // []) | length == 0)
			and .spec.maxUnavailable == 1
			and ((.spec | has("minAvailable")) | not)
			and .spec.selector.matchLabels["rhiza.mrchypark.dev/cluster-uid"] == $uid
			and .spec.selector.matchLabels["rhiza.mrchypark.dev/generation"] == "0"
		' >/dev/null || fail "operator PDB identity or budget contract mismatch"
		pdb_count=$(kctl -n "$lab_namespace" get poddisruptionbudgets \
			-l "$lab_selector" -o json | jq '.items | length')
		[ "$pdb_count" = "1" ] || fail "expected exactly one operator-generated PDB, found $pdb_count"
	}

	wait_for_repair_completion() {
		admitted_pod_uid=$1
		attempt=0
		while [ "$attempt" -lt 120 ]; do
			if kctl -n "$lab_namespace" get rhizacluster yeoul -o json 2>/dev/null | jq -e \
				--arg pod_uid "$admitted_pod_uid" '
				.status.repair.state == "Completed"
				and .status.repair.plan.replacement.podUID == $pod_uid
				and ((.status.repair.completion.finalVoterIDs // []) | length == 3)
			' >/dev/null 2>&1; then
				return 0
			fi
			attempt=$((attempt + 1))
			sleep 2
		done
		return 1
	}

	start_port_forward() {
		stop_port_forward
		forward_target=$1
		forward_port=$2
		port_forward_log="$tmpdir/port-forward.log"
		: >"$port_forward_log"
		kubectl --context "$lab_context" -n "$lab_namespace" port-forward \
			--address 127.0.0.1 "$forward_target" ":$forward_port" >"$port_forward_log" 2>&1 &
		port_forward_pid=$!
		attempt=0
		while [ "$attempt" -lt 30 ]; do
			lab_port=$(sed -n 's/.*Forwarding from 127\.0\.0\.1:\([0-9][0-9]*\).*/\1/p' \
				"$port_forward_log" | sed -n '1p')
			if [ -n "$lab_port" ]; then
				lab_base_url="http://127.0.0.1:$lab_port"
				return 0
			fi
			kill -0 "$port_forward_pid" 2>/dev/null || break
			attempt=$((attempt + 1))
			sleep 1
		done
		sed -n '1,40p' "$port_forward_log" >&2
		stop_port_forward
		return 1
	}

	wait_for_main_ready() {
		attempt=0
		while [ "$attempt" -lt 60 ]; do
			ready_status=$(curl --silent --show-error --max-time 5 \
				-H @"$auth_header" -o /dev/null -w '%{http_code}' \
				"$lab_base_url/readyz" 2>/dev/null || true)
			[ "$ready_status" = "204" ] && return 0
			kill -0 "$port_forward_pid" 2>/dev/null || return 1
			attempt=$((attempt + 1))
			sleep 1
		done
		return 1
	}

	wait_for_health_ready() {
		attempt=0
		while [ "$attempt" -lt 60 ]; do
			health_status=$(curl --silent --show-error --max-time 5 \
				-o /dev/null -w '%{http_code}' \
				"$lab_base_url/readyz" 2>/dev/null || true)
			[ "$health_status" = "204" ] && return 0
			kill -0 "$port_forward_pid" 2>/dev/null || return 1
			attempt=$((attempt + 1))
			sleep 1
		done
		return 1
	}

	write_episode() {
		payload_file=$1
		response_file=$2
		write_status=$(curl --silent --show-error --max-time 30 \
			-H @"$auth_header" \
			-H 'Content-Type: application/json' \
			--data-binary @"$payload_file" \
			-o "$response_file" -w '%{http_code}' \
			"$lab_base_url/v1/episodes" 2>/dev/null || true)
		[ "$write_status" = "201" ] || fail "authenticated episode write returned HTTP ${write_status:-transport-error}"
	}

	read_episode() {
		episode_id=$1
		marker=$2
		response_file=$3
		curl --fail --silent --show-error --max-time 30 \
			-H @"$auth_header" -o "$response_file" \
			"$lab_base_url/v1/episodes/$episode_id?space_id=default" >/dev/null 2>&1 || \
			fail "authenticated episode read failed"
		grep -F -- "$marker" "$response_file" >/dev/null || \
			fail "authenticated episode read did not return the written marker"
	}

	check_voter_main() {
		checked_pod=$1
		expected_episode=${2:-}
		expected_marker=${3:-}
		start_port_forward "pod/$checked_pod" 8080 || \
			fail "could not forward main API of $checked_pod"
		wait_for_main_ready || fail "authenticated main /readyz failed on $checked_pod"
		unauth_status=$(curl --silent --show-error --max-time 5 \
			-o /dev/null -w '%{http_code}' \
			"$lab_base_url/readyz" 2>/dev/null || true)
		[ "$unauth_status" = "401" ] || \
			fail "unauthenticated main /readyz on $checked_pod must return 401 (got ${unauth_status:-transport-error})"
		if [ -n "$expected_episode" ]; then
			read_episode "$expected_episode" "$expected_marker" \
				"$tmpdir/read-main-$checked_pod.json"
		fi
		stop_port_forward
	}

	check_voter_health() {
		checked_pod=$1
		start_port_forward "pod/$checked_pod" 8081 || \
			fail "could not forward health listener of $checked_pod"
		wait_for_health_ready || \
			fail "unauthenticated health /readyz on port 8081 failed on $checked_pod"
		stop_port_forward
	}

	verify_voter_endpoints() {
		voter_pod=$1
		voter_episode=${2:-}
		voter_marker=${3:-}
		assert_pod_runtime "$voter_pod"
		check_voter_main "$voter_pod" "$voter_episode" "$voter_marker"
		check_voter_health "$voter_pod"
	}

	lab_dir=$(mktemp -d "$ha_dir/overlays/.kiri-lab.XXXXXX")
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

	lab_apply_started=1
	secret_manifest="$tmpdir/runtime-secret.yaml"
	kctl -n "$lab_namespace" create secret generic yeoul-runtime \
		--from-file=runtime.json="$lab_profile" --dry-run=client -o yaml >"$secret_manifest" 2>/dev/null || \
		fail "could not render the runtime profile Secret"
	if ! kctl -n "$lab_namespace" apply -f "$secret_manifest" >/dev/null 2>&1; then
		rm -f "$secret_manifest"
		fail "could not apply the runtime profile Secret"
	fi
	rm -f "$secret_manifest"
	kctl apply --validate=strict -k "$lab_dir" >/dev/null

	attempt=0
	while [ "$attempt" -lt 30 ]; do
		lab_cluster_uid=$(kctl -n "$lab_namespace" get rhizacluster yeoul \
			-o jsonpath='{.metadata.uid}' 2>/dev/null || true)
		[ -n "$lab_cluster_uid" ] && break
		attempt=$((attempt + 1))
		sleep 1
	done
	[ -n "$lab_cluster_uid" ] || fail "RhizaCluster did not receive a UID"

	kctl -n "$lab_namespace" get rhizacluster yeoul -o json | jq -e \
		--arg image "$lab_image" --arg uid "$lab_cluster_uid" '
		.spec.logicalID == "yeoul-managed-ha"
		and .spec.applicationProtocol == "rhiza-managed-request-graph-append-only/v1"
		and .spec.runtimeProfileRef.name == "yeoul-runtime"
		and .spec.replicas == 3
		and ((.spec | has("voterCount")) | not)
		and .spec.automaticRecovery == "OFF"
		and .spec.deletionPolicy == "Orphan"
		and ((.spec.workload.podTemplate.spec.containers | length) == 1)
		and .spec.workload.podTemplate.spec.containers[0].name == "yeoul"
		and .spec.workload.podTemplate.spec.containers[0].image == $image
		and .spec.workload.podTemplate.spec.containers[0].command == ["/yeould"]
		and .spec.workload.podTemplate.spec.containers[0].args == ["--managed", "--listen", "0.0.0.0:8080", "--health-listen", "0.0.0.0:8081"]
	' >/dev/null || fail "live RhizaCluster does not match the embedded HA contract"

	lab_selector="rhiza.mrchypark.dev/cluster-uid=$lab_cluster_uid,rhiza.mrchypark.dev/generation=0"
	wait_for_ready_pods "$lab_selector" 3 "" || fail "managed cluster did not produce three Ready Pods"

	deployment_names=$(kctl -n "$lab_namespace" get deployment -l "$lab_selector" \
		-o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
	deployment_count=$(printf '%s\n' "$deployment_names" | grep -c . || true)
	[ "$deployment_count" = "1" ] || fail "expected one operator-generated Deployment, found $deployment_count"
	lab_deployment=$(printf '%s\n' "$deployment_names" | sed -n '1p')
	assert_deployment_contract
	wait_for_pdb
	assert_service_contract

	kctl -n "$lab_namespace" get pods -l "$lab_selector" \
		-o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' >"$tmpdir/pods-initial"
	initial_count=$(grep -c . "$tmpdir/pods-initial" || true)
	[ "$initial_count" = "3" ] || fail "expected three initial voter Pods, found $initial_count"
	while IFS= read -r pod; do
		[ -n "$pod" ] || continue
		verify_voter_endpoints "$pod"
	done <"$tmpdir/pods-initial"

	lab_nonce="$(date +%s)-$$"
	lab_episode_id="ep-rhiza-ha-lab-$lab_nonce"
	lab_marker="rhiza-ha-marker-$lab_nonce"
	printf '{"space_id":"default","episode":{"id":"%s","kind":"note","content":"%s"}}\n' \
		"$lab_episode_id" "$lab_marker" >"$tmpdir/episode-before.json"

	start_port_forward service/yeoul 80 || fail "could not forward Service/yeoul"
	wait_for_main_ready || fail "authenticated /readyz through Service/yeoul did not return 204"
	write_episode "$tmpdir/episode-before.json" "$tmpdir/write-before.json"
	read_episode "$lab_episode_id" "$lab_marker" "$tmpdir/read-before.json"
	stop_port_forward

	kctl -n "$lab_namespace" get pods -l "$lab_selector" \
		-o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' >"$tmpdir/pods-before"
	pod_count=$(grep -c . "$tmpdir/pods-before" || true)
	[ "$pod_count" = "3" ] || fail "expected three voter Pods before replacement, found $pod_count"
	victim_pod=$(sed -n '1p' "$tmpdir/pods-before")
	sed -n '2,3p' "$tmpdir/pods-before" >"$tmpdir/survivors-before"
	[ -n "$victim_pod" ] || fail "could not select a voter Pod for replacement"

	kctl -n "$lab_namespace" delete pod "$victim_pod" --wait=true --timeout=3m >/dev/null

	while IFS= read -r survivor; do
		[ -n "$survivor" ] || continue
		check_voter_main "$survivor" "$lab_episode_id" "$lab_marker"
	done <"$tmpdir/survivors-before"

	survivor_episode_id="ep-rhiza-ha-survivor-$lab_nonce"
	survivor_marker="rhiza-ha-survivor-marker-$lab_nonce"
	printf '{"space_id":"default","episode":{"id":"%s","kind":"note","content":"%s"}}\n' \
		"$survivor_episode_id" "$survivor_marker" >"$tmpdir/episode-survivor.json"
	first_survivor=$(sed -n '1p' "$tmpdir/survivors-before")
	[ -n "$first_survivor" ] || fail "could not select a surviving voter"
	start_port_forward "pod/$first_survivor" 8080 || \
		fail "could not forward a surviving voter for quorum write"
	wait_for_main_ready || fail "surviving voter was not authenticated-ready for quorum write"
	write_episode "$tmpdir/episode-survivor.json" "$tmpdir/write-survivor.json"
	read_episode "$survivor_episode_id" "$survivor_marker" "$tmpdir/read-survivor.json"
	stop_port_forward

	wait_for_ready_pods "$lab_selector" 3 "$victim_pod" || \
		fail "replacement Pod did not become Ready"
	kctl -n "$lab_namespace" get pods -l "$lab_selector" \
		-o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' >"$tmpdir/pods-after"
	replacement_pod=
	while IFS= read -r pod; do
		[ -n "$pod" ] || continue
		if ! grep -Fx -- "$pod" "$tmpdir/pods-before" >/dev/null; then
			replacement_pod=$pod
			break
		fi
	done <"$tmpdir/pods-after"
	[ -n "$replacement_pod" ] || fail "could not identify the replacement Pod"
	replacement_pod_uid=$(kctl -n "$lab_namespace" get pod "$replacement_pod" \
		-o jsonpath='{.metadata.uid}')
	[ -n "$replacement_pod_uid" ] || fail "replacement Pod has no UID"
	wait_for_repair_completion "$replacement_pod_uid" || \
		fail "operator did not record completed learner admission for $replacement_pod"
	verify_voter_endpoints "$replacement_pod" "$lab_episode_id" "$lab_marker"

	post_episode_id="ep-rhiza-ha-lab-post-$lab_nonce"
	post_marker="rhiza-ha-post-marker-$lab_nonce"
	printf '{"space_id":"default","episode":{"id":"%s","kind":"note","content":"%s"}}\n' \
		"$post_episode_id" "$post_marker" >"$tmpdir/episode-after.json"
	start_port_forward service/yeoul 80 || \
		fail "could not forward Service/yeoul after replacement"
	wait_for_main_ready || \
		fail "authenticated /readyz through Service/yeoul failed after replacement"
	read_episode "$lab_episode_id" "$lab_marker" "$tmpdir/read-service-original.json"
	read_episode "$survivor_episode_id" "$survivor_marker" "$tmpdir/read-service-survivor.json"
	write_episode "$tmpdir/episode-after.json" "$tmpdir/write-after.json"
	read_episode "$post_episode_id" "$post_marker" "$tmpdir/read-after.json"
	stop_port_forward

	trap - EXIT HUP INT TERM
	cleanup_status=0
	cleanup_lab || cleanup_status=$?
	rm -rf "$tmpdir"
	[ "$cleanup_status" = "0" ] || fail "failed to remove task-owned lab resources"
	printf 'kiri lab passed in isolated namespace %s\n' "$lab_namespace"
else
	printf 'manifest contract passed; set YEOUL_HA_KIRI_LAB=1 for the opt-in namespace lab\n'
fi
