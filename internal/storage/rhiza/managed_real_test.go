//go:build linux || darwin

package rhiza

import (
	"context"
	"errors"
	"testing"
	"time"

	engine "github.com/mrchypark/rhiza"
	"github.com/mrchypark/rhiza/pkg/managedsql"
)

type realLocalManagedHost struct {
	db *engine.DB
}

func (h *realLocalManagedHost) GraphExecute(ctx context.Context, cmd engine.GraphCommand) (engine.GraphExecuteResponse, error) {
	return h.db.GraphExecute(ctx, cmd)
}

func (h *realLocalManagedHost) GraphQuery(ctx context.Context, req engine.GraphQueryRequest) (engine.GraphResult, error) {
	req.Consistency = engine.ConsistencyLocal
	return h.db.GraphQuery(ctx, req)
}

func (h *realLocalManagedHost) RecoverRequest(ctx context.Context, req engine.RequestStatusRequest) (managedsql.RecoveryResult, error) {
	st, err := h.db.RequestStatus(ctx, req)
	if err != nil {
		return managedsql.RecoveryResult{}, err
	}
	var graphResp *engine.GraphExecuteResponse
	if st.Receipt != nil {
		graphResp = &engine.GraphExecuteResponse{MutationReceipt: *st.Receipt}
	}
	return managedsql.RecoveryResult{Kind: req.Kind, RequestID: []byte(req.RequestID), Graph: graphResp}, nil
}

func (*realLocalManagedHost) Ready(context.Context) error              { return nil }
func (h *realLocalManagedHost) WatchTip() (<-chan uint64, func(), error) { return h.db.WatchTip() }
func (h *realLocalManagedHost) Close() error                           { return h.db.Close() }

