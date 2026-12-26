package yeoul

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	json "github.com/goccy/go-json"
	rhizastore "github.com/mrchypark/yeoul/internal/storage/rhiza"
)

const (
	maxManagedEpisodeBytes    = 64 << 10
	maxManagedBatchChunkBytes = 80 << 10
	maxManagedCASAttempts     = 6
)

var managedIDSeq atomic.Uint64

// OpenManaged opens a stateless record-level Multi-Active Yeoul engine over an
// already-owned managed Rhiza backend. The returned engine does not take
// ownership of the backend connection.
func OpenManaged(ctx context.Context, backend rhizastore.Backend) (Engine, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if backend == nil {
		return nil, errors.New("managed Rhiza backend is required")
	}
	m := &managedEngine{backend: backend}
	if watcher, ok := backend.(interface {
		WatchTip() (<-chan uint64, func(), error)
	}); ok {
		if tipCh, cancel, err := watcher.WatchTip(); err == nil && tipCh != nil && cancel != nil {
			m.cacheEnabled = true
			m.cancelWatch = cancel
			m.watchWG.Add(1)
			go func() {
				defer m.watchWG.Done()
				for range tipCh {
					m.invalidateCache()
				}
			}()
		}
	}
	return m, nil
}

type managedEngine struct {
	backend      rhizastore.Backend
	cacheEnabled bool
	cacheMu      sync.RWMutex
	cached       *engine
	cacheValid   bool
	cacheGen     uint64
	closeOnce    sync.Once
	cancelWatch  func()
	watchWG      sync.WaitGroup
}

var (
	_ Engine      = (*managedEngine)(nil)
	_ Snapshotter = (*managedEngine)(nil)
)

func (m *managedEngine) Close(context.Context) error {
	m.closeOnce.Do(func() {
		if m.cancelWatch != nil {
			m.cancelWatch()
			m.watchWG.Wait()
		}
		m.invalidateCache()
	})
	return nil
}

// WatchTip subscribes to zero-consensus local apply wakeups from the managed Rhiza backend.
func (m *managedEngine) WatchTip() (<-chan uint64, func(), error) {
	watcher, ok := m.backend.(interface {
		WatchTip() (<-chan uint64, func(), error)
	})
	if !ok {
		return nil, nil, errorf(ErrNotSupported, "watch tip is not available on this managed backend", nil, nil)
	}
	return watcher.WatchTip()
}

func (m *managedEngine) invalidateCache() {
	m.cacheMu.Lock()
	m.cacheValid = false
	m.cached = nil
	m.cacheGen++
	m.cacheMu.Unlock()
}

func (m *managedEngine) writeRecords(ctx context.Context, reqID string, writes []rhizastore.RecordWrite) error {
	err := m.backend.WriteRecords(ctx, reqID, writes)
	m.invalidateCache()
	return err
}

func newManagedRandomID(prefix string) string {
	seq := managedIDSeq.Add(1)
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s_%013x_%06x", prefix, uint64(time.Now().UnixMicro()), seq&0xffffff)
	}
	return fmt.Sprintf("%s_%013x_%06x_%s", prefix, uint64(time.Now().UnixMicro()), seq&0xffffff, hex.EncodeToString(raw[:]))
}

type managedSearchStore struct {
	backend rhizastore.Backend
}

func (*managedSearchStore) Load() (*persistedState, error) {
	s := emptyPersistedState()
	return &s, nil
}
func (*managedSearchStore) Save(persistedState) error { return nil }
func (*managedSearchStore) Close() error              { return nil }

func (s *managedSearchStore) SearchCandidates(ctx context.Context, query string, _ map[string]int) (map[string]float64, error) {
	rows, err := s.backend.Search(ctx, query)
	if err != nil {
		return nil, err
	}
	scores := make(map[string]float64, len(rows))
	for i, row := range rows {
		scores[row.Kind+"\x00"+row.ID] = float64(len(rows) - i)
	}
	return scores, nil
}

func (m *managedEngine) hydrateRecords(records []rhizastore.Record) (*engine, map[string]uint64, error) {
	state := emptyPersistedState()
	// Managed HA records already use EntityRevision/FactRevision directly;
	// mark bitemporal migration seeded so applyState never synthesizes seed:* revisions.
	state.MigrationWatermarks[bitemporalWatermark] = MigrationWatermark{
		ID:        bitemporalWatermark,
		AppliedAt: time.Now().UTC(),
	}
	versions := make(map[string]uint64, len(records))
	for _, rec := range records {
		if rec.Deleted || rec.Kind == "FactSlot" {
			if rec.Kind == "FactSlot" && !rec.Deleted {
				versions[rec.Kind+"\x00"+rec.ID] = rec.Version
			}
			continue
		}
		if err := decodeRhizaStateRecord(&state, rec.Kind, rec.ID, rec.Payload); err != nil {
			return nil, nil, errorf(ErrStorageFailed, "decode managed Rhiza record", map[string]any{"kind": rec.Kind, "id": rec.ID}, err)
		}
		versions[rec.Kind+"\x00"+rec.ID] = rec.Version
	}
	eng := newEngine(Config{Driver: StorageDriverRhiza}, &managedSearchStore{backend: m.backend})
	eng.idGen = newManagedRandomID
	eng.applyState(state)
	return eng, versions, nil
}

