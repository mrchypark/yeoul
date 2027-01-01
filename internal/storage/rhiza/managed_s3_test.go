//go:build (linux || darwin) && s3

package rhiza

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mrchypark/rhiza/pkg/operator"
)

func TestDecodeManagedProfileValidatesProtocolAndToken(t *testing.T) {
	const valid = `{
  "ApplicationProtocol":"rhiza-managed-request-graph-append-only/v1",
  "InitImage":"ghcr.io/mrchypark/rhiza-operator:v0.1.8",
  "PeerPort":9000,
  "EvidenceFormat":"rhiza-managed-request-graph-append-only/v1",
  "ProfileSecretName":"yeoul-runtime",
  "Storage":{
    "admin_token":"private-admin",
    "objstore_provider":"s3",
    "objstore_endpoint":"127.0.0.1:4566",
    "objstore_bucket":"yeoul-test",
    "objstore_prefix":"yeoul-managed",
    "objstore_durability":"before-ack",
    "local_graph_node_property_indexes":[{"label":"YeoulRecord","property":"key"},{"label":"YeoulRecord","property":"kind"}]
  }
}`
	const indexProfile = `"local_graph_node_property_indexes":[{"label":"YeoulRecord","property":"key"},{"label":"YeoulRecord","property":"kind"}]`
	profile, err := decodeManagedProfile(bytes.NewBufferString(valid))
	if err != nil {
		t.Fatalf("decodeManagedProfile() = %v", err)
	}
	if profile.AdminToken != "private-admin" {
		t.Fatal("managed profile did not expose the admin token")
	}
	if profile.Guarded {
		t.Fatal("ordinary managed profile was marked Guarded")
	}

	wrongProtocol := strings.Replace(valid, "rhiza-managed-request-graph-append-only/v1", "rhiza-managed-request-sql/v1", 2)
	if _, err := decodeManagedProfile(bytes.NewBufferString(wrongProtocol)); err == nil {
		t.Fatal("graph protocol mismatch was accepted")
	}
	missingToken := strings.Replace(valid, `"admin_token":"private-admin"`, `"admin_token":""`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(missingToken)); err == nil {
		t.Fatal("missing admin token was accepted")
	}
	whitespaceToken := strings.Replace(valid, `"admin_token":"private-admin"`, `"admin_token":" \t"`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(whitespaceToken)); err == nil {
		t.Fatal("whitespace-only admin token was accepted")
	}
	missingIndexes := strings.Replace(valid, ",\n    "+indexProfile, "", 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(missingIndexes)); err == nil {
		t.Fatal("profile without the managed graph index was accepted")
	}
	emptyIndexes := strings.Replace(valid, indexProfile, `"local_graph_node_property_indexes":[]`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(emptyIndexes)); err == nil {
		t.Fatal("profile with an empty managed graph index was accepted")
	}
	wrongProperty := strings.Replace(valid, `"property":"key"`, `"property":"id"`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(wrongProperty)); err == nil {
		t.Fatal("profile with the wrong managed graph index property was accepted")
	}
	wrongLabel := strings.Replace(valid, `"label":"YeoulRecord"`, `"label":"YeoulMeta"`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(wrongLabel)); err == nil {
		t.Fatal("profile with the wrong managed graph index label was accepted")
	}
	extraIndex := strings.Replace(valid, indexProfile,
		`"local_graph_node_property_indexes":[{"label":"YeoulRecord","property":"key"},{"label":"YeoulRecord","property":"kind"},{"label":"YeoulRecord","property":"id"}]`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(extraIndex)); err == nil {
		t.Fatal("profile with an extra managed graph index was accepted")
	}
	legacyKeyOnly := strings.Replace(valid, indexProfile,
		`"local_graph_node_property_indexes":[{"label":"YeoulRecord","property":"key"}]`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(legacyKeyOnly)); err != nil {
		t.Fatalf("backward-compatible YeoulRecord.key-only profile was rejected: %v", err)
	}
}

func TestDecodeManagedProfileGuarded(t *testing.T) {
	const indexProfile = `"local_graph_node_property_indexes":[{"label":"YeoulRecord","property":"key"},{"label":"YeoulRecord","property":"kind"}]`
	valid := managedGuardedProfileJSON()
	profile, err := decodeManagedProfile(bytes.NewBufferString(valid))
	if err != nil {
		t.Fatalf("decodeManagedProfile(Guarded) = %v", err)
	}
	if !profile.Guarded {
		t.Fatal("guarded profile was not marked Guarded")
	}

	invalid := map[string]string{
		"mismatched durability":     strings.Replace(valid, `"objstore_durability":"before-ack"`, `"objstore_durability":"async"`, 1),
		"low failure grace seconds": strings.Replace(valid, `"failureGraceSeconds":60`, `"failureGraceSeconds":12`, 1),
		"unpinned writer image": strings.Replace(valid,
			"ghcr.io/mrchypark/yeoul@sha256:"+strings.Repeat("2", 64),
			"ghcr.io/mrchypark/yeoul:latest", 1),
		"missing managed graph index": strings.Replace(valid, ",\n    "+indexProfile, "", 1),
	}
	for name, raw := range invalid {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeManagedProfile(bytes.NewBufferString(raw)); err == nil {
				t.Fatal("invalid guarded profile was accepted")
			}
		})
	}
}

func TestManagedGraphIndexIsBoundToGuardAssignment(t *testing.T) {
	profile, err := operator.DecodeV1Alpha2RuntimeProfile(strings.NewReader(managedGuardedProfileJSON()))
	if err != nil {
		t.Fatalf("decode Rhiza guarded profile: %v", err)
	}
	ref := operator.V1Alpha2ClusterRef{Name: "source", Namespace: "ns", UID: "uid"}
	withIndexes, _, err := operator.BuildV1Alpha2RuntimePlan(ref, "logical", "deployment", profile, nil)
	if err != nil {
		t.Fatalf("build indexed guarded runtime plan: %v", err)
	}
	profile.Storage.LocalGraphNodePropertyIndexes = nil
	withoutIndexes, _, err := operator.BuildV1Alpha2RuntimePlan(ref, "logical", "deployment", profile, nil)
	if err != nil {
		t.Fatalf("build unindexed guarded runtime plan: %v", err)
	}
	if withIndexes.AssignmentID == withoutIndexes.AssignmentID || withIndexes.PhysicalBinding == withoutIndexes.PhysicalBinding {
		t.Fatal("guarded runtime plan did not bind the managed graph index profile")
	}
}
