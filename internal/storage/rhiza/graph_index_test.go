//go:build linux || darwin

package rhiza

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	latticedb "github.com/mrchypark/latticedb-go"
	engine "github.com/mrchypark/rhiza"
)

const testRecordByKeyQuery = `MATCH (r:YeoulRecord {key: $key}) RETURN r.key, r.kind, r.id, r.payload, r.search_text, r.deleted`

func TestYeoulGraphNodePropertyIndexProfile(t *testing.T) {
	wantLocal := []engine.GraphNodePropertyIndex{
		{Label: "YeoulRecord", Property: "key"},
	}
	if got := yeoulLocalGraphNodePropertyIndexes(); !slices.Equal(got, wantLocal) {
		t.Fatalf("Yeoul local graph index profile = %#v, want %#v", got, wantLocal)
	}
	wantManaged := []engine.GraphNodePropertyIndex{
		{Label: "YeoulRecord", Property: "key"},
		{Label: "YeoulRecord", Property: "kind"},
	}
	if got := yeoulManagedGraphNodePropertyIndexes(); !slices.Equal(got, wantManaged) {
		t.Fatalf("Yeoul managed graph index profile = %#v, want %#v", got, wantManaged)
	}
}

func TestLocalGraphKeyPropertyIndexPlanAndReopen(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "rhiza")
	records := make([]Record, 256)
	for i := range records {
		records[i] = Record{
			Key:     fmt.Sprintf("Probe:%03d", i),
			Kind:    "Probe",
			ID:      fmt.Sprintf("probe-%03d", i),
			Payload: "{}",
		}
	}
	wanted := records[len(records)-1]

	db, err := Open(dir)
	if err != nil {
		t.Fatalf("open Rhiza: %v", err)
	}
	if err := db.Apply(ctx, "graph-index-seed", records); err != nil {
		t.Fatalf("seed records: %v", err)
	}
	assertIndexedStart(t, ctx, db, wanted.Key, true)
	assertIndexedStart(t, ctx, db, "Probe:missing", false)
	if err := db.Close(); err != nil {
		t.Fatalf("close seeded Rhiza: %v", err)
	}

	raw, err := latticedb.Open(filepath.Join(dir, "latticedb", "graph.ltdb"), latticedb.OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("open persisted graph store: %v", err)
	}
	explanation, err := raw.ExplainContext(ctx, testRecordByKeyQuery, map[string]any{"key": wanted.Key}, latticedb.QueryOptions{})
	if err != nil {
		_ = raw.Close()
		t.Fatalf("explain exact-key query: %v", err)
	}
	if len(explanation.Root.Children) == 0 {
		_ = raw.Close()
		t.Fatalf("exact-key plan has no operators: %+v", explanation.Root)
	}
	operator := explanation.Root.Children[0]
	if operator.Name != "NodeIndexSeek" || operator.Access != "node_property:YeoulRecord.key" {
		_ = raw.Close()
		t.Fatalf("exact-key operator = %+v, want NodeIndexSeek on YeoulRecord.key", operator)
	}
	inExplanation, err := raw.ExplainContext(ctx, recordsByKeysQuery, map[string]any{"keys": []any{records[0].Key, wanted.Key}}, latticedb.QueryOptions{})
	if err != nil {
		_ = raw.Close()
		t.Fatalf("explain batch-key IN query: %v", err)
	}
	if len(inExplanation.Root.Children) == 0 || inExplanation.Root.Children[0].Name != "NodeIndexSeek" || inExplanation.Root.Children[0].Access != "node_property_in:YeoulRecord.key" {
		_ = raw.Close()
		t.Fatalf("batch-key IN operator = %+v, want NodeIndexSeek on node_property_in:YeoulRecord.key", inExplanation.Root)
	}
	result, err := raw.QueryContext(ctx, testRecordByKeyQuery, map[string]any{"key": wanted.Key}, latticedb.QueryOptions{MaxWork: 512})
	if err != nil {
		_ = raw.Close()
		t.Fatalf("bounded exact-key query: %v", err)
	}
	if len(result.Rows) != 1 {
		_ = raw.Close()
		t.Fatalf("bounded exact-key rows = %d, want 1", len(result.Rows))
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close persisted graph store: %v", err)
	}

	db, err = Open(dir)
	if err != nil {
		t.Fatalf("reopen Rhiza: %v", err)
	}
	defer func() { _ = db.Close() }()
	assertIndexedStart(t, ctx, db, wanted.Key, true)
	updated := wanted
	updated.Payload = `{"updated":true}`
	if err := db.Apply(ctx, "graph-index-update", []Record{updated}); err != nil {
		t.Fatalf("update indexed record: %v", err)
	}
	assertIndexedStart(t, ctx, db, wanted.Key, true)
	query, err := db.db.GraphQuery(ctx, engine.GraphQueryRequest{
		Cypher: testRecordByKeyQuery, Args: map[string]any{"key": wanted.Key}, Consistency: engine.ConsistencyLocal,
	})
	if err != nil {
		t.Fatalf("query updated record: %v", err)
	}
	if len(query.Rows) != 1 || len(query.Rows[0]) != 6 || query.Rows[0][3] != updated.Payload {
		t.Fatalf("updated record rows = %#v, want payload %q", query.Rows, updated.Payload)
	}
	replayed, err := db.Records(ctx)
	if err != nil {
		t.Fatalf("Records() after reopen: %v", err)
	}
	if len(replayed) != len(records) {
		t.Fatalf("Records() count = %d, want %d", len(replayed), len(records))
	}
}

func assertIndexedStart(t *testing.T, ctx context.Context, db *DB, key string, wantFound bool) {
	t.Helper()
	result, err := db.db.GraphReachable(ctx, engine.GraphReachableRequest{
		StartLabel:      "YeoulRecord",
		StartProperty:   "key",
		StartValue:      key,
		EdgeType:        "INDEX_PROBE",
		ResultProperty:  "key",
		MaxDepth:        1,
		MaxResults:      1,
		MaxScannedEdges: 1,
		MaxBytes:        1024,
		Consistency:     engine.ConsistencyLocal,
	})
	if err != nil {
		t.Fatalf("indexed start lookup for %q: %v", key, err)
	}
	if result.StartFound != wantFound {
		t.Fatalf("indexed start lookup for %q found = %t, want %t", key, result.StartFound, wantFound)
	}
}