func (m *managedEngine) hydrateKinds(ctx context.Context, kinds []string) (*engine, map[string]uint64, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if m.cacheEnabled {
		m.cacheMu.RLock()
		if m.cacheValid && m.cached != nil {
			eng := m.cached
			m.cacheMu.RUnlock()
			return eng, nil, nil
		}
		gen := m.cacheGen
		m.cacheMu.RUnlock()

		rows, err := m.backend.ListRecords(ctx, nil)
		if err != nil {
			return nil, nil, errorf(ErrStorageFailed, "list managed Rhiza records", nil, err)
		}
		eng, versions, err := m.hydrateRecords(rows)
		if err != nil {
			return nil, nil, err
		}
		m.cacheMu.Lock()
		if m.cacheGen == gen {
			m.cached = eng
			m.cacheValid = true
		}
		m.cacheMu.Unlock()
		return eng, versions, nil
	}
	rows, err := m.backend.ListRecords(ctx, kinds)
	if err != nil {
		return nil, nil, errorf(ErrStorageFailed, "list managed Rhiza records", nil, err)
	}
	return m.hydrateRecords(rows)
}

func (m *managedEngine) fetchGlobalIDRecords(ctx context.Context, ids ...string) ([]rhizastore.Record, error) {
	var keys []rhizastore.RecordKey
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		for _, kind := range []string{"Source", "Episode", "Entity", "Fact"} {
			keys = append(keys, rhizastore.RecordKey{Kind: kind, ID: id})
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	rows, err := m.backend.GetRecords(ctx, keys)
	if err != nil {
		return nil, errorf(ErrStorageFailed, "check managed Rhiza record IDs", nil, err)
	}
	return rows, nil
}

func mergeRecordSlices(groups ...[]rhizastore.Record) []rhizastore.Record {
	seen := make(map[string]struct{})
	var out []rhizastore.Record
	for _, g := range groups {
		for _, r := range g {
			k := r.Kind + "\x00" + r.ID
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, r)
		}
	}
	return out
}

func encodeManagedRecord[T any](kind, id string, value T) (rhizastore.Record, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return rhizastore.Record{}, fmt.Errorf("marshal %s %q: %w", kind, id, err)
	}
	return rhizastore.Record{
		Key:        rhizastore.EncodeRecordKey(kind, id),
		Kind:       kind,
		ID:         id,
		Payload:    string(payload),
		SearchText: latticeRecordSearchText(value),
	}, nil
}

func validateManagedEpisodePayload(ep Episode) error {
	if len(ep.Content) > maxManagedEpisodeBytes {
		return errorf(ErrInputInvalid, "episode content exceeds 64 KiB managed limit", map[string]any{
			"content_bytes": len(ep.Content),
			"limit_bytes":   maxManagedEpisodeBytes,
		}, nil)
	}
	rec, err := encodeManagedRecord("Episode", ep.ID, ep)
	if err != nil {
		return err
	}
	if len(rec.Payload) > maxManagedEpisodeBytes {
		return errorf(ErrInputInvalid, "episode payload exceeds 64 KiB managed limit", map[string]any{
			"payload_bytes": len(rec.Payload),
			"limit_bytes":   maxManagedEpisodeBytes,
		}, nil)
	}
	return nil
}

func mapManagedWriteError(err error) error {
	var tooLarge *rhizastore.MutationTooLargeError
	if errors.As(err, &tooLarge) {
		return errorf(ErrInputInvalid, "managed Rhiza mutation exceeds supported limit", map[string]any{
			"encoded_bytes": tooLarge.EncodedBytes,
			"limit_bytes":   tooLarge.Limit,
		}, err)
	}
	if errors.Is(err, rhizastore.ErrCommitUnknown) {
		return errorf(ErrStorageFailed, "storage commit outcome is unknown; retry request", nil, errors.Join(errStorageOutcomeUnknown, err))
	}
	if errors.Is(err, rhizastore.ErrCASConflict) {
		return err
	}
	return errorf(ErrStorageFailed, "write managed Rhiza records", nil, err)
}

func (m *managedEngine) withCASRetry(ctx context.Context, fn func() error) error {
	for attempt := 0; attempt < maxManagedCASAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if err == nil {
			return nil
		}
		if errors.Is(err, rhizastore.ErrCASConflict) && attempt+1 < maxManagedCASAttempts {
			backoff := time.Duration(5+attempt*5) * time.Millisecond
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		if errors.Is(err, rhizastore.ErrCASConflict) {
			return errorf(ErrStorageFailed, "concurrent managed write conflict; retry request", nil, err)
		}
		return err
	}
	return errorf(ErrStorageFailed, "concurrent managed write conflict; retry request", nil, rhizastore.ErrCASConflict)
}

func (m *managedEngine) writeChunked(ctx context.Context, writes []rhizastore.RecordWrite) error {
	if len(writes) == 0 {
		return nil
	}
	var chunk []rhizastore.RecordWrite
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		reqID := newManagedRandomID("req")
		if err := m.writeRecords(ctx, reqID, chunk); err != nil {
			return mapManagedWriteError(err)
		}
		chunk = nil
		return nil
	}
	for _, w := range writes {
		candidate := append(chunk, w)
		if len(chunk) > 0 {
			n, err := rhizastore.WriteCommandBytes("req_0000000000000_000000_00000000", candidate)
			if err != nil {
				return err
			}
			if n > maxManagedBatchChunkBytes {
				if err := flush(); err != nil {
					return err
				}
				candidate = []rhizastore.RecordWrite{w}
			}
		}
		chunk = candidate
	}
	return flush()
}

