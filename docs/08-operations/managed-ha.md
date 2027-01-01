# Managed HA on Rhiza v0.57.0

This guide deploys Yeoul through the Rhiza v1alpha2 managed embedded runtime.
Yeoul runs as the workload container and opens Rhiza's managed host in-process
with `managedruntime.OpenFromEnvironment`. The operator preserves Yeoul's image,
command, arguments, and HTTP readiness probe while supplying the managed init
containers, bootstrap identity, profile mount, and PodDisruptionBudget. This
path does not use the reference-host `serve-managed-sql` model.

The deployment does not change the local single-writer `yeould` deployment in
`deploy/kubernetes/`. Managed HA uses an operator-created `RhizaCluster`,
three voters, per-Pod `emptyDir`, and a shared object store with `before-ack`
durability.

The source contract is Rhiza tag `v0.57.0`. Use Operator v0.1.8 and Helm chart 0.1.8. Pull the operator/init
image by digest for production deployments; do not substitute a digest copied
from a different release or an unversioned `latest` tag.

The [v0.57.0 release](https://github.com/mrchypark/rhiza/releases/tag/v0.57.0)
enforces generation guard on NoPVC with a flattened runtime profile (no nested
`GuardOnly` or `EmbeddedRuntime` fields), supports NoPVC sidecar/podTemplate
blue-green rollouts, integrates `latticedb-go` v0.19.0, and protects writer
replicas via `ValidatingAdmissionPolicy` (`rhiza-protect-writer-replicas`).
Apply the matching CRDs, operator RBAC, and replica-protection policy before
scaling the RhizaCluster, never its Deployment. Do not overlap scaling with
guarded recovery. Yeoul declares `YeoulRecord.key` and `YeoulRecord.kind`
node property indexes for exact-key reads, conditional writes, batched `IN`
lookups, `ListRecords`, and `Search`. Archive compression and inline archive
tails remain opt-in and unsupported for managed deployments, so this profile
leaves them off.

Rhiza v0.57.0 is for new clusters and fresh Local stores only. Start with an
empty data directory and a new archive prefix. Do not reuse an earlier release's
WAL, shared archive, or Local backup archive, and do not mix peer versions or
roll an existing deployment. Preserve the earlier installation and migrate
logically with its old binaries.

## Prerequisites

- A Kubernetes cluster with the Rhiza v1alpha2 CRD and the v0.1.8 operator
  installed (in the same namespace or watching selected namespaces).
- The operator-created ServiceAccount `rhiza-managed-host` in that namespace.
- A Yeoul HA image containing `/yeould` with the embedded managed runtime and
  health listener. The workload image does not contain
  `/usr/local/bin/rhiza-ha-init`; the profile `InitImage` supplies the bootstrap
  helpers.
- A shared S3, GCS, or Azure object store that is independent of the voter
  failure domains. Use a disposable prefix for tests.
- A dedicated namespace for one managed cluster. The operator labels generated
  Pods with the CR UID and generation, but the static client Service cannot
  select the CR UID before creation.
- Network policy that permits direct Pod-to-Pod UDP traffic on port 9000 for
  QUIC and restricts TCP port 8081 to cluster nodes/kubelet.

The three image roles are independent:

| Role | Configured by | Purpose |
| --- | --- | --- |
| Rhiza operator | Your upstream operator installation | Reconciles the managed Deployment, bootstrap identity, profile mount, and PodDisruptionBudget. |
| Profile `InitImage` | Private runtime profile / Secret | Supplies `rhiza-ha-init` for the two fixed operator-owned init containers, `rhiza-prepare-identity` and `rhiza-await-bootstrap-plan`. |
| Yeoul workload image | `images` in the base or concrete overlay | Runs `/yeould` as the application container and embeds the Rhiza managed runtime, Yeoul API, and dedicated health listener. |

The operator image and profile `InitImage` can use the same upstream digest by
default, but changing one does not change the other. The checked-in manifests do
not install the upstream operator or CRD.

For v0.1.8, install the released Helm chart or the upstream Kustomize
configuration in the dedicated namespace. Both create the namespace-scoped
`rhiza-managed-host` ServiceAccount and operator RBAC. If shared CRDs already
exist, use Helm `--skip-crds`; for Kustomize, inspect or exclude the rendered
CRDs in the private overlay instead of replacing another installation's CRD
ownership.

The released Helm chart exposes only `image.repository` and `image.tag` and
renders `repository:tag`, so it cannot pin the operator by digest. A tag-based
Helm install is:

```sh
helm install rhiza oci://ghcr.io/mrchypark/charts/rhiza-operator --version 0.1.8 \
  -n yeoul-ha-example --create-namespace --skip-crds --wait \
  --set image.repository=ghcr.io/mrchypark/rhiza-operator \
  --set image.tag=v0.1.8
```

Omit `--skip-crds` when the chart should install missing CRDs. This pins the
v0.1.8 tag, not its digest. The profile `InitImage` and Yeoul workload image
must still be pinned separately.

When the operator must be pinned by digest, use a private Kustomize overlay over
the upstream `deploy/operator-managed` directory (shown for a sibling checkout
at `../rhiza`). This override rewrites only the operator Deployment; it does not
rewrite the profile `InitImage` or Yeoul workload image:

```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ../rhiza/deploy/operator-managed
images:
  - name: ghcr.io/mrchypark/rhiza-operator
    newName: ghcr.io/mrchypark/rhiza-operator
    digest: sha256:0925789631914b6eb31e2230c8fc27026bf34d0bdf28edaa0385de3811c687db
```

Render and apply that overlay with `kubectl kustomize` and `kubectl apply -k`.

## Private profile

For an isolated HTTP-only Floci test endpoint, set `Storage.objstore_insecure`
to `true` before creating the immutable Secret. Keep TLS enabled elsewhere.
Use a Service name such as `store` to avoid injecting a conflicting
`FLOCI_PORT` service-link variable into the emulator.

Create the runtime profile outside the repository and replace every placeholder
with the target environment's values. Rhiza v0.57.0 runs in embedded runtime
mode by default and no longer uses an `EmbeddedRuntime` flag. For the S3 shape,
`objstore_endpoint` is `host[:port]`, not a URL. GCS and Azure profiles use
their provider-specific fields rather than the S3 credential fields.

```json
{
  "ApplicationProtocol": "rhiza-managed-request-graph-append-only/v1",
  "InitImage": "ghcr.io/mrchypark/rhiza-operator@sha256:0925789631914b6eb31e2230c8fc27026bf34d0bdf28edaa0385de3811c687db",
  "PeerPort": 9000,
  "EvidenceFormat": "rhiza-managed-request-graph-append-only/v1",
  "ProfileSecretName": "yeoul-runtime",
  "Storage": {
    "enable_reconfiguration": true,
    "admin_token": "REPLACE_WITH_PRIVATE_RANDOM_ADMIN_TOKEN",
    "objstore_provider": "s3",
    "objstore_endpoint": "REPLACE_WITH_OBJECT_STORE_HOST_AND_PORT",
    "objstore_bucket": "REPLACE_WITH_EXISTING_BUCKET",
    "objstore_prefix": "REPLACE_WITH_DEDICATED_PREFIX",
    "objstore_region": "REPLACE_WITH_REGION",
    "objstore_access_key": "REPLACE_WITH_ACCESS_KEY",
    "objstore_secret_key": "REPLACE_WITH_SECRET_KEY",
    "objstore_durability": "before-ack",
    "local_graph_node_property_indexes": [
      {"label": "YeoulRecord", "property": "key"},
      {"label": "YeoulRecord", "property": "kind"}
    ]
  }
}
```

`local_graph_node_property_indexes` is mandatory for Yeoul managed Graph
profiles. Declare `YeoulRecord.key` and `YeoulRecord.kind` in this order on
every voter, restart, and guarded NoPVC replacement. Rhiza v0.57.0 binds the declaration list
into the immutable profile and shared bootstrap/member digests at genesis;
changing an installed cluster's list in place is unsupported. An omitted list
or `[]` leaves the profile unindexed, and policy 9 rejects a non-empty list.

`ProfileSecretName` must exactly match the Secret name. Mount the file as
`runtime.json`, the key expected by the operator and managed runtime:

```sh
namespace=yeoul-ha-example
profile=/absolute/path/to/private/runtime.json

kubectl create namespace "$namespace"
kubectl -n "$namespace" create secret generic yeoul-runtime \
  --from-file=runtime.json="$profile"
```

Never commit the profile or its Secret. `Storage.admin_token` is the bearer
token for the main Yeoul API on port 8080, including the main authenticated
`/readyz` endpoint. The kubelet readiness probe does not use this token; it
targets the separate, non-Service health listener on port 8081. The operator
mounts the profile read-only at `/etc/rhiza/managed/runtime.json`.

## Deploy

The base is intentionally namespace-free. Apply the example child overlay, or
copy it to an environment-specific overlay and set the target `namespace` and
HA `images` entry. `RhizaCluster/yeoul` binds to the same-namespace Secret
`yeoul-runtime` via `spec.runtimeProfileRef`.

Set the Yeoul workload image in the same overlay's `images` entry. The example
uses a placeholder that must be replaced with the pushed HA image digest before
production use.

```sh
kubectl kustomize deploy/kubernetes/ha >/tmp/yeoul-ha.yaml
kubectl apply --validate=strict -k deploy/kubernetes/ha/overlays/example
```

Render the aggregate base only for inspection. Do not apply the namespace-free
base directly; use a concrete overlay that sets the target `namespace` and
HA image digest.

The resources are:

- `RhizaCluster/yeoul`: graph append-only protocol, `replicas: 3` as the initial
  voter count, reconfiguration enabled through the private profile,
  `before-ack` object-store durability, `automaticRecovery: OFF`, and
  `deletionPolicy: Orphan`. Its single `yeoul` container declares:
  - command `/yeould`;
  - arguments `--cluster --listen 0.0.0.0:8080 --health-listen 0.0.0.0:8081`;
  - `http` TCP 8080 and `peer-quic` UDP 9000;
  - an HTTP `readinessProbe` for `/readyz` on port 8081 with period 5s,
    timeout 2s, success threshold 1, and failure threshold 3.
- `Service/yeoul`: the only client Service, forwarding port 80 to container
  port 8080.

The base does not create a peer Service. Rhiza discovers managed Pod IPs
directly and constructs QUIC peer endpoints on UDP port 9000, so the cluster
network must permit direct Pod-to-Pod UDP 9000 traffic.

The base also does not create a static PodDisruptionBudget. Rhiza v0.57.0
creates `<deployment>-pdb` with `maxUnavailable: 1` and both
`cluster-uid` and `generation: "0"` labels. Do not add a second static PDB.
With `deletionPolicy: Orphan`, this generated PDB has no owner reference and
is not removed with the `RhizaCluster`; delete it explicitly when retiring the
cluster.

The client Service selects `rhiza.mrchypark.dev/generation: "0"` because the
CR UID does not exist when the static Service is authored. Rhiza v0.57.0
accepts non-reserved `spec.workload.podTemplate.metadata` labels and
annotations, but reserves the `rhiza.mrchypark.dev/` label namespace for the
operator. Run one managed cluster per namespace so the selector cannot reach
another cluster's Pods.

For an embedded profile, the operator preserves the Yeoul container contract
and adds the managed runtime wiring:

- fixed init containers `rhiza-prepare-identity` and
  `rhiza-await-bootstrap-plan` using the profile `InitImage`;
- injected Pod identity variables `POD_UID`, `POD_NAME`, `POD_NAMESPACE`,
  `RHIZA_CLUSTER_NAME`, and `RHIZA_CLUSTER_UID`;
- the shared `/var/lib/rhiza` `emptyDir`, `/tmp`, and read-only profile mount
  at `/etc/rhiza/managed`;
- ServiceAccount `rhiza-managed-host`, restricted security context, and the
  operator-owned PDB.

The main Yeoul container does not invoke `rhiza-ha-init` or
`serve-managed-sql`. It starts `/yeould --cluster`, opens the Rhiza managed
runtime in-process, and serves the Yeoul API and health listener.

## Runtime ownership and listeners

Rhiza owns the managed HA mechanics. The operator owns Deployment
reconciliation, the two fixed init containers, injected identity, the profile
mount, and the PodDisruptionBudget. Rhiza's in-process managed runtime owns
bootstrap handoff, host startup, the replacement loop, and membership recovery.
Yeoul owns its record and query semantics, REST API authentication, process
signal handling, and HTTP lifecycle.

- Each voter starts `/yeould --cluster`, opens the managed host in-process via
  `managedruntime.OpenFromEnvironment`, and waits for host readiness, including
  learner catch-up on replacement Pods, before serving as ready.
- Every Ready voter serves Yeoul HTTP directly (Multi-Active) without a separate
  application leader Lease or reverse proxy. Reads and writes operate directly
  against Rhiza `YeoulRecord` rows without Pod-local full-state mirroring, and
  concurrent mutations to the same record coordinate via per-record optimistic
  CAS (`YeoulRecord.version` + `YeoulCommit`) on Rhiza quorum. The immutable
  profile declares the node-local `YeoulRecord.key` and `YeoulRecord.kind`
  indexes used by exact-key lookup, `ListRecords`, `Search`, and indexed
  recovery (existing clusters with only `YeoulRecord.key` remain accepted).
- Three voters tolerate one voter loss for writes and linearizable reads. Two
  losses leave quorum unavailable; writes and linearizable reads fail closed.
- A replaced Pod gets a new identity and is admitted with certified ADD-first
  repair. Pod deletion is not proof of process termination or storage
  completion.

Yeoul exposes two listeners with distinct security boundaries:

- **Main API listener, TCP 8080**: bound to `0.0.0.0:8080` and published by
  `Service/yeoul` on port 80. `/v1/*` and the main `/readyz` require the
  `Storage.admin_token` bearer token; unauthenticated requests are rejected.
  This is the client-facing application endpoint.
- **Health listener, TCP 8081**: bound to `0.0.0.0:8081` for the Kubernetes HTTP
  `readinessProbe` only. It serves an unauthenticated, data-free `/readyz`
  returning `204` when both the Yeoul application and managed host are ready
  and `503` otherwise. It is not exposed by `Service/yeoul`, ingress, or a
  NodePort/LoadBalancer and exposes no store details or application API. Restrict
  port 8081 to cluster nodes/kubelet with NetworkPolicy or host firewall rules.

On `SIGTERM`, Yeoul marks the application unready immediately and stops
accepting new requests. It allows up to 5 seconds for in-flight HTTP work before
bounded HTTP-server shutdown, then closes the Yeoul engine and Rhiza managed
runtime. The operator sets `terminationGracePeriodSeconds: 30`, leaving bounded
room for the 5-second drain and runtime shutdown.

Per-Pod `/var/lib/rhiza` is disposable `emptyDir`, not durable authority. HA
object data is append-only and has no online delete GC in this release.
Whole-cluster disaster recovery, arbitrary partition fencing, and automatic
generation recovery are not enabled or qualified for this profile. It sets
`automaticRecovery: "OFF"` and does not configure the separate
[Guarded BeforeAck and Async recovery](https://github.com/mrchypark/rhiza/blob/v0.57.0/docs/guarded-before-ack-recovery.md)
path by default.

## Embedded Guarded NoPVC (opt-in)

Use a fresh cluster and unused archive prefix. Rhiza v0.57.0 leaves archive
compression and inline tails opt-in and unsupported for managed deployments;
Yeoul keeps both off. Never mix versions, roll an existing deployment, or reuse
old data. Preserve the original installation for logical export with its old
binaries.

Use `deploy/kubernetes/ha/overlays/guarded` instead of the base. This enables
automatic recovery policy A. Before applying it:

1. Install matching v0.1.8 CRDs (`rhizaclusters.rhiza.mrchypark.dev`), operator
   and init image (for example via `deploy/helm/rhiza-operator`). Apply the
   upstream `deploy/operator/guarded-recovery-rbac.yaml` scoped to this
   namespace, Service and service accounts. Restrict direct Pod traffic to
   trusted peers and the operator; prevent client ingress to `/recovery/probe`
   (the operator sends a bearer over HTTP).
2. Pin the application image in the overlay. Optionally create an immutable
   Secret `yeoul-client` with key `token` for `YEOUL_HTTP_TOKEN`. When set, use
   a random value distinct from the operator admin token; only this client token
   then authenticates the API and `/readyz` in guarded mode. When unset, the
   HTTP API and `/readyz` do not require bearer authentication
   (`Storage.admin_token` is never used as the HTTP API token; it remains
   scoped to `/recovery/probe`).
3. Keep the Graph protocol, BeforeAck storage, and the `YeoulRecord.key` and
   `YeoulRecord.kind` index declaration from above. Set these flattened top-level fields in the
   immutable runtime profile, using the exact same application image as the
   overlay. Rhiza v0.57.0 derives the guard version identifier (`before-ack-v1`
   or `async-v1`) from `Storage.objstore_durability`. Keep `failureGraceSeconds`
   at `60` or higher so Pod scheduling, transient probe delays, or 1-Pod
   replacement do not trigger false-positive DR (`cooldownSeconds: 600` is a
   recommended operational default, not a hard minimum).

```json
{
  "WriterImage": "registry.example.invalid/yeoul@sha256:REPLACE_WITH_HA_IMAGE_DIGEST",
  "Service": "yeoul",
  "Policy": {"failureGraceSeconds": 60, "cooldownSeconds": 600, "maxRecoveriesPerDay": 1}
}
```

Apply the overlay in the dedicated namespace and create the independent Service
right after the `RhizaCluster` object exists (before waiting for initial
rollout completion), with the actual source UID:

```sh
uid=$(kubectl -n "$NS" get rhizacluster yeoul -o jsonpath='{.metadata.uid}') || exit 1
test -n "$uid" || exit 1
kubectl -n "$NS" create service clusterip yeoul --tcp=80:8080 --dry-run=client -o json |
  jq --arg uid "$uid" '.spec.selector={"rhiza.mrchypark.dev/cluster-uid":$uid,"rhiza.mrchypark.dev/generation":"0"}' |
  kubectl -n "$NS" create -f -
```

Do not reconcile this selector back to generation zero. Rhiza owns the switch.
Check the Service annotation `rhiza.mrchypark.dev/embedded-guard-armed` before
assuming protection. Readiness at `/health/ready` on 8080 is status-only;
it does not establish arming. Rhiza authenticates and signs the operator's
nonce challenge on that same port. The base lab below does not qualify
guarded NoPVC disaster recovery.

## Verification

Render and check the manifest contract without a cluster:

```sh
./scripts/ci/test-rhiza-managed-ha.sh
```

An opt-in Kiri lab applies only to a pre-provisioned dedicated namespace whose
name starts with `yeoul-ha-lab-`. The namespace must already contain the
v0.1.8 operator, CRD, and `rhiza-managed-host` ServiceAccount. The script
validates the live operator and CRD contract, creates the private profile
Secret and a temporary overlay, and checks:

- the live `RhizaCluster` uses `replicas: 3` and omits `voterCount`;
- the generated Deployment uses the exact digest-pinned Yeoul image,
  `/yeould --cluster --listen 0.0.0.0:8080 --health-listen 0.0.0.0:8081`,
  both fixed init containers and their identity environment, managed volume
  mounts, the profile Secret volume, and the port-8081 `/readyz` probe;
- `Service/yeoul` is the only client Service and no static PDB exists;
- exactly one operator-generated PDB matches the captured CR UID;
- all three voters are Ready, their init containers exited 0, authenticated
  `/readyz` on port 8080 returns `204`, and unauthenticated health-port
  `/readyz` on port 8081 returns `204`;
- an authenticated episode write through `Service/yeoul` returns `201` and
  reads back with the written marker.

The lab then deletes one voter Pod, verifies the two surviving voters retain
quorum and preserve the marker through direct authenticated requests and a new
write/read, waits for a replacement voter to pass learner admission, and verifies
the replacement is Ready with both endpoints working and the original marker
preserved. It also checks the CR repair completion reports three final voters.
After the test, it verifies removal of the RhizaCluster, Deployment,
ReplicaSets, Pods, operator PDB, client Service, and profile Secret. The
namespace and operator remain. The script never prints the profile or bearer
token. Use a disposable object-store prefix because append-only HA data is not
deleted by this cleanup.

```sh
YEOUL_HA_KIRI_LAB=1 \
YEOUL_HA_KIRI_NAMESPACE=yeoul-ha-lab-manual \
YEOUL_HA_KUBECTL_CONTEXT=kiri \
YEOUL_HA_PROFILE=/absolute/path/to/private/runtime.json \
YEOUL_HA_IMAGE=ghcr.io/example/yeoul@sha256:REPLACE_WITH_HA_IMAGE_DIGEST \
./scripts/ci/test-rhiza-managed-ha.sh
```

For manual verification, inspect the CR UID, bootstrap plan, generated
Deployment, and three Ready Pods. Confirm the init containers completed, that
each voter's authenticated main `/readyz` on port 8080 is `204`, and that
the dedicated non-Service health listener on port 8081 returns `204` without a
token. Then send an authenticated linearizable write and read through
`Service/yeoul`. A Kubernetes readiness probe or a running operator alone is not
proof of current quorum.

## Upstream references

- [Operator managed installation](https://github.com/mrchypark/rhiza/blob/v0.57.0/deploy/operator-managed/README.md)
- [Embedded application example](https://github.com/mrchypark/rhiza/blob/v0.57.0/deploy/operator-managed/embedded-application.example.yaml)
- [Managed Pod/init contract](https://github.com/mrchypark/rhiza/blob/v0.57.0/pkg/operator/bootstrap_members_v1alpha2.go)
- [Managed runtime](https://github.com/mrchypark/rhiza/blob/v0.57.0/pkg/managedruntime/runtime.go)
- [Managed graph profile](https://github.com/mrchypark/rhiza/blob/v0.57.0/docs/managed-graph-ha.md)
- [Quorum and membership](https://github.com/mrchypark/rhiza/blob/v0.57.0/docs/quorum-membership.md)
