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

func TestYeoulGraphNodePropertyIndexProfile(t *testing.T) {
	want := []engine.GraphNodePropertyIndex{{Label: "YeoulRecord", Property: "key"}}
	if got := yeoulGraphNodePropertyIndexes(); !slices.Equal(got, want) {
		t.Fatalf("Yeoul graph index profile = %#v, want %#v", got, want)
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
	explanation, err := raw.ExplainContext(ctx, recordByKeyQuery, map[string]any{"key": wanted.Key}, latticedb.QueryOptions{})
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
	result, err := raw.QueryContext(ctx, recordByKeyQuery, map[string]any{"key": wanted.Key}, latticedb.QueryOptions{MaxWork: 512})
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
		Cypher: recordByKeyQuery, Args: map[string]any{"key": wanted.Key}, Consistency: engine.ConsistencyLocal,
	})
	if err != nil {
		t.Fatalf("query updated record: %v", err)
	}
	if len(query.Rows) != 1 || len(query.Rows[0]) != 6 || query.Rows[0][3] != updated.Payload {
		t.Fatalf("updated record rows = %#v, want payload %q", query.Rows, updated.Payload)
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