func uint64Ptr(v uint64) *uint64 { return &v }

func resolvedEpisodeSourceIDs(input EpisodeInput) []string {
	spaceID := normalizeSpaceID(input.SpaceID)
	kind := input.Source.Kind
	if strings.TrimSpace(kind) == "" {
		kind = "inline"
	}
	return []string{
		input.SourceID,
		input.Source.ID,
		normalizeSourceID(spaceID, kind, input.Source.ExternalRef),
		legacySourceID(spaceID, kind, input.Source.ExternalRef),
		normalizeLegacySourceID(kind, input.Source.ExternalRef),
	}
}

func (m *managedEngine) IngestEpisode(ctx context.Context, input EpisodeInput) (*EpisodeResult, error) {
	if err := rejectSecretFields(episodeSecretFields(input)); err != nil {
		return nil, err
	}
	if len(input.Content) > maxManagedEpisodeBytes {
		return nil, errorf(ErrInputInvalid, "episode content exceeds 64 KiB managed limit", map[string]any{
			"content_bytes": len(input.Content),
			"limit_bytes":   maxManagedEpisodeBytes,
		}, nil)
	}

	var out *EpisodeResult
	err := m.withCASRetry(ctx, func() error {
		ids := append([]string{input.ID}, resolvedEpisodeSourceIDs(input)...)
		rows, err := m.fetchGlobalIDRecords(ctx, ids...)
		if err != nil {
			return err
		}
		eng, versions, err := m.hydrateRecords(rows)
		if err != nil {
			return err
		}
		res, err := eng.IngestEpisode(ctx, input)
		if err != nil {
			return err
		}
		ep := eng.episodes[res.EpisodeID]
		if err := validateManagedEpisodePayload(ep); err != nil {
			return err
		}
		var writes []rhizastore.RecordWrite
		if src, ok := eng.sources[ep.SourceID]; ok {
			if _, existed := versions["Source\x00"+src.ID]; !existed {
				rec, err := encodeManagedRecord("Source", src.ID, src)
				if err != nil {
					return err
				}
				writes = append(writes, rhizastore.RecordWrite{Record: rec, ExpectedVersion: uint64Ptr(0)})
			}
		}
		if res.Created {
			epRec, err := encodeManagedRecord("Episode", ep.ID, ep)
			if err != nil {
				return err
			}
			var epVer *uint64
			if input.ID != "" {
				epVer = uint64Ptr(0)
			}
			writes = append(writes, rhizastore.RecordWrite{Record: epRec, ExpectedVersion: epVer})
		}
		if len(writes) == 0 {
			out = res
			return nil
		}
		if err := m.writeRecords(ctx, newManagedRandomID("req"), writes); err != nil {
			return mapManagedWriteError(err)
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (m *managedEngine) IngestBatch(ctx context.Context, input BatchInput) (*BatchResult, error) {
	if len(input.Episodes) == 0 && len(input.Entities) == 0 && len(input.Facts) == 0 {
		return nil, errorf(ErrInputInvalid, "batch input must contain at least one item", nil, nil)
	}
	for _, ep := range input.Episodes {
		if err := rejectSecretFields(episodeSecretFields(ep)); err != nil {
			return nil, err
		}
		if len(ep.Content) > maxManagedEpisodeBytes {
			return nil, errorf(ErrInputInvalid, "episode content exceeds 64 KiB managed limit", map[string]any{
				"content_bytes": len(ep.Content),
				"limit_bytes":   maxManagedEpisodeBytes,
			}, nil)
		}
	}

	var result *BatchResult
	var deferredPhases [3][]rhizastore.RecordWrite
	var deferredRes *BatchResult

	err := m.withCASRetry(ctx, func() error {
		baseRows, err := m.backend.ListRecords(ctx, []string{"Source", "Entity", "Fact"})
		if err != nil {
			return errorf(ErrStorageFailed, "list managed Rhiza batch context", nil, err)
		}
		var explicitIDs []string
		var slotKeys []rhizastore.RecordKey
		var epKeys []rhizastore.RecordKey
		batchOneSlots := make(map[string]struct{})
		for _, ep := range input.Episodes {
			if ep.ID != "" {
				explicitIDs = append(explicitIDs, ep.ID)
			}
			explicitIDs = append(explicitIDs, resolvedEpisodeSourceIDs(ep)...)
		}
		for _, ent := range input.Entities {
			if ent.ID != "" {
				explicitIDs = append(explicitIDs, ent.ID)
			}
		}
		for _, f := range input.Facts {
			if f.ID != "" {
				explicitIDs = append(explicitIDs, f.ID)
			}
			for _, epID := range f.SupportingEpisodeIDs {
				if epID != "" {
					epKeys = append(epKeys, rhizastore.RecordKey{Kind: "Episode", ID: epID})
				}
			}
			if f.Cardinality == factCardinalityOne {
				slotID := managedFactSlotID(f.SpaceID, f.SubjectID, f.Predicate)
				batchOneSlots[slotID] = struct{}{}
				slotKeys = append(slotKeys, rhizastore.RecordKey{Kind: "FactSlot", ID: slotID})
			}
		}
		idRows, err := m.fetchGlobalIDRecords(ctx, explicitIDs...)
		if err != nil {
			return err
		}
		var extraRows []rhizastore.Record
		if len(epKeys) > 0 || len(slotKeys) > 0 {
			extraRows, err = m.backend.GetRecords(ctx, append(epKeys, slotKeys...))
			if err != nil {
				return errorf(ErrStorageFailed, "read managed Rhiza batch dependencies", nil, err)
			}
		}
		eng, versions, err := m.hydrateRecords(mergeRecordSlices(baseRows, idRows, extraRows))
		if err != nil {
			return err
		}

		prevEntities := make(map[string]Entity, len(eng.entities))
		for id, ent := range eng.entities {
			prevEntities[id] = ent
		}
		prevFacts := make(map[string]Fact, len(eng.facts))
		for id, f := range eng.facts {
			prevFacts[id] = f
		}
		prevSources := make(map[string]Source, len(eng.sources))
		for id, s := range eng.sources {
			prevSources[id] = s
		}
		prevEntityRevs := make(map[string]struct{}, len(eng.entityRevisions))
		for id := range eng.entityRevisions {
			prevEntityRevs[id] = struct{}{}
		}
		prevFactRevs := make(map[string]struct{}, len(eng.factRevisions))
		for id := range eng.factRevisions {
			prevFactRevs[id] = struct{}{}
		}

		res, err := eng.IngestBatch(ctx, input)
		if err != nil {
			return err
		}
		for _, ep := range eng.episodes {
			if err := validateManagedEpisodePayload(ep); err != nil {
				return err
			}
		}

		var phase1, phase2, phase3 []rhizastore.RecordWrite
		for id, src := range eng.sources {
			if _, existed := prevSources[id]; !existed {
				rec, err := encodeManagedRecord("Source", id, src)
				if err != nil {
					return err
				}
				phase1 = append(phase1, rhizastore.RecordWrite{Record: rec, ExpectedVersion: uint64Ptr(0)})
			}
		}
		for id, ep := range eng.episodes {
			if ver, existed := versions["Episode\x00"+id]; !existed || ver == 0 {
				rec, err := encodeManagedRecord("Episode", id, ep)
				if err != nil {
					return err
				}
				phase1 = append(phase1, rhizastore.RecordWrite{Record: rec})
			}
		}
		for id, ent := range eng.entities {
			prev, existed := prevEntities[id]
			if !existed || !prev.UpdatedAt.Equal(ent.UpdatedAt) {
				rec, err := encodeManagedRecord("Entity", id, ent)
				if err != nil {
					return err
				}
				expected := versions["Entity\x00"+id]
				phase2 = append(phase2, rhizastore.RecordWrite{Record: rec, ExpectedVersion: uint64Ptr(expected)})
			}
		}
		for id, rev := range eng.entityRevisions {
			if _, existed := prevEntityRevs[id]; existed {
				continue
			}
			rec, err := encodeManagedRecord("EntityRevision", id, rev)
			if err != nil {
				return err
			}
			phase2 = append(phase2, rhizastore.RecordWrite{Record: rec})
		}
		seenSlots := make(map[string]struct{})
		for id, f := range eng.facts {
			prev, existed := prevFacts[id]
			if !existed || !prev.UpdatedAt.Equal(f.UpdatedAt) {
				rec, err := encodeManagedRecord("Fact", id, f)
				if err != nil {
					return err
				}
				var expected *uint64
				if existed {
					expected = uint64Ptr(versions["Fact\x00"+id])
				}
				phase3 = append(phase3, rhizastore.RecordWrite{Record: rec, ExpectedVersion: expected})
				if !existed {
					slotID := managedFactSlotID(f.SpaceID, f.SubjectID, f.Predicate)
					if _, isOne := batchOneSlots[slotID]; isOne {
						if _, dup := seenSlots[slotID]; !dup {
							seenSlots[slotID] = struct{}{}
							slotVer := versions["FactSlot\x00"+slotID]
							phase3 = append(phase3, rhizastore.RecordWrite{
								Record: rhizastore.Record{
									Key:     rhizastore.EncodeRecordKey("FactSlot", slotID),
									Kind:    "FactSlot",
									ID:      slotID,
									Payload: f.ID,
								},
								ExpectedVersion: uint64Ptr(slotVer),
							})
						}
					}
				}
			}
		}
		for id, rev := range eng.factRevisions {
			if _, existed := prevFactRevs[id]; existed {
				continue
			}
			rec, err := encodeManagedRecord("FactRevision", id, rev)
			if err != nil {
				return err
			}
			phase3 = append(phase3, rhizastore.RecordWrite{Record: rec})
		}

		allWrites := make([]rhizastore.RecordWrite, 0, len(phase1)+len(phase2)+len(phase3))
		allWrites = append(allWrites, phase1...)
		allWrites = append(allWrites, phase2...)
		allWrites = append(allWrites, phase3...)
		cmdBytes, err := rhizastore.WriteCommandBytes("req_0000000000000_000000_00000000", allWrites)
		if err != nil {
			return err
		}
		if cmdBytes <= rhizastore.MaxGraphCommandBytes {
			if err := m.writeRecords(ctx, newManagedRandomID("req"), allWrites); err != nil {
				return mapManagedWriteError(err)
			}
			result = res
			return nil
		}

		// Defer multi-chunk execution outside withCASRetry so partial chunks are never replayed.
		deferredPhases = [3][]rhizastore.RecordWrite{phase1, phase2, phase3}
		deferredRes = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	if deferredRes != nil {
		for idx, phase := range deferredPhases {
			if err := m.writeChunked(ctx, phase); err != nil {
				return nil, errorf(ErrStorageFailed, fmt.Sprintf("write managed batch phase %d", idx+1), nil, err)
			}
		}
		return deferredRes, nil
	}
	return result, nil
}

func (m *managedEngine) UpsertEntity(ctx context.Context, input EntityInput) (*Entity, error) {
	if err := rejectSecretFields(entitySecretFields(input)); err != nil {
		return nil, err
	}

	var out *Entity
	err := m.withCASRetry(ctx, func() error {
		derivedID := ""
		legacyID := ""
		if input.ID == "" && input.Type != "" && (input.StableKey != "" || input.CanonicalName != "") {
			identityCanonical := firstNonEmpty(input.StableKey, input.CanonicalName)
			derivedID = EntityID(input.Namespace, input.Type, identityCanonical)
			legacyID = legacyEntityID(input.Namespace, input.Type, identityCanonical)
		}
		rows, err := m.fetchGlobalIDRecords(ctx, input.ID, derivedID, legacyID)
		if err != nil {
			return err
		}
		eng, versions, err := m.hydrateRecords(rows)
		if err != nil {
			return err
		}
		prevRevs := make(map[string]struct{}, len(eng.entityRevisions))
		for id := range eng.entityRevisions {
			prevRevs[id] = struct{}{}
		}
		ent, err := eng.UpsertEntity(ctx, input)
		if err != nil {
			return err
		}
		entRec, err := encodeManagedRecord("Entity", ent.ID, *ent)
		if err != nil {
			return err
		}
		expected := versions["Entity\x00"+ent.ID]
		writes := []rhizastore.RecordWrite{{Record: entRec, ExpectedVersion: uint64Ptr(expected)}}
		for id, rev := range eng.entityRevisions {
			if _, existed := prevRevs[id]; existed {
				continue
			}
			rec, err := encodeManagedRecord("EntityRevision", id, rev)
			if err != nil {
				return err
			}
			writes = append(writes, rhizastore.RecordWrite{Record: rec})
		}
		if err := m.writeRecords(ctx, newManagedRandomID("req"), writes); err != nil {
			return mapManagedWriteError(err)
		}
		out = ent
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func managedFactSlotID(spaceID, subjectID, predicate string) string {
	return normalizeSpaceID(spaceID) + "\x00" + subjectID + "\x00" + predicate
}

func (m *managedEngine) AssertFact(ctx context.Context, input FactInput) (*Fact, error) {
	if err := rejectSecretFields(append(factSecretFields(input), textSecretFields("fact.supporting_episode_ids", input.SupportingEpisodeIDs)...)); err != nil {
		return nil, err
	}
	if err := validateFactInput(input); err != nil {
		return nil, err
	}

	var out *Fact
	err := m.withCASRetry(ctx, func() error {
		keys := []rhizastore.RecordKey{{Kind: "Entity", ID: input.SubjectID}}
		if input.ObjectID != "" {
			keys = append(keys, rhizastore.RecordKey{Kind: "Entity", ID: input.ObjectID})
		}
		for _, epID := range input.SupportingEpisodeIDs {
			keys = append(keys, rhizastore.RecordKey{Kind: "Episode", ID: epID})
		}
		slotID := managedFactSlotID(input.SpaceID, input.SubjectID, input.Predicate)
		if input.Cardinality == factCardinalityOne {
			keys = append(keys, rhizastore.RecordKey{Kind: "FactSlot", ID: slotID})
		}
		rows, err := m.backend.GetRecords(ctx, keys)
		if err != nil {
			return errorf(ErrStorageFailed, "read managed Rhiza fact dependencies", nil, err)
		}
		if input.ID != "" {
			idRows, err := m.fetchGlobalIDRecords(ctx, input.ID)
			if err != nil {
				return err
			}
			rows = mergeRecordSlices(rows, idRows)
		}
		if input.Cardinality == factCardinalityOne {
			factRows, err := m.backend.ListRecords(ctx, []string{"Fact"})
			if err != nil {
				return errorf(ErrStorageFailed, "list managed Rhiza facts", nil, err)
			}
			rows = mergeRecordSlices(rows, factRows)
		}
		eng, versions, err := m.hydrateRecords(rows)
		if err != nil {
			return err
		}
		prevFacts := make(map[string]Fact, len(eng.facts))
		for id, f := range eng.facts {
			prevFacts[id] = f
		}
		prevRevs := make(map[string]struct{}, len(eng.factRevisions))
		for id := range eng.factRevisions {
			prevRevs[id] = struct{}{}
		}
		fact, err := eng.AssertFact(ctx, input)
		if err != nil {
			return err
		}
		var writes []rhizastore.RecordWrite
		for id, f := range eng.facts {
			prev, existed := prevFacts[id]
			if !existed || !prev.UpdatedAt.Equal(f.UpdatedAt) {
				rec, err := encodeManagedRecord("Fact", id, f)
				if err != nil {
					return err
				}
				var expected *uint64
				if existed || input.ID != "" {
					expected = uint64Ptr(versions["Fact\x00"+id])
				}
				writes = append(writes, rhizastore.RecordWrite{Record: rec, ExpectedVersion: expected})
			}
		}
		for id, rev := range eng.factRevisions {
			if _, existed := prevRevs[id]; existed {
				continue
			}
			rec, err := encodeManagedRecord("FactRevision", id, rev)
			if err != nil {
				return err
			}
			writes = append(writes, rhizastore.RecordWrite{Record: rec})
		}
		if input.Cardinality == factCardinalityOne {
			slotVer := versions["FactSlot\x00"+slotID]
			writes = append(writes, rhizastore.RecordWrite{
				Record: rhizastore.Record{
					Key:     rhizastore.EncodeRecordKey("FactSlot", slotID),
					Kind:    "FactSlot",
					ID:      slotID,
					Payload: fact.ID,
				},
				ExpectedVersion: uint64Ptr(slotVer),
			})
		}
		if err := m.writeRecords(ctx, newManagedRandomID("req"), writes); err != nil {
			return mapManagedWriteError(err)
		}
		out = fact
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (m *managedEngine) SupersedeFact(ctx context.Context, factID string, input FactInput, reason string) (*SupersedeFactResult, error) {
	if factID == "" {
		return nil, errorf(ErrInputInvalid, "fact_id is required", nil, nil)
	}
	secretFields := append(factSecretFields(input), textSecretFields("fact.supporting_episode_ids", input.SupportingEpisodeIDs)...)
	secretFields = append(secretFields, reasonSecretField("supersede.reason", reason)...)
	if err := rejectSecretFields(secretFields); err != nil {
		return nil, err
	}

	var out *SupersedeFactResult
	err := m.withCASRetry(ctx, func() error {
		keys := []rhizastore.RecordKey{
			{Kind: "Fact", ID: factID},
			{Kind: "Entity", ID: input.SubjectID},
		}
		if input.ObjectID != "" {
			keys = append(keys, rhizastore.RecordKey{Kind: "Entity", ID: input.ObjectID})
		}
		for _, epID := range input.SupportingEpisodeIDs {
			keys = append(keys, rhizastore.RecordKey{Kind: "Episode", ID: epID})
		}
		rows, err := m.backend.GetRecords(ctx, keys)
		if err != nil {
			return errorf(ErrStorageFailed, "read managed Rhiza supersede dependencies", nil, err)
		}
		if input.ID != "" {
			idRows, err := m.fetchGlobalIDRecords(ctx, input.ID)
			if err != nil {
				return err
			}
			rows = mergeRecordSlices(rows, idRows)
		}
		eng, versions, err := m.hydrateRecords(rows)
		if err != nil {
			return err
		}
		prevRevs := make(map[string]struct{}, len(eng.factRevisions))
		for id := range eng.factRevisions {
			prevRevs[id] = struct{}{}
		}
		res, err := eng.SupersedeFact(ctx, factID, input, reason)
		if err != nil {
			return err
		}
		var writes []rhizastore.RecordWrite
		for id, f := range eng.facts {
			rec, err := encodeManagedRecord("Fact", id, f)
			if err != nil {
				return err
			}
			var expected *uint64
			if id == factID || input.ID != "" {
				expected = uint64Ptr(versions["Fact\x00"+id])
			}
			writes = append(writes, rhizastore.RecordWrite{Record: rec, ExpectedVersion: expected})
		}
		for id, rev := range eng.factRevisions {
			if _, existed := prevRevs[id]; existed {
				continue
			}
			rec, err := encodeManagedRecord("FactRevision", id, rev)
			if err != nil {
				return err
			}
			writes = append(writes, rhizastore.RecordWrite{Record: rec})
		}
		if err := m.writeRecords(ctx, newManagedRandomID("req"), writes); err != nil {
			return mapManagedWriteError(err)
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (m *managedEngine) RetractFact(ctx context.Context, factID string, reason string) (*RetractFactResult, error) {
	if factID == "" {
		return nil, errorf(ErrInputInvalid, "fact_id is required", nil, nil)
	}
	if err := rejectSecretFields(reasonSecretField("retract.reason", reason)); err != nil {
		return nil, err
	}

	var out *RetractFactResult
	err := m.withCASRetry(ctx, func() error {
		rec, found, err := m.backend.GetRecord(ctx, "Fact", factID)
		if err != nil {
			return errorf(ErrStorageFailed, "read managed Rhiza fact", nil, err)
		}
		var rows []rhizastore.Record
		if found {
			rows = []rhizastore.Record{rec}
		}
		eng, versions, err := m.hydrateRecords(rows)
		if err != nil {
			return err
		}
		prevRevs := make(map[string]struct{}, len(eng.factRevisions))
		for id := range eng.factRevisions {
			prevRevs[id] = struct{}{}
		}
		wasRetracted := eng.facts[factID].Status == factStatusRetracted
		res, err := eng.RetractFact(ctx, factID, reason)
		if err != nil {
			return err
		}
		if wasRetracted && len(eng.factRevisions) == len(prevRevs) {
			out = res
			return nil
		}
		fact := eng.facts[factID]
		factRec, err := encodeManagedRecord("Fact", factID, fact)
		if err != nil {
			return err
		}
		writes := []rhizastore.RecordWrite{{Record: factRec, ExpectedVersion: uint64Ptr(versions["Fact\x00"+factID])}}
		for id, rev := range eng.factRevisions {
			if _, existed := prevRevs[id]; existed {
				continue
			}
			revRec, err := encodeManagedRecord("FactRevision", id, rev)
			if err != nil {
				return err
			}
			writes = append(writes, rhizastore.RecordWrite{Record: revRec})
		}
		if err := m.writeRecords(ctx, newManagedRandomID("req"), writes); err != nil {
			return mapManagedWriteError(err)
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func getManagedSingleRecord[T any](ctx context.Context, backend rhizastore.Backend, kind, id string, notFoundCode ErrorCode) (*T, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rec, found, err := backend.GetRecord(ctx, kind, id)
	if err != nil {
		return nil, errorf(ErrStorageFailed, "read managed Rhiza record", map[string]any{"kind": kind, "id": id}, err)
	}
	if !found {
		return nil, errorf(notFoundCode, kind+" not found", map[string]any{"id": id}, nil)
	}
	var out T
	if err := json.Unmarshal([]byte(rec.Payload), &out); err != nil {
		return nil, errorf(ErrStorageFailed, "decode managed Rhiza record", map[string]any{"kind": kind, "id": id}, err)
	}
	return &out, nil
}

func (m *managedEngine) GetEpisode(ctx context.Context, id string) (*Episode, error) {
	if id == "" {
		return nil, errorf(ErrInputInvalid, "episode_id is required", nil, nil)
	}
	return getManagedSingleRecord[Episode](ctx, m.backend, "Episode", id, ErrQueryFailed)
}

func (m *managedEngine) GetEntity(ctx context.Context, id string) (*Entity, error) {
	if id == "" {
		return nil, errorf(ErrInputInvalid, "entity_id is required", nil, nil)
	}
	return getManagedSingleRecord[Entity](ctx, m.backend, "Entity", id, ErrEntityNotFound)
}

func (m *managedEngine) GetFact(ctx context.Context, id string) (*Fact, error) {
	if id == "" {
		return nil, errorf(ErrInputInvalid, "fact_id is required", nil, nil)
	}
	return getManagedSingleRecord[Fact](ctx, m.backend, "Fact", id, ErrFactNotFound)
}

func (m *managedEngine) GetSource(ctx context.Context, id string) (*Source, error) {
	if id == "" {
		return nil, errorf(ErrInputInvalid, "source_id is required", nil, nil)
	}
	return getManagedSingleRecord[Source](ctx, m.backend, "Source", id, ErrQueryFailed)
}

func (m *managedEngine) GetRecord(ctx context.Context, req GetRecordRequest) (*GetRecordResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.ID == "" {
		return nil, errorf(ErrInputInvalid, "id is required", nil, nil)
	}
	if !temporalFilterSet(req.Temporal) {
		var kind string
		switch req.Kind {
		case "source":
			kind = "Source"
		case "episode":
			kind = "Episode"
		case "entity":
			kind = "Entity"
		case "fact":
			kind = "Fact"
		}
		if kind != "" {
			rec, found, err := m.backend.GetRecord(ctx, kind, req.ID)
			if err != nil {
				return nil, errorf(ErrStorageFailed, "read managed Rhiza record", map[string]any{"kind": kind, "id": req.ID}, err)
			}
			var rows []rhizastore.Record
			if found {
				rows = []rhizastore.Record{rec}
			}
			eng, _, err := m.hydrateRecords(rows)
			if err != nil {
				return nil, err
			}
			return eng.GetRecord(ctx, req)
		}
	}
	var kinds []string
	switch req.Kind {
	case "fact":
		kinds = []string{"Fact", "FactRevision"}
	case "entity":
		kinds = []string{"Entity", "EntityRevision"}
	default:
		kinds = []string{"Source", "Episode", "Entity", "Fact", "FactRevision", "EntityRevision"}
	}
	eng, _, err := m.hydrateKinds(ctx, kinds)
	if err != nil {
		return nil, err
	}
	return eng.GetRecord(ctx, req)
}

func (m *managedEngine) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	needsFullGraph := req.Ranking != nil && (req.Ranking.Rerank == SearchRerankNodeDistance || req.Ranking.Rerank == SearchRerankEpisodeMentions)
	if req.Mode == SearchModeFullText && req.QueryText != "" && !needsFullGraph {
		candidates, err := m.backend.Search(ctx, req.QueryText)
		if err != nil {
			return nil, errorf(ErrStorageFailed, "query managed Rhiza fulltext index", nil, err)
		}
		keys := make([]rhizastore.RecordKey, 0, len(candidates))
		for _, c := range candidates {
			keys = append(keys, rhizastore.RecordKey{Kind: c.Kind, ID: c.ID})
		}
		rows, err := m.backend.GetRecords(ctx, keys)
		if err != nil {
			return nil, errorf(ErrStorageFailed, "read managed Rhiza search candidates", nil, err)
		}
		var depKeys []rhizastore.RecordKey
		for _, anchorID := range req.AnchorIDs {
			if anchorID != "" {
				depKeys = append(depKeys, rhizastore.RecordKey{Kind: "Entity", ID: anchorID})
			}
		}
		for _, rec := range rows {
			switch rec.Kind {
			case "Fact":
				var f Fact
				if err := json.Unmarshal([]byte(rec.Payload), &f); err == nil {
					if f.SubjectID != "" {
						depKeys = append(depKeys, rhizastore.RecordKey{Kind: "Entity", ID: f.SubjectID})
					}
					if f.ObjectID != "" {
						depKeys = append(depKeys, rhizastore.RecordKey{Kind: "Entity", ID: f.ObjectID})
					}
					for _, epID := range f.SupportingEpisodeIDs {
						if epID != "" {
							depKeys = append(depKeys, rhizastore.RecordKey{Kind: "Episode", ID: epID})
						}
					}
				}
			case "Episode":
				var ep Episode
				if err := json.Unmarshal([]byte(rec.Payload), &ep); err == nil {
					for _, entID := range ep.MentionedEntityIDs {
						if entID != "" {
							depKeys = append(depKeys, rhizastore.RecordKey{Kind: "Entity", ID: entID})
						}
					}
				}
			}
		}
		var depRows []rhizastore.Record
		if len(depKeys) > 0 {
			depRows, err = m.backend.GetRecords(ctx, depKeys)
			if err != nil {
				return nil, errorf(ErrStorageFailed, "read managed Rhiza search dependencies", nil, err)
			}
		}
		sourceRows, err := m.backend.ListRecords(ctx, []string{"Source"})
		if err != nil {
			return nil, errorf(ErrStorageFailed, "read managed Rhiza sources", nil, err)
		}
		eng, _, err := m.hydrateRecords(mergeRecordSlices(rows, depRows, sourceRows))
		if err != nil {
			return nil, err
		}
		return eng.Search(ctx, req)
	}
	kinds := []string{"Source", "Episode", "Entity", "Fact"}
	if temporalFilterSet(req.Temporal) {
		kinds = append(kinds, "FactRevision", "EntityRevision")
	}
	eng, _, err := m.hydrateKinds(ctx, kinds)
	if err != nil {
		return nil, err
	}
	return eng.Search(ctx, req)
}

func (m *managedEngine) LookupFacts(ctx context.Context, req FactLookupRequest) (*FactLookupResponse, error) {
	eng, _, err := m.hydrateKinds(ctx, []string{"Source", "Fact", "FactRevision", "Entity", "EntityRevision", "Episode"})
	if err != nil {
		return nil, err
	}
	return eng.LookupFacts(ctx, req)
}

func (m *managedEngine) Neighborhood(ctx context.Context, req NeighborhoodRequest) (*NeighborhoodResponse, error) {
	eng, _, err := m.hydrateKinds(ctx, []string{"Source", "Episode", "Entity", "Fact", "FactRevision", "EntityRevision"})
	if err != nil {
		return nil, err
	}
	return eng.Neighborhood(ctx, req)
}

func (m *managedEngine) Timeline(ctx context.Context, req TimelineRequest) (*TimelineResponse, error) {
	eng, _, err := m.hydrateKinds(ctx, []string{"Source", "Episode", "Entity", "Fact", "FactRevision", "EntityRevision"})
	if err != nil {
		return nil, err
	}
	return eng.Timeline(ctx, req)
}

func (m *managedEngine) Provenance(ctx context.Context, req ProvenanceRequest) (*ProvenanceResponse, error) {
	eng, _, err := m.hydrateKinds(ctx, []string{"Source", "Episode", "Entity", "Fact", "FactRevision", "EntityRevision"})
	if err != nil {
		return nil, err
	}
	return eng.Provenance(ctx, req)
}

func (m *managedEngine) ResolveEntity(ctx context.Context, req EntityResolveRequest) (*EntityResolveResponse, error) {
	kinds := []string{"Entity"}
	if req.IncludeFuzzy && len(req.CooccurringEntityIDs) > 0 {
		kinds = []string{"Entity", "Fact", "Episode"}
	}
	eng, _, err := m.hydrateKinds(ctx, kinds)
	if err != nil {
		return nil, err
	}
	return eng.ResolveEntity(ctx, req)
}

func (m *managedEngine) Briefing(ctx context.Context, req BriefingRequest) (*BriefingResponse, error) {
	kinds := []string{"Source", "Episode", "Entity", "Fact"}
	if temporalFilterSet(req.Temporal) {
		kinds = append(kinds, "FactRevision", "EntityRevision")
	}
	eng, _, err := m.hydrateKinds(ctx, kinds)
	if err != nil {
		return nil, err
	}
	return eng.Briefing(ctx, req)
}

func (m *managedEngine) ReflectWorklist(ctx context.Context, req ReflectWorklistRequest) (*ReflectWorklistResponse, error) {
	kinds := []string{"Source", "Episode", "Entity", "Fact"}
	if temporalFilterSet(req.Temporal) {
		kinds = append(kinds, "FactRevision", "EntityRevision")
	}
	eng, _, err := m.hydrateKinds(ctx, kinds)
	if err != nil {
		return nil, err
	}
	return eng.ReflectWorklist(ctx, req)
}

func (m *managedEngine) Snapshot(ctx context.Context) (*DatabaseSnapshot, error) {
	eng, _, err := m.hydrateKinds(ctx, nil)
	if err != nil {
		return nil, err
	}
	return eng.Snapshot(ctx)
}