func TestManagedBackendRealRhizaCypherAtomicityAndQueries(t *testing.T) {
	ctx := context.Background()
	db, err := engine.Open(ctx, engine.Config{
		Local:                         true,
		NodeID:                        "yeoul-real-test",
		DataDir:                       t.TempDir(),
		LocalGraphNodePropertyIndexes: []engine.GraphNodePropertyIndex{{Label: "YeoulRecord", Property: "key"}},
	})
	if err != nil {
		t.Fatalf("open real rhiza: %v", err)
	}
	defer db.Close()

	backend := &managedBackend{host: &realLocalManagedHost{db: db}}

	// 1. Conditional create (ExpectedVersion = 0).
	ent1 := Record{Kind: "Entity", ID: "ent-1", Payload: `{"id":"ent-1"}`, SearchText: "alpha beta"}
	if err := backend.WriteRecords(ctx, "req-1", []RecordWrite{{Record: ent1, ExpectedVersion: uint64Ptr(0)}}); err != nil {
		t.Fatalf("create ent-1: %v", err)
	}
	got, found, err := backend.GetRecord(ctx, "Entity", "ent-1")
	if err != nil || !found || got.Version != 1 {
		t.Fatalf("GetRecord(ent-1) = %+v, found:%v, err:%v", got, found, err)
	}

	// 2. Partial CAS conflict: condCreate(ent-2, &0) + stale condUpdate(ent-1, &99) MUST NOT commit ent-2!
	ent2 := Record{Kind: "Entity", ID: "ent-2", Payload: `{"id":"ent-2"}`, SearchText: "gamma"}
	ent1Updated := Record{Kind: "Entity", ID: "ent-1", Payload: `{"id":"ent-1","v":2}`, SearchText: "alpha beta"}
	err = backend.WriteRecords(ctx, "req-conflict", []RecordWrite{
		{Record: ent2, ExpectedVersion: uint64Ptr(0)},
		{Record: ent1Updated, ExpectedVersion: uint64Ptr(99)},
	})
	if !errors.Is(err, ErrCASConflict) {
		t.Fatalf("partial CAS conflict error = %v, want ErrCASConflict", err)
	}
	if _, found, err := backend.GetRecord(ctx, "Entity", "ent-2"); err != nil || found {
		t.Fatalf("ent-2 leaked on failed partial CAS: found=%v err=%v", found, err)
	}

	// 2b. Pre-flight conflict guard: condUpdate(ent-1, &1) + conflicting condCreate(ent-1, &0)
	// must be rejected before mutating ent-1.
	err = backend.WriteRecords(ctx, "req-conflict-reverse", []RecordWrite{
		{Record: ent1Updated, ExpectedVersion: uint64Ptr(1)},
		{Record: ent1, ExpectedVersion: uint64Ptr(0)},
	})
	if !errors.Is(err, ErrCASConflict) {
		t.Fatalf("reverse partial CAS conflict error = %v, want ErrCASConflict", err)
	}
	if gotAfter, foundAfter, err := backend.GetRecord(ctx, "Entity", "ent-1"); err != nil || !foundAfter || gotAfter.Version != 1 || gotAfter.Payload != ent1.Payload {
		t.Fatalf("ent-1 mutated on failed reverse partial CAS: got=%+v found=%v err=%v", gotAfter, foundAfter, err)
	}

	// 3. Valid multi-record CAS: condCreate(ent-2, &0) + condUpdate(ent-1, &1) + uncond(rev-1).
	rev1 := Record{Kind: "EntityRevision", ID: "rev-1", Payload: `{"id":"rev-1"}`}
	err = backend.WriteRecords(ctx, "req-2", []RecordWrite{
		{Record: ent2, ExpectedVersion: uint64Ptr(0)},
		{Record: ent1Updated, ExpectedVersion: uint64Ptr(1)},
		{Record: rev1},
	})
	if err != nil {
		t.Fatalf("valid multi-record WriteRecords: %v", err)
	}

	got1, found1, err := backend.GetRecord(ctx, "Entity", "ent-1")
	if err != nil || !found1 || got1.Version != 2 || got1.Payload != ent1Updated.Payload {
		t.Fatalf("ent-1 after update = %+v, found:%v, err:%v", got1, found1, err)
	}
	got2, found2, err := backend.GetRecord(ctx, "Entity", "ent-2")
	if err != nil || !found2 || got2.Version != 1 {
		t.Fatalf("ent-2 after create = %+v, found:%v, err:%v", got2, found2, err)
	}

	// 4. Soft-delete ent-2, then recreate with ExpectedVersion = 0.
	ent2Deleted := Record{Kind: "Entity", ID: "ent-2", Payload: `{"id":"ent-2"}`, Deleted: true}
	if err := backend.WriteRecords(ctx, "req-del", []RecordWrite{{Record: ent2Deleted, ExpectedVersion: uint64Ptr(1)}}); err != nil {
		t.Fatalf("soft-delete ent-2: %v", err)
	}
	if _, found, err := backend.GetRecord(ctx, "Entity", "ent-2"); err != nil || found {
		t.Fatalf("soft-deleted ent-2 still visible: found=%v err=%v", found, err)
	}
	if err := backend.WriteRecords(ctx, "req-recreate", []RecordWrite{{Record: ent2, ExpectedVersion: uint64Ptr(0)}}); err != nil {
		t.Fatalf("recreate soft-deleted ent-2 with ExpectedVersion=0: %v", err)
	}
	got2Recreated, found2Recreated, err := backend.GetRecord(ctx, "Entity", "ent-2")
	if err != nil || !found2Recreated || got2Recreated.Deleted {
		t.Fatalf("recreated ent-2 = %+v, found:%v, err:%v", got2Recreated, found2Recreated, err)
	}

	// 5. GetRecords, ListRecords, Search.
	batch, err := backend.GetRecords(ctx, []RecordKey{{Kind: "Entity", ID: "ent-1"}, {Kind: "Entity", ID: "ent-2"}})
	if err != nil || len(batch) != 2 {
		t.Fatalf("GetRecords = %d, %v; want 2, nil", len(batch), err)
	}
	list, err := backend.ListRecords(ctx, []string{"Entity"})
	if err != nil || len(list) != 2 {
		t.Fatalf("ListRecords(Entity) = %d, %v; want 2, nil", len(list), err)
	}
	hits, err := backend.Search(ctx, "alpha")
	if err != nil || len(hits) != 1 || hits[0].ID != "ent-1" {
		t.Fatalf("Search(alpha) = %+v, %v; want [ent-1]", hits, err)
	}

	// 6. WatchTip zero-consensus local apply wakeup (Rhiza v0.52+).
	tipCh, cancelWatch, err := backend.WatchTip()
	if err != nil {
		t.Fatalf("WatchTip: %v", err)
	}
	defer cancelWatch()
	ent3 := Record{Kind: "Entity", ID: "ent-3", Payload: `{"id":"ent-3"}`, SearchText: "watch"}
	if err := backend.WriteRecords(ctx, "req-watch", []RecordWrite{{Record: ent3, ExpectedVersion: uint64Ptr(0)}}); err != nil {
		t.Fatalf("create ent-3 for WatchTip: %v", err)
	}
	select {
	case tip := <-tipCh:
		if tip == 0 {
			t.Fatal("WatchTip returned zero tip after committed write")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for WatchTip wakeup after WriteRecords")
	}
}
