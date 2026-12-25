package yeoul

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	rhizastore "github.com/mrchypark/yeoul/internal/storage/rhiza"
)

type fakeManagedBackend struct {
	mu           sync.Mutex
	records      map[string]rhizastore.Record
	writeCalls   int
	closeCalls   int
	unknownNext  bool
	conflictOnce bool
}

func newFakeManagedBackend() *fakeManagedBackend {
	return &fakeManagedBackend{
		records: make(map[string]rhizastore.Record),
	}
}

func (b *fakeManagedBackend) GetRecord(_ context.Context, kind, id string) (rhizastore.Record, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := rhizastore.EncodeRecordKey(kind, id)
	rec, ok := b.records[key]
	if !ok || rec.Deleted {
		return rhizastore.Record{}, false, nil
	}
	return rec, true, nil
}

func (b *fakeManagedBackend) GetRecords(_ context.Context, keys []rhizastore.RecordKey) ([]rhizastore.Record, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []rhizastore.Record
	for _, k := range keys {
		key := rhizastore.EncodeRecordKey(k.Kind, k.ID)
		if rec, ok := b.records[key]; ok && !rec.Deleted {
			out = append(out, rec)
		}
	}
	return out, nil
}

func (b *fakeManagedBackend) ListRecords(_ context.Context, kinds []string) ([]rhizastore.Record, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var kindSet map[string]bool
	if len(kinds) > 0 {
		kindSet = make(map[string]bool, len(kinds))
		for _, k := range kinds {
			kindSet[k] = true
		}
	}
	var out []rhizastore.Record
	for _, rec := range b.records {
		if rec.Deleted {
			continue
		}
		if kindSet != nil && !kindSet[rec.Kind] {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

func (b *fakeManagedBackend) WriteRecords(_ context.Context, _ string, writes []rhizastore.RecordWrite) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.writeCalls++
	if b.unknownNext {
		b.unknownNext = false
		return rhizastore.ErrCommitUnknown
	}
	if b.conflictOnce {
		b.conflictOnce = false
		return rhizastore.ErrCASConflict
	}
	for _, w := range writes {
		key := w.Record.Key
		if key == "" {
			key = rhizastore.EncodeRecordKey(w.Record.Kind, w.Record.ID)
		}
		if w.ExpectedVersion != nil {
			cur, found := b.records[key]
			var curVer uint64
			if found && !cur.Deleted {
				curVer = cur.Version
			}
			if curVer != *w.ExpectedVersion {
				return rhizastore.ErrCASConflict
			}
		}
	}
	for _, w := range writes {
		rec := w.Record
		if rec.Key == "" {
			rec.Key = rhizastore.EncodeRecordKey(rec.Kind, rec.ID)
		}
		cur := b.records[rec.Key]
		rec.Version = cur.Version + 1
		b.records[rec.Key] = rec
	}
	return nil
}

func (b *fakeManagedBackend) Search(_ context.Context, query string) ([]rhizastore.Record, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []rhizastore.Record
	for _, rec := range b.records {
		if rec.Deleted || rec.Kind == "FactSlot" {
			continue
		}
		if strings.Contains(strings.ToLower(rec.SearchText), strings.ToLower(query)) {
			out = append(out, rhizastore.Record{Kind: rec.Kind, ID: rec.ID})
		}
	}
	return out, nil
}

func (*fakeManagedBackend) Ready(context.Context) error { return nil }

func (b *fakeManagedBackend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closeCalls++
	return nil
}

func TestOpenManagedLoadsSavesAndDoesNotCloseBackend(t *testing.T) {
	ctx := context.Background()
	backend := newFakeManagedBackend()
	eng, err := OpenManaged(ctx, backend)
	if err != nil {
		t.Fatal(err)
	}

	created, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "managed state"})
	if err != nil {
		t.Fatal(err)
	}
	if backend.writeCalls == 0 {
		t.Fatal("managed save did not call WriteRecords")
	}
	if err := eng.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if backend.closeCalls != 0 {
		t.Fatalf("backend Close calls = %d, want 0", backend.closeCalls)
	}

	reopened, err := OpenManaged(ctx, backend)
	if err != nil {
		t.Fatal(err)
	}
	episode, err := reopened.GetEpisode(ctx, created.EpisodeID)
	if err != nil {
		t.Fatal(err)
	}
	if episode.Content != "managed state" {
		t.Fatalf("episode content = %q", episode.Content)
	}
	if err := reopened.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if backend.closeCalls != 0 {
		t.Fatalf("backend Close calls after reopen = %d, want 0", backend.closeCalls)
	}
}

func TestOpenManagedMultiActiveSyncAndCASRetry(t *testing.T) {
	ctx := context.Background()
	backend := newFakeManagedBackend()
	eng1, err := OpenManaged(ctx, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer eng1.Close(ctx)
	eng2, err := OpenManaged(ctx, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close(ctx)

	ep1, err := eng1.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "from node 1"})
	if err != nil {
		t.Fatal(err)
	}
	got1, err := eng2.GetEpisode(ctx, ep1.EpisodeID)
	if err != nil || got1.Content != "from node 1" {
		t.Fatalf("eng2.GetEpisode = %v, %v", got1, err)
	}
	ep2, err := eng2.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "from node 2"})
	if err != nil {
		t.Fatal(err)
	}
	if ep2.EpisodeID == ep1.EpisodeID {
		t.Fatalf("duplicate episode ID %q across multi-active engines", ep2.EpisodeID)
	}
	got2, err := eng1.GetEpisode(ctx, ep2.EpisodeID)
	if err != nil || got2.Content != "from node 2" {
		t.Fatalf("eng1.GetEpisode = %v, %v", got2, err)
	}
}

func TestOpenManagedSnapshotSyncsAndCASConflictRetries(t *testing.T) {
	ctx := context.Background()
	backend := newFakeManagedBackend()

	eng1, err := OpenManaged(ctx, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer eng1.Close(ctx)

	eng2, err := OpenManaged(ctx, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close(ctx)

	ep1, err := eng1.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "snapshot sync"})
	if err != nil {
		t.Fatal(err)
	}

	snap, err := Snapshot(ctx, eng2)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Episodes) != 1 || snap.Episodes[ep1.EpisodeID].Content != "snapshot sync" {
		t.Fatalf("Snapshot episodes = %+v, want %s", snap.Episodes, ep1.EpisodeID)
	}

	backend.conflictOnce = true
	ent, err := eng2.UpsertEntity(ctx, EntityInput{Type: "Service", CanonicalName: "yeoul", StableKey: "yeoul"})
	if err != nil {
		t.Fatalf("UpsertEntity after CAS conflict retry failed: %v", err)
	}
	gotEnt, err := eng1.GetEntity(ctx, ent.ID)
	if err != nil || gotEnt.CanonicalName != "yeoul" {
		t.Fatalf("eng1.GetEntity = %v, %v", gotEnt, err)
	}
	if _, ok := gotEnt.Metadata[entityHistoryKey]; ok {
		t.Fatalf("unexpected inline _history in entity metadata: %+v", gotEnt.Metadata)
	}
}

func TestOpenManagedEpisode64KiBLimitAndBatchChunking(t *testing.T) {
	ctx := context.Background()
	backend := newFakeManagedBackend()
	eng, err := OpenManaged(ctx, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close(ctx)

	// Single episode > 64 KiB must be rejected before hitting backend.
	beforeWrites := backend.writeCalls
	_, err = eng.IngestEpisode(ctx, EpisodeInput{
		Kind:    "note",
		Content: strings.Repeat("a", (64<<10)+1),
	})
	if err == nil {
		t.Fatal("expected error for >64 KiB episode")
	}
	if backend.writeCalls != beforeWrites {
		t.Fatalf("oversized episode triggered %d backend writes", backend.writeCalls-beforeWrites)
	}

	// Batch totaling > 64 KiB across multiple smaller episodes must chunk cleanly.
	var batch BatchInput
	for i := 0; i < 4; i++ {
		batch.Episodes = append(batch.Episodes, EpisodeInput{
			Kind:    "note",
			Content: strings.Repeat("b", 24<<10),
		})
	}
	res, err := eng.IngestBatch(ctx, batch)
	if err != nil {
		t.Fatalf("IngestBatch chunked failed: %v", err)
	}
	if len(res.EpisodeIDs) != 4 {
		t.Fatalf("IngestBatch EpisodeIDs = %d, want 4", len(res.EpisodeIDs))
	}
	if backend.writeCalls-beforeWrites < 2 {
		t.Fatalf("expected >=2 chunked WriteRecords calls, got %d", backend.writeCalls-beforeWrites)
	}
}

func TestOpenManagedErrCommitUnknownDoesNotPoisonPod(t *testing.T) {
	ctx := context.Background()
	backend := newFakeManagedBackend()
	eng, err := OpenManaged(ctx, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close(ctx)

	backend.unknownNext = true
	if _, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "ambiguous"}); err == nil {
		t.Fatal("expected ErrCommitUnknown failure")
	}
	// Next request on the same stateless Pod engine must still succeed.
	ep, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "healthy again"})
	if err != nil {
		t.Fatalf("subsequent IngestEpisode after ErrCommitUnknown failed: %v", err)
	}
	got, err := eng.GetEpisode(ctx, ep.EpisodeID)
	if err != nil || got.Content != "healthy again" {
		t.Fatalf("GetEpisode = %v, %v", got, err)
	}
}

func TestOpenManagedRepeatedWritesLifecycleAndFullTextSearch(t *testing.T) {
	ctx := context.Background()
	backend := newFakeManagedBackend()
	eng1, err := OpenManaged(ctx, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer eng1.Close(ctx)
	eng2, err := OpenManaged(ctx, backend)
	if err != nil {
		t.Fatal(err)
	}
	defer eng2.Close(ctx)

	// Repeated UpsertEntity must not brick on seed:* revisions.
	ent1, err := eng1.UpsertEntity(ctx, EntityInput{
		Type: "Service", CanonicalName: "yeoul", StableKey: "yeoul",
		Metadata: map[string]any{"step": 1},
	})
	if err != nil {
		t.Fatalf("first UpsertEntity: %v", err)
	}
	ent2, err := eng2.UpsertEntity(ctx, EntityInput{
		Type: "Service", CanonicalName: "yeoul", StableKey: "yeoul",
		Metadata: map[string]any{"step": 2},
	})
	if err != nil {
		t.Fatalf("second UpsertEntity: %v", err)
	}
	if ent2.ID != ent1.ID || ent2.Metadata["step"] != float64(2) && ent2.Metadata["step"] != 2 {
		t.Fatalf("updated entity = %+v", ent2)
	}

	// Cross-kind explicit ID collision must fail with ErrLifecycleInvalid, not ErrCASConflict.
	if _, err := eng1.IngestEpisode(ctx, EpisodeInput{ID: ent1.ID, Kind: "note", Content: "collide"}); err == nil {
		t.Fatal("expected cross-kind ID collision error")
	}

	ep, err := eng1.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "quorum status"})
	if err != nil {
		t.Fatal(err)
	}

	// AssertFact (Cardinality: one), SupersedeFact, RetractFact.
	f1, err := eng1.AssertFact(ctx, FactInput{
		SubjectID: ent1.ID, Predicate: "status", ValueText: "init",
		Cardinality: "one", SupportingEpisodeIDs: []string{ep.EpisodeID},
	})
	if err != nil {
		t.Fatalf("AssertFact: %v", err)
	}
	// Second AssertFact on the same cardinality=one slot must fail with YEOUL_FACT_CONFLICT.
	if _, err := eng2.AssertFact(ctx, FactInput{
		SubjectID: ent1.ID, Predicate: "status", ValueText: "active",
		Cardinality: "one", SupportingEpisodeIDs: []string{ep.EpisodeID},
	}); err == nil {
		t.Fatal("expected YEOUL_FACT_CONFLICT on occupied cardinality=one slot")
	}

	// Cross-space GetRecord must hide f1.
	if _, err := eng1.GetRecord(ctx, GetRecordRequest{Kind: "fact", ID: f1.ID, Meta: QueryMeta{SpaceID: "other-space"}}); err == nil {
		t.Fatal("expected cross-space GetRecord to be hidden")
	}

	sup, err := eng1.SupersedeFact(ctx, f1.ID, FactInput{
		SubjectID: ent1.ID, Predicate: "status", ValueText: "draining",
		SupportingEpisodeIDs: []string{ep.EpisodeID},
	}, "drain test")
	if err != nil {
		t.Fatalf("SupersedeFact: %v", err)
	}
	// GetRecord returns the superseded fact with Status="superseded"; LookupFacts hides it when IncludeInactive=false.
	gotRec, err := eng2.GetRecord(ctx, GetRecordRequest{Kind: "fact", ID: f1.ID})
	if err != nil {
		t.Fatalf("GetRecord(superseded f1): %v", err)
	}
	if gotFact, ok := gotRec.Record.(*Fact); !ok || gotFact.Status != factStatusSuperseded {
		t.Fatalf("GetRecord(f1) status = %+v, want superseded", gotRec.Record)
	}
	lookup, err := eng2.LookupFacts(ctx, FactLookupRequest{SubjectIDs: []string{ent1.ID}, Predicates: []string{"status"}})
	if err != nil {
		t.Fatalf("LookupFacts: %v", err)
	}
	if len(lookup.Facts) != 1 || lookup.Facts[0].ID != sup.NewFactID {
		t.Fatalf("LookupFacts = %+v, want only active %s", lookup.Facts, sup.NewFactID)
	}
	if _, err := eng2.RetractFact(ctx, sup.NewFactID, "retract test"); err != nil {
		t.Fatalf("RetractFact: %v", err)
	}

	// SearchModeFullText must work via backend.Search.
	sr, err := eng1.Search(ctx, SearchRequest{QueryText: "quorum", Mode: SearchModeFullText, Types: []string{"episode"}})
	if err != nil {
		t.Fatalf("SearchModeFullText: %v", err)
	}
	if len(sr.Hits) == 0 {
		t.Fatalf("expected SearchModeFullText hit for quorum, got sr=%+v", sr)
	}
}

type watchableManagedBackend struct {
	*fakeManagedBackend
	tipCh     chan uint64
	listCalls int
}

func (b *watchableManagedBackend) ListRecords(ctx context.Context, kinds []string) ([]rhizastore.Record, error) {
	b.listCalls++
	return b.fakeManagedBackend.ListRecords(ctx, kinds)
}

func (b *watchableManagedBackend) WatchTip() (<-chan uint64, func(), error) {
	return b.tipCh, func() { close(b.tipCh) }, nil
}

func TestManagedWatchTipReadCacheAndInvalidation(t *testing.T) {
	ctx := context.Background()
	wb := &watchableManagedBackend{
		fakeManagedBackend: newFakeManagedBackend(),
		tipCh:              make(chan uint64, 4),
	}
	eng, err := OpenManaged(ctx, wb)
	if err != nil {
		t.Fatalf("OpenManaged: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	ent, err := eng.UpsertEntity(ctx, EntityInput{Namespace: "svc", Type: "Service", CanonicalName: "cache-svc"})
	if err != nil {
		t.Fatalf("UpsertEntity: %v", err)
	}

	// First LookupFacts populates cache (1 ListRecords call).
	if _, err := eng.LookupFacts(ctx, FactLookupRequest{SubjectIDs: []string{ent.ID}}); err != nil {
		t.Fatalf("first LookupFacts: %v", err)
	}
	if wb.listCalls != 1 {
		t.Fatalf("listCalls after 1st lookup = %d, want 1", wb.listCalls)
	}

	// Second LookupFacts hits cache (still 1 ListRecords call).
	if _, err := eng.LookupFacts(ctx, FactLookupRequest{SubjectIDs: []string{ent.ID}}); err != nil {
		t.Fatalf("second LookupFacts: %v", err)
	}
	if wb.listCalls != 1 {
		t.Fatalf("listCalls after cached lookup = %d, want 1", wb.listCalls)
	}

	// WatchTip notification invalidates cache, causing next read to re-list.
	wb.tipCh <- 42
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := eng.LookupFacts(ctx, FactLookupRequest{SubjectIDs: []string{ent.ID}}); err != nil {
			t.Fatalf("post-tip LookupFacts: %v", err)
		}
		if wb.listCalls >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("WatchTip did not invalidate managed read cache")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
