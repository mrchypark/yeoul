package yeoul

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func TestEngineRoundTripInMemory(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}

	episode, err := eng.IngestEpisode(ctx, EpisodeInput{
		SpaceID: "default",
		Kind:    "chat_message",
		Content: "We decided to keep raw Cypher internal.",
		Source: SourceInput{
			Kind:        "chat",
			ExternalRef: "thread-001",
		},
		GroupID: "project:yeoul",
	})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}

	project, err := eng.UpsertEntity(ctx, EntityInput{
		SpaceID:       "default",
		Type:          "Project",
		Namespace:     "default",
		CanonicalName: "Yeoul",
	})
	if err != nil {
		t.Fatalf("upsert project: %v", err)
	}

	storage, err := eng.UpsertEntity(ctx, EntityInput{
		SpaceID:       "default",
		Type:          "Database",
		Namespace:     "default",
		CanonicalName: "Ladybug",
	})
	if err != nil {
		t.Fatalf("upsert storage: %v", err)
	}

	fact, err := eng.AssertFact(ctx, FactInput{
		SpaceID:              "default",
		Predicate:            "USES_STORAGE_ENGINE",
		SubjectID:            project.ID,
		ObjectID:             storage.ID,
		ValueText:            "Yeoul uses Ladybug as its storage engine.",
		SupportingEpisodeIDs: []string{episode.EpisodeID},
		ObservedAt:           time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("assert fact: %v", err)
	}

	gotFact, err := eng.GetFact(ctx, fact.ID)
	if err != nil {
		t.Fatalf("get fact: %v", err)
	}
	if gotFact.Predicate != "USES_STORAGE_ENGINE" {
		t.Fatalf("unexpected predicate: %s", gotFact.Predicate)
	}

	search, err := eng.Search(ctx, SearchRequest{
		Meta: QueryMeta{
			SpaceID: "default",
		},
		QueryText: "Ladybug",
		Include: Include{
			Provenance:         true,
			SupportingEpisodes: true,
		},
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(search.Hits) == 0 {
		t.Fatal("expected at least one search hit")
	}

	prov, err := eng.Provenance(ctx, ProvenanceRequest{
		Meta: QueryMeta{
			SpaceID: "default",
		},
		Kind: "fact",
		ID:   fact.ID,
	})
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	if len(prov.Nodes) < 2 {
		t.Fatalf("expected provenance graph nodes, got %d", len(prov.Nodes))
	}
}

func TestLifecycleTransitions(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}

	episode, err := eng.IngestEpisode(ctx, EpisodeInput{
		SpaceID: "default",
		Kind:    "note",
		Content: "Ownership moved from A to B.",
		Source: SourceInput{
			Kind: "note",
		},
	})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}

	task, err := eng.UpsertEntity(ctx, EntityInput{
		SpaceID:       "default",
		Type:          "Task",
		CanonicalName: "api-spec-finalization",
	})
	if err != nil {
		t.Fatalf("upsert task: %v", err)
	}
	ownerA, err := eng.UpsertEntity(ctx, EntityInput{
		SpaceID:       "default",
		Type:          "Person",
		CanonicalName: "A",
	})
	if err != nil {
		t.Fatalf("upsert owner A: %v", err)
	}
	ownerB, err := eng.UpsertEntity(ctx, EntityInput{
		SpaceID:       "default",
		Type:          "Person",
		CanonicalName: "B",
	})
	if err != nil {
		t.Fatalf("upsert owner B: %v", err)
	}

	oldFact, err := eng.AssertFact(ctx, FactInput{
		SpaceID:              "default",
		Predicate:            "OWNED_BY",
		SubjectID:            task.ID,
		ObjectID:             ownerA.ID,
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	})
	if err != nil {
		t.Fatalf("assert old fact: %v", err)
	}

	transition, err := eng.SupersedeFact(ctx, oldFact.ID, FactInput{
		SpaceID:              "default",
		Predicate:            "OWNED_BY",
		SubjectID:            task.ID,
		ObjectID:             ownerB.ID,
		SupportingEpisodeIDs: []string{episode.EpisodeID},
		ValidFrom:            time.Now().UTC(),
	}, "owner changed")
	if err != nil {
		t.Fatalf("supersede fact: %v", err)
	}
	if transition.OldFactID != oldFact.ID {
		t.Fatalf("unexpected old fact id: %s", transition.OldFactID)
	}

	storedOldFact, err := eng.GetFact(ctx, oldFact.ID)
	if err != nil {
		t.Fatalf("get old fact: %v", err)
	}
	if storedOldFact.Status != factStatusSuperseded {
		t.Fatalf("expected superseded status, got %s", storedOldFact.Status)
	}

	retract, err := eng.RetractFact(ctx, transition.NewFactID, "manual correction")
	if err != nil {
		t.Fatalf("retract new fact: %v", err)
	}
	if retract.Status != factStatusRetracted {
		t.Fatalf("expected retracted status, got %s", retract.Status)
	}
}

func TestSearchExpandsFromEntityHitToAdjacentFact(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "ownership note", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "project:graph-aware", Type: "Project", CanonicalName: "GraphAwareNeedle"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	team, err := eng.UpsertEntity(ctx, EntityInput{ID: "team:alpha", Type: "Team", CanonicalName: "Team Alpha"})
	if err != nil {
		t.Fatalf("upsert team: %v", err)
	}
	fact, err := eng.AssertFact(ctx, FactInput{
		ID:                   "fact:graph-aware",
		Predicate:            "HAS_OWNER",
		SubjectID:            entity.ID,
		ObjectID:             team.ID,
		ValueText:            "owned by team alpha",
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	})
	if err != nil {
		t.Fatalf("assert fact: %v", err)
	}
	thirdEntity, err := eng.UpsertEntity(ctx, EntityInput{ID: "channel:ops", Type: "Channel", CanonicalName: "Ops Channel"})
	if err != nil {
		t.Fatalf("upsert channel: %v", err)
	}
	secondHop, err := eng.AssertFact(ctx, FactInput{
		ID:                   "fact:graph-aware-hop2",
		Predicate:            "HAS_CHANNEL",
		SubjectID:            team.ID,
		ObjectID:             thirdEntity.ID,
		ValueText:            "slack channel",
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	})
	if err != nil {
		t.Fatalf("assert second-hop fact: %v", err)
	}
	episode2, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "ops rotation note"})
	if err != nil {
		t.Fatalf("ingest second episode: %v", err)
	}
	thirdHop, err := eng.AssertFact(ctx, FactInput{
		ID:                   "fact:graph-aware-hop3",
		Predicate:            "ONCALL_ROTATION",
		SubjectID:            thirdEntity.ID,
		ValueText:            "pagerduty schedule",
		SupportingEpisodeIDs: []string{episode2.EpisodeID},
	})
	if err != nil {
		t.Fatalf("assert third-hop fact: %v", err)
	}

	resp, err := eng.Search(ctx, SearchRequest{QueryText: "GraphAwareNeedle"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if !searchHitHasReason(resp.Hits, fact.ID, "hybrid_keyword_match") {
		t.Fatalf("expected direct fact hit via enriched entity name, got %#v", resp.Hits)
	}
	if !searchHitHasReason(resp.Hits, secondHop.ID, "graph_expansion") {
		t.Fatalf("expected adjacent fact graph expansion hit, got %#v", resp.Hits)
	}
	if !searchHitHasReason(resp.Hits, thirdHop.ID, "graph_expansion_bfs") {
		t.Fatalf("expected second-hop fact graph expansion hit, got %#v", resp.Hits)
	}
}

func TestSparseTermScoreUsesFrequencyAndLength(t *testing.T) {
	short := sparseTermScore("alpha", "alpha", nil)
	repeated := sparseTermScore("alpha", "alpha alpha", nil)
	long := sparseTermScore("alpha", "alpha beta gamma delta epsilon zeta eta theta", nil)
	if !(repeated > short && short > long) {
		t.Fatalf("expected sparse score frequency/length behavior, got repeated=%f short=%f long=%f", repeated, short, long)
	}
	stats := &sparseCorpusStats{DocCount: 10, DF: map[string]int{"common": 9, "rare": 1}}
	common := sparseTermScore("common", "common", stats)
	rare := sparseTermScore("rare", "rare", stats)
	if rare <= common {
		t.Fatalf("expected IDF to favor rare term, got rare=%f common=%f", rare, common)
	}
}

func TestSemanticSearchUsesVectorSimilarityFallback(t *testing.T) {
	matched, _, _ := matchSearchWithStats(SearchModeKeyword, "observabilty", "observability signal", nil)
	if matched {
		t.Fatal("expected keyword search not to match typo")
	}
	matched, _, reason := matchSearchWithStats(SearchModeSemantic, "observabilty", "observability signal", nil)
	if !matched || reason != "semantic_vector_similarity" {
		t.Fatalf("expected semantic vector similarity match, got matched=%v reason=%q", matched, reason)
	}
	matched, _, reason = matchSearchWithStats(SearchModeHybrid, "observabilty", "observability signal", nil)
	if !matched || reason != "hybrid_vector_similarity" {
		t.Fatalf("expected hybrid vector similarity match, got matched=%v reason=%q", matched, reason)
	}
}

func unwrapYeoulError(err error) *Error {
	var yeoulErr *Error
	if errors.As(err, &yeoulErr) {
		return yeoulErr
	}
	return nil
}

func TestDefaultSearchUsesHybridVectorSimilarity(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	if _, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "observability signal", Source: SourceInput{Kind: "note"}}); err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	resp, err := eng.Search(ctx, SearchRequest{QueryText: "observabilty", Types: []string{"episode"}})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(resp.Hits) != 1 || !slices.Contains(resp.Hits[0].Reasons, "hybrid_vector_similarity") {
		t.Fatalf("expected default hybrid vector hit, got %#v", resp.Hits)
	}
}

func searchHitHasReason(hits []SearchHit, recordID, reason string) bool {
	for _, hit := range hits {
		if hit.RecordID != recordID {
			continue
		}
		return slices.Contains(hit.Reasons, reason)
	}
	return false
}

func TestAssertFactRejectsLifecycleBypass(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "lifecycle bypass", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{Type: "Thing", CanonicalName: "target"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}

	_, err = eng.AssertFact(ctx, FactInput{
		Predicate:            "HAS_STATUS",
		SubjectID:            entity.ID,
		Status:               factStatusRetracted,
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	})
	if err == nil || !strings.Contains(err.Error(), "lifecycle-managed") {
		t.Fatalf("expected lifecycle status rejection, got %v", err)
	}

	_, err = eng.AssertFact(ctx, FactInput{
		Predicate:            "HAS_METADATA",
		SubjectID:            entity.ID,
		SupportingEpisodeIDs: []string{episode.EpisodeID},
		Metadata:             map[string]any{"superseded_by": "fact:later"},
	})
	if err == nil || !strings.Contains(err.Error(), "lifecycle-managed") {
		t.Fatalf("expected lifecycle metadata rejection, got %v", err)
	}

	_, err = eng.IngestBatch(ctx, BatchInput{Facts: []FactInput{{
		Predicate:            "HAS_BATCH_STATUS",
		SubjectID:            entity.ID,
		Status:               factStatusRetracted,
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	}}})
	if err == nil || !strings.Contains(err.Error(), "lifecycle-managed") {
		t.Fatalf("expected batch lifecycle status rejection, got %v", err)
	}
}

func TestSupersedeFactRejectsUnrelatedReplacement(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "owner changed", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	task, _ := eng.UpsertEntity(ctx, EntityInput{ID: "task:supersede", Type: "Task", CanonicalName: "Supersede"})
	owner, _ := eng.UpsertEntity(ctx, EntityInput{ID: "person:supersede", Type: "Person", CanonicalName: "Owner"})
	oldFact, err := eng.AssertFact(ctx, FactInput{
		Predicate:            "OWNED_BY",
		SubjectID:            task.ID,
		ObjectID:             owner.ID,
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	})
	if err != nil {
		t.Fatalf("assert fact: %v", err)
	}
	_, err = eng.SupersedeFact(ctx, oldFact.ID, FactInput{
		Predicate:            "HAS_STATUS",
		SubjectID:            task.ID,
		ValueText:            "unrelated",
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	}, "bad replacement")
	if err == nil || !strings.Contains(err.Error(), "subject and predicate") {
		t.Fatalf("expected unrelated replacement rejection, got %v", err)
	}
}

// TestAssertFactCardinalityOneEmptySlotSucceeds pins the accepted half of the
// single-value contract: when nothing occupies the overlapping slot, the
// assertion is created as an ordinary active fact and records no supersession
// lineage.
func TestAssertFactCardinalityOneEmptySlotSucceeds(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "empty slot", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	task, err := eng.UpsertEntity(ctx, EntityInput{ID: "task:empty-slot", Type: "Task", CanonicalName: "Empty Slot"})
	if err != nil {
		t.Fatalf("upsert task: %v", err)
	}
	fact, err := eng.AssertFact(ctx, FactInput{ID: "fact:empty-slot", Predicate: "STATUS", SubjectID: task.ID, ValueText: "open", Cardinality: "one", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert fact: %v", err)
	}
	stored, err := eng.GetFact(ctx, fact.ID)
	if err != nil {
		t.Fatalf("get fact: %v", err)
	}
	if stored.Status != factStatusActive {
		t.Fatalf("expected the fact to be active, got %q", stored.Status)
	}
	if _, ok := stored.Metadata["supersedes"]; ok {
		t.Fatalf("expected no supersession lineage, got %#v", stored.Metadata)
	}
	currentFacts, err := eng.LookupFacts(ctx, FactLookupRequest{SubjectIDs: []string{task.ID}})
	if err != nil {
		t.Fatalf("current lookup: %v", err)
	}
	if len(currentFacts.Facts) != 1 || currentFacts.Facts[0].ID != fact.ID {
		t.Fatalf("expected the asserted fact currently, got %#v", currentFacts.Facts)
	}
}
func TestHistoricalFactReadBeforeSupersedeAndRetract(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	current := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	rawEng.now = func() time.Time {
		current = current.Add(time.Microsecond)
		return current
	}

	episode, err := eng.IngestEpisode(ctx, EpisodeInput{
		ID:      "ep-hist",
		SpaceID: "default",
		Kind:    "note",
		Content: "status changed",
		Source:  SourceInput{Kind: "note"},
	})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	project, err := eng.UpsertEntity(ctx, EntityInput{
		ID:            "project:hist",
		SpaceID:       "default",
		Type:          "Project",
		CanonicalName: "Hist",
	})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}

	oldFact, err := eng.AssertFact(ctx, FactInput{
		ID:                   "fact-old",
		SpaceID:              "default",
		Predicate:            "HAS_STATUS",
		SubjectID:            project.ID,
		ValueText:            "alpha",
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	})
	if err != nil {
		t.Fatalf("assert old fact: %v", err)
	}
	beforeTransition := oldFact.CreatedAt.Add(time.Nanosecond)
	transition, err := eng.SupersedeFact(ctx, oldFact.ID, FactInput{
		ID:                   "fact-new",
		SpaceID:              "default",
		Predicate:            "HAS_STATUS",
		SubjectID:            project.ID,
		ValueText:            "beta",
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	}, "status update")
	if err != nil {
		t.Fatalf("supersede fact: %v", err)
	}
	supersededFact, err := eng.GetFact(ctx, oldFact.ID)
	if err != nil {
		t.Fatalf("get superseded fact: %v", err)
	}
	afterSupersedeBeforeRetract := supersededFact.UpdatedAt.Add(time.Nanosecond)
	if _, err := eng.RetractFact(ctx, transition.NewFactID, "bad source"); err != nil {
		t.Fatalf("retract fact: %v", err)
	}

	historical, err := eng.LookupFacts(ctx, FactLookupRequest{
		Meta:       QueryMeta{SpaceID: "default"},
		SubjectIDs: []string{project.ID},
		Temporal:   TemporalFilter{AsOf: &beforeTransition},
	})
	if err != nil {
		t.Fatalf("historical lookup before supersede: %v", err)
	}
	if len(historical.Facts) != 1 || historical.Facts[0].ID != oldFact.ID {
		t.Fatalf("expected old fact before supersede, got %#v", historical.Facts)
	}

	mid, err := eng.LookupFacts(ctx, FactLookupRequest{
		Meta:       QueryMeta{SpaceID: "default"},
		SubjectIDs: []string{project.ID},
		Temporal:   TemporalFilter{AsOf: &afterSupersedeBeforeRetract},
	})
	if err != nil {
		t.Fatalf("historical lookup after supersede: %v", err)
	}
	if len(mid.Facts) != 1 || mid.Facts[0].ID != transition.NewFactID {
		t.Fatalf("expected new fact after supersede, got %#v", mid.Facts)
	}
	midWithInactive, err := eng.LookupFacts(ctx, FactLookupRequest{
		Meta:       QueryMeta{SpaceID: "default"},
		SubjectIDs: []string{project.ID},
		Temporal:   TemporalFilter{AsOf: &afterSupersedeBeforeRetract, IncludeInactive: true},
	})
	if err != nil {
		t.Fatalf("historical inactive lookup after supersede: %v", err)
	}
	foundOld := false
	foundNew := false
	for _, fact := range midWithInactive.Facts {
		foundOld = foundOld || fact.ID == oldFact.ID
		foundNew = foundNew || fact.ID == transition.NewFactID
	}
	if len(midWithInactive.Facts) != 2 || !foundOld || !foundNew {
		t.Fatalf("expected include_inactive as_of to keep old and new facts, got %#v", midWithInactive.Facts)
	}
	graph, err := eng.Neighborhood(ctx, NeighborhoodRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		AnchorIDs: []string{project.ID},
		MaxHops:   1,
		Temporal:  TemporalFilter{AsOf: &beforeTransition},
	})
	if err != nil {
		t.Fatalf("historical neighborhood: %v", err)
	}
	if !graphHasNode(graph.Nodes, oldFact.ID) || graphHasNode(graph.Nodes, transition.NewFactID) {
		t.Fatalf("expected historical neighborhood to contain old fact only, got %#v", graph.Nodes)
	}
	prov, err := eng.Provenance(ctx, ProvenanceRequest{
		Meta:     QueryMeta{SpaceID: "default"},
		Kind:     "entity",
		ID:       project.ID,
		Temporal: TemporalFilter{AsOf: &beforeTransition},
	})
	if err != nil {
		t.Fatalf("historical provenance: %v", err)
	}
	if !provenanceHasNode(prov.Nodes, oldFact.ID) || provenanceHasNode(prov.Nodes, transition.NewFactID) {
		t.Fatalf("expected historical provenance to contain old fact only, got %#v", prov.Nodes)
	}
	timeline, err := eng.Timeline(ctx, TimelineRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		AnchorIDs: []string{project.ID},
		Temporal:  TemporalFilter{AsOf: &afterSupersedeBeforeRetract},
	})
	if err != nil {
		t.Fatalf("historical timeline: %v", err)
	}
	if !timelineHasEvent(timeline.Events, "evt:"+transition.NewFactID+":created") || timelineHasEvent(timeline.Events, "evt:"+transition.NewFactID+":retracted") {
		t.Fatalf("expected timeline to include new creation but not future retraction, got %#v", timeline.Events)
	}
	rawEng.mu.RLock()
	defer rawEng.mu.RUnlock()
	if len(rawEng.factRevisions) < 4 {
		t.Fatalf("expected append-only fact revisions, got %d", len(rawEng.factRevisions))
	}
}

func graphHasNode(nodes []GraphNode, id string) bool {
	for _, node := range nodes {
		if node.ID == id {
			return true
		}
	}
	return false
}

func provenanceHasNode(nodes []ProvenanceNode, id string) bool {
	for _, node := range nodes {
		if node.ID == id {
			return true
		}
	}
	return false
}

func timelineHasEvent(events []TimelineEvent, id string) bool {
	for _, event := range events {
		if event.EventID == id {
			return true
		}
	}
	return false
}

func TestTemporalFilterSeparatesKnowledgeAndDomainValidity(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	current := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)
	rawEng.now = func() time.Time {
		current = current.Add(time.Second)
		return current
	}

	episode, err := eng.IngestEpisode(ctx, EpisodeInput{
		ID:         "ep-bitemporal",
		Kind:       "note",
		Content:    "learned in June",
		ObservedAt: time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC),
		Source:     SourceInput{Kind: "note"},
	})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "thing:bitemporal", Type: "Thing", CanonicalName: "Bitemporal"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	if _, err := eng.AssertFact(ctx, FactInput{
		ID:                   "fact-bitemporal",
		Predicate:            "HAS_DOMAIN_VALIDITY",
		SubjectID:            entity.ID,
		ValueText:            "domain valid in February",
		ValidFrom:            time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
		ValidTo:              time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
		ObservedAt:           time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC),
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	}); err != nil {
		t.Fatalf("assert fact: %v", err)
	}

	beforeKnowledge := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)
	search, err := eng.Search(ctx, SearchRequest{
		QueryText: "February",
		Types:     []string{"fact"},
		Temporal:  TemporalFilter{AsOf: &beforeKnowledge},
	})
	if err != nil {
		t.Fatalf("knowledge search: %v", err)
	}
	if len(search.Hits) != 0 {
		t.Fatalf("expected knowledge_as_of before ingest to hide fact, got %#v", search.Hits)
	}

	validAt := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)
	search, err = eng.Search(ctx, SearchRequest{
		QueryText: "February",
		Types:     []string{"fact"},
		Temporal:  TemporalFilter{ValidAt: &validAt},
	})
	if err != nil {
		t.Fatalf("valid-at search: %v", err)
	}
	if len(search.Hits) != 1 || search.Hits[0].RecordID != "fact-bitemporal" {
		t.Fatalf("expected valid_at to match fact domain time, got %#v", search.Hits)
	}

	april := time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC)
	search, err = eng.Search(ctx, SearchRequest{
		QueryText: "February",
		Types:     []string{"fact"},
		Temporal:  TemporalFilter{ValidAt: &april},
	})
	if err != nil {
		t.Fatalf("valid-at after interval search: %v", err)
	}
	if len(search.Hits) != 0 {
		t.Fatalf("expected valid_at after interval to hide fact, got %#v", search.Hits)
	}
}

func TestEntityVersionAtUsesHistorySnapshots(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}

	entity, err := eng.UpsertEntity(ctx, EntityInput{
		ID:            "entity:history",
		SpaceID:       "default",
		Type:          "Project",
		CanonicalName: "Original",
	})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	beforeUpdate := time.Now().UTC()
	time.Sleep(time.Millisecond)
	if _, err := eng.UpsertEntity(ctx, EntityInput{
		ID:            entity.ID,
		SpaceID:       "default",
		Type:          "Project",
		CanonicalName: "Renamed",
	}); err != nil {
		t.Fatalf("update entity: %v", err)
	}
	record, err := eng.GetRecord(ctx, GetRecordRequest{
		Kind:     "entity",
		ID:       entity.ID,
		Temporal: TemporalFilter{AsOf: &beforeUpdate},
	})
	if err != nil {
		t.Fatalf("get historical entity: %v", err)
	}
	historical, ok := record.Record.(*Entity)
	if !ok {
		t.Fatalf("expected entity record, got %T", record.Record)
	}
	if historical.CanonicalName != "Original" {
		t.Fatalf("expected historical canonical name, got %q", historical.CanonicalName)
	}
	rawEng := eng.(*engine)
	rawEng.mu.RLock()
	defer rawEng.mu.RUnlock()
	if len(rawEng.entityRevisions) < 2 {
		t.Fatalf("expected append-only entity revisions, got %d", len(rawEng.entityRevisions))
	}
}

func TestUpsertEntityStableKeySurvivesRename(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	first, err := eng.UpsertEntity(ctx, EntityInput{
		Namespace:     "default",
		Type:          "Project",
		CanonicalName: "Old Name",
		StableKey:     "project-123",
	})
	if err != nil {
		t.Fatalf("upsert first entity: %v", err)
	}
	beforeRename := time.Now().UTC()
	time.Sleep(time.Millisecond)
	second, err := eng.UpsertEntity(ctx, EntityInput{
		Namespace:     "default",
		Type:          "Project",
		CanonicalName: "New Name",
		StableKey:     "project-123",
	})
	if err != nil {
		t.Fatalf("upsert renamed entity: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("expected stable key to keep entity id %q, got %q", first.ID, second.ID)
	}
	if second.CanonicalName != "New Name" {
		t.Fatalf("expected renamed canonical name, got %q", second.CanonicalName)
	}
	record, err := eng.GetRecord(ctx, GetRecordRequest{
		Kind:     "entity",
		ID:       first.ID,
		Temporal: TemporalFilter{AsOf: &beforeRename},
	})
	if err != nil {
		t.Fatalf("get historical entity: %v", err)
	}
	historical := record.Record.(*Entity)
	if historical.CanonicalName != "Old Name" {
		t.Fatalf("expected historical name, got %q", historical.CanonicalName)
	}
	if got, _ := second.Metadata["stable_key"].(string); got != "project-123" {
		t.Fatalf("expected stable key metadata, got %#v", second.Metadata)
	}
}

func TestUpsertEntityRejectsIdentityFieldChange(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:immutable", Namespace: "default", Type: "Project", CanonicalName: "Immutable"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	_, err = eng.UpsertEntity(ctx, EntityInput{ID: entity.ID, Namespace: "default", Type: "Person", CanonicalName: "Immutable"})
	if err == nil || !strings.Contains(err.Error(), "type is immutable") {
		t.Fatalf("expected immutable type rejection, got %v", err)
	}
}

func TestProvenanceIncludesSupersedeChain(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}

	episode, _ := eng.IngestEpisode(ctx, EpisodeInput{
		ID:      "ep-prov",
		SpaceID: "default",
		Kind:    "note",
		Content: "ownership changed",
		Source:  SourceInput{Kind: "note"},
	})
	task, _ := eng.UpsertEntity(ctx, EntityInput{ID: "task:prov", SpaceID: "default", Type: "Task", CanonicalName: "Prov"})
	a, _ := eng.UpsertEntity(ctx, EntityInput{ID: "person:a", SpaceID: "default", Type: "Person", CanonicalName: "A"})
	b, _ := eng.UpsertEntity(ctx, EntityInput{ID: "person:b", SpaceID: "default", Type: "Person", CanonicalName: "B"})
	oldFact, _ := eng.AssertFact(ctx, FactInput{
		ID:                   "fact-prov-old",
		SpaceID:              "default",
		Predicate:            "OWNED_BY",
		SubjectID:            task.ID,
		ObjectID:             a.ID,
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	})
	transition, err := eng.SupersedeFact(ctx, oldFact.ID, FactInput{
		ID:                   "fact-prov-new",
		SpaceID:              "default",
		Predicate:            "OWNED_BY",
		SubjectID:            task.ID,
		ObjectID:             b.ID,
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	}, "owner update")
	if err != nil {
		t.Fatalf("supersede: %v", err)
	}

	prov, err := eng.Provenance(ctx, ProvenanceRequest{
		Meta:     QueryMeta{SpaceID: "default"},
		Kind:     "fact",
		ID:       oldFact.ID,
		Temporal: TemporalFilter{IncludeInactive: true},
	})
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	foundEdge := false
	foundNode := false
	for _, edge := range prov.Edges {
		if edge.Type == "SUPERSEDES" && edge.FromID == transition.NewFactID && edge.ToID == oldFact.ID {
			foundEdge = true
		}
	}
	for _, node := range prov.Nodes {
		if node.ID == transition.NewFactID {
			foundNode = true
		}
	}
	if !foundEdge || !foundNode {
		t.Fatalf("expected supersede chain in provenance, got nodes=%#v edges=%#v", prov.Nodes, prov.Edges)
	}
}

func TestSearchRespectsSpaceIsolation(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}

	epDefault, err := eng.IngestEpisode(ctx, EpisodeInput{
		SpaceID: "default",
		Kind:    "note",
		Content: "default memory",
		Source:  SourceInput{Kind: "note"},
	})
	if err != nil {
		t.Fatalf("ingest default episode: %v", err)
	}
	epOther, err := eng.IngestEpisode(ctx, EpisodeInput{
		SpaceID: "other",
		Kind:    "note",
		Content: "other memory",
		Source:  SourceInput{Kind: "note"},
	})
	if err != nil {
		t.Fatalf("ingest other episode: %v", err)
	}

	defaultEntity, err := eng.UpsertEntity(ctx, EntityInput{
		SpaceID:       "default",
		Type:          "Project",
		CanonicalName: "Yeoul",
	})
	if err != nil {
		t.Fatalf("default entity: %v", err)
	}
	otherEntity, err := eng.UpsertEntity(ctx, EntityInput{
		SpaceID:       "other",
		Type:          "Project",
		CanonicalName: "Yeoul Other",
	})
	if err != nil {
		t.Fatalf("other entity: %v", err)
	}

	if _, err := eng.AssertFact(ctx, FactInput{
		SpaceID:              "default",
		Predicate:            "HAS_LABEL",
		SubjectID:            defaultEntity.ID,
		ValueText:            "default-only",
		SupportingEpisodeIDs: []string{epDefault.EpisodeID},
	}); err != nil {
		t.Fatalf("assert default fact: %v", err)
	}
	if _, err := eng.AssertFact(ctx, FactInput{
		SpaceID:              "other",
		Predicate:            "HAS_LABEL",
		SubjectID:            otherEntity.ID,
		ValueText:            "other-only",
		SupportingEpisodeIDs: []string{epOther.EpisodeID},
	}); err != nil {
		t.Fatalf("assert other fact: %v", err)
	}

	defaultSearch, err := eng.Search(ctx, SearchRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		QueryText: "only",
	})
	if err != nil {
		t.Fatalf("default search: %v", err)
	}
	if len(defaultSearch.Hits) != 1 || defaultSearch.Hits[0].RecordID == "" {
		t.Fatalf("unexpected default hits: %#v", defaultSearch.Hits)
	}

	otherSearch, err := eng.Search(ctx, SearchRequest{
		Meta:      QueryMeta{SpaceID: "other"},
		QueryText: "only",
	})
	if err != nil {
		t.Fatalf("other search: %v", err)
	}
	if len(otherSearch.Hits) != 1 || otherSearch.Hits[0].RecordID == defaultSearch.Hits[0].RecordID {
		t.Fatalf("unexpected other hits: %#v", otherSearch.Hits)
	}
}

func TestQueryFiltersAndPagination(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}

	ep1, err := eng.IngestEpisode(ctx, EpisodeInput{
		ID:         "ep-1",
		SpaceID:    "default",
		Kind:       "note",
		Content:    "Yeoul uses Ladybug.",
		ObservedAt: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
		Source:     SourceInput{Kind: "note", ExternalRef: "thread-1"},
	})
	if err != nil {
		t.Fatalf("ingest ep1: %v", err)
	}
	ep2, err := eng.IngestEpisode(ctx, EpisodeInput{
		ID:         "ep-2",
		SpaceID:    "default",
		Kind:       "note",
		Content:    "Yeoul also stores benchmarks.",
		ObservedAt: time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC),
		Source:     SourceInput{Kind: "bench", ExternalRef: "thread-2"},
	})
	if err != nil {
		t.Fatalf("ingest ep2: %v", err)
	}
	project, err := eng.UpsertEntity(ctx, EntityInput{
		ID:            "project:yeoul",
		SpaceID:       "default",
		Type:          "Project",
		CanonicalName: "Yeoul",
	})
	if err != nil {
		t.Fatalf("upsert project: %v", err)
	}
	ladybug, err := eng.UpsertEntity(ctx, EntityInput{
		ID:            "database:ladybug",
		SpaceID:       "default",
		Type:          "Database",
		CanonicalName: "Ladybug",
	})
	if err != nil {
		t.Fatalf("upsert ladybug: %v", err)
	}
	if _, err := eng.AssertFact(ctx, FactInput{
		ID:                   "fact-1",
		SpaceID:              "default",
		Predicate:            "USES_STORAGE_ENGINE",
		SubjectID:            project.ID,
		ObjectID:             ladybug.ID,
		ValueText:            "Yeoul uses Ladybug.",
		SupportingEpisodeIDs: []string{ep1.EpisodeID},
		ObservedAt:           time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("assert fact-1: %v", err)
	}
	if _, err := eng.AssertFact(ctx, FactInput{
		ID:                   "fact-2",
		SpaceID:              "default",
		Predicate:            "TRACKS",
		SubjectID:            project.ID,
		ValueText:            "Yeoul tracks benchmarks.",
		SupportingEpisodeIDs: []string{ep2.EpisodeID},
		ObservedAt:           time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("assert fact-2: %v", err)
	}

	sourceScopedSearch, err := eng.Search(ctx, SearchRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		QueryText: "Yeoul",
		Types:     []string{"fact"},
		Scope:     ScopeFilter{SourceIDs: []string{ep1.SourceID}, SourceKinds: []string{"note"}},
	})
	if err != nil {
		t.Fatalf("source scoped search: %v", err)
	}
	if len(sourceScopedSearch.Hits) != 1 || sourceScopedSearch.Hits[0].RecordID != "fact-1" {
		t.Fatalf("expected source scope to keep only fact-1, got %#v", sourceScopedSearch.Hits)
	}
	sourceScopedIncluded, err := eng.Search(ctx, SearchRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		QueryText: "Yeoul",
		Types:     []string{"fact"},
		Scope:     ScopeFilter{SourceKinds: []string{"note"}},
		Include:   Include{SupportingEpisodes: true},
	})
	if err != nil {
		t.Fatalf("source scoped included search: %v", err)
	}
	if len(sourceScopedIncluded.Included.Episodes) != 1 || sourceScopedIncluded.Included.Episodes[0].ID != ep1.EpisodeID {
		t.Fatalf("expected included support to respect source scope, got %#v", sourceScopedIncluded.Included.Episodes)
	}
	entityTypeScopedSearch, err := eng.Search(ctx, SearchRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		QueryText: "Yeoul",
		Types:     []string{"fact"},
		Scope:     ScopeFilter{EntityTypes: []string{"Database"}},
	})
	if err != nil {
		t.Fatalf("entity type scoped search: %v", err)
	}
	if len(entityTypeScopedSearch.Hits) != 1 || entityTypeScopedSearch.Hits[0].RecordID != "fact-1" {
		t.Fatalf("expected entity type scope to keep only fact-1, got %#v", entityTypeScopedSearch.Hits)
	}

	sourceScopedFacts, err := eng.LookupFacts(ctx, FactLookupRequest{
		Meta:  QueryMeta{SpaceID: "default"},
		Scope: ScopeFilter{SourceKinds: []string{"note"}},
	})
	if err != nil {
		t.Fatalf("source scoped lookup: %v", err)
	}
	if len(sourceScopedFacts.Facts) != 1 || sourceScopedFacts.Facts[0].ID != "fact-1" {
		t.Fatalf("expected source scope to keep only fact-1, got %#v", sourceScopedFacts.Facts)
	}

	searchPage1, err := eng.Search(ctx, SearchRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		QueryText: "Yeoul",
		AnchorIDs: []string{project.ID},
		Page:      Page{Limit: 1},
	})
	if err != nil {
		t.Fatalf("search page1: %v", err)
	}
	if len(searchPage1.Hits) != 1 || searchPage1.Meta.NextCursor == "" {
		t.Fatalf("unexpected search page1: %#v", searchPage1)
	}
	searchPage2, err := eng.Search(ctx, SearchRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		QueryText: "Yeoul",
		AnchorIDs: []string{project.ID},
		Page:      Page{Limit: 10, Cursor: searchPage1.Meta.NextCursor},
	})
	if err != nil {
		t.Fatalf("search page2: %v", err)
	}
	if len(searchPage2.Hits) == 0 {
		t.Fatal("expected second search page")
	}

	factsPage1, err := eng.LookupFacts(ctx, FactLookupRequest{
		Meta:       QueryMeta{SpaceID: "default"},
		SubjectIDs: []string{project.ID},
		Page:       Page{Limit: 1},
	})
	if err != nil {
		t.Fatalf("lookup facts page1: %v", err)
	}
	if len(factsPage1.Facts) != 1 || factsPage1.Meta.NextCursor == "" {
		t.Fatalf("unexpected facts page1: %#v", factsPage1)
	}

	asOf := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	timeline, err := eng.Timeline(ctx, TimelineRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		AnchorIDs: []string{project.ID},
		Temporal:  TemporalFilter{AsOf: &asOf},
	})
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	for _, event := range timeline.Events {
		if event.Timestamp.After(asOf) {
			t.Fatalf("timeline included future event: %#v", event)
		}
	}
	sourceScopedTimeline, err := eng.Timeline(ctx, TimelineRequest{
		Meta:       QueryMeta{SpaceID: "default"},
		AnchorIDs:  []string{project.ID},
		EventTypes: []string{"fact_created"},
		Scope:      ScopeFilter{SourceKinds: []string{"note"}},
	})
	if err != nil {
		t.Fatalf("source scoped timeline: %v", err)
	}
	if len(sourceScopedTimeline.Events) != 1 || sourceScopedTimeline.Events[0].RecordID != "fact-1" {
		t.Fatalf("expected source scope to keep only fact-1 timeline event, got %#v", sourceScopedTimeline.Events)
	}

	provenance, err := eng.Provenance(ctx, ProvenanceRequest{
		Meta:     QueryMeta{SpaceID: "default"},
		Kind:     "fact",
		ID:       "fact-1",
		MaxDepth: 1,
	})
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	for _, node := range provenance.Nodes {
		if node.Type == "Source" {
			t.Fatalf("expected max-depth=1 to exclude source nodes: %#v", provenance.Nodes)
		}
	}

	hood, err := eng.Neighborhood(ctx, NeighborhoodRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		AnchorIDs: []string{project.ID},
		MaxHops:   2,
		NodeTypes: []string{"Entity", "Fact", "Episode"},
	})
	if err != nil {
		t.Fatalf("neighborhood: %v", err)
	}
	if len(hood.Nodes) < 3 {
		t.Fatalf("expected expanded neighborhood, got %#v", hood)
	}
	sourceScopedHood, err := eng.Neighborhood(ctx, NeighborhoodRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		AnchorIDs: []string{project.ID},
		MaxHops:   2,
		Scope:     ScopeFilter{SourceKinds: []string{"note"}},
	})
	if err != nil {
		t.Fatalf("source scoped neighborhood: %v", err)
	}
	for _, node := range sourceScopedHood.Nodes {
		if node.ID == "fact-2" {
			t.Fatalf("source scoped neighborhood included filtered fact: %#v", sourceScopedHood.Nodes)
		}
	}
}

func TestGetRecordTemporalVisibility(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}

	entity, err := eng.UpsertEntity(ctx, EntityInput{
		ID:            "entity:temporal",
		SpaceID:       "default",
		Type:          "Project",
		CanonicalName: "Temporal",
	})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	before := entity.CreatedAt.Add(-time.Second)
	_, err = eng.GetRecord(ctx, GetRecordRequest{
		Kind:     "entity",
		ID:       entity.ID,
		Temporal: TemporalFilter{AsOf: &before},
	})
	if err == nil {
		t.Fatal("expected get record to reject pre-creation as_of")
	}
	if !strings.Contains(err.Error(), "not visible") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestIngestBatchIsAtomic(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}

	_, err = eng.IngestBatch(ctx, BatchInput{
		Episodes: []EpisodeInput{
			{
				ID:      "ep-batch",
				SpaceID: "default",
				Kind:    "note",
				Content: "batch atomicity",
				Source:  SourceInput{Kind: "note", ExternalRef: "batch"},
			},
		},
		Facts: []FactInput{
			{
				ID:                   "fact-invalid",
				SpaceID:              "default",
				Predicate:            "BROKEN",
				SubjectID:            "missing-entity",
				SupportingEpisodeIDs: []string{"ep-batch"},
			},
		},
	})
	if err == nil {
		t.Fatal("expected batch failure")
	}

	search, err := eng.Search(ctx, SearchRequest{
		Meta:      QueryMeta{SpaceID: "default"},
		QueryText: "batch atomicity",
	})
	if err != nil {
		t.Fatalf("search after failed batch: %v", err)
	}
	if len(search.Hits) != 0 {
		t.Fatalf("expected failed batch to leave no records, got %#v", search.Hits)
	}
}

// TestIngestBatchCommitsAtOneTransactionTime drives an advancing clock so every
// extra system-time read would stamp a later second. A batch must still pin one
// transaction time for all of its records, so no historical cut can show the
// episode while omitting the entity and fact committed by the same call.
func TestIngestBatchCommitsAtOneTransactionTime(t *testing.T) {
	ctx := context.Background()
	store := &countingStore{}
	eng := newEngine(Config{}, store)
	rawEng := eng

	base := time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)
	var ticks int64
	rawEng.mu.Lock()
	rawEng.now = func() time.Time {
		ticks++
		return base.Add(time.Duration(ticks) * time.Second)
	}
	rawEng.mu.Unlock()

	if _, err := eng.IngestBatch(ctx, BatchInput{
		Episodes: []EpisodeInput{{ID: "ep:batch", Kind: "note", Content: "atomic batch", Source: SourceInput{Kind: "note"}}},
		Entities: []EntityInput{{ID: "entity:batch", Type: "Thing", CanonicalName: "atomic"}},
		Facts: []FactInput{{
			ID:                   "fact:batch",
			Predicate:            "HAS_STATE",
			SubjectID:            "entity:batch",
			ValueText:            "one transaction",
			SupportingEpisodeIDs: []string{"ep:batch"},
		}},
	}); err != nil {
		t.Fatalf("ingest batch: %v", err)
	}

	rawEng.mu.RLock()
	episode := rawEng.episodes["ep:batch"]
	entity := rawEng.entities["entity:batch"]
	fact := rawEng.facts["fact:batch"]
	revisionTimes := make([]time.Time, 0, 1)
	for _, revision := range rawEng.factRevisions {
		if revision.FactID == "fact:batch" {
			revisionTimes = append(revisionTimes, revision.TxTime)
		}
	}
	rawEng.mu.RUnlock()

	committedAt := episode.IngestedAt
	if entity.CreatedAt != committedAt || fact.CreatedAt != committedAt {
		t.Fatalf("expected one transaction time for the batch, got episode=%s entity=%s fact=%s", committedAt, entity.CreatedAt, fact.CreatedAt)
	}
	if len(revisionTimes) == 0 {
		t.Fatal("expected a revision for the batch fact")
	}
	for _, txTime := range revisionTimes {
		if txTime != committedAt {
			t.Fatalf("expected revisions to share the batch transaction time %s, got %s", committedAt, txTime)
		}
	}

	// The atomic batch is wholly visible at its commit time and wholly absent
	// before it. A partial cut would expose the episode alone.
	for _, record := range []struct {
		kind string
		id   string
	}{
		{kind: "episode", id: "ep:batch"},
		{kind: "entity", id: "entity:batch"},
		{kind: "fact", id: "fact:batch"},
	} {
		before := committedAt.Add(-time.Nanosecond)
		if _, err := eng.GetRecord(ctx, GetRecordRequest{
			Kind:     record.kind,
			ID:       record.id,
			Temporal: TemporalFilter{AsOf: &before, IncludeInactive: true},
		}); err == nil {
			t.Fatalf("expected %s to be invisible before the batch commit time", record.kind)
		}
		at := committedAt
		resp, err := eng.GetRecord(ctx, GetRecordRequest{
			Kind:     record.kind,
			ID:       record.id,
			Temporal: TemporalFilter{AsOf: &at, IncludeInactive: true},
		})
		if err != nil {
			t.Fatalf("expected %s to be visible at the batch commit time: %v", record.kind, err)
		}
		if resp.Record == nil {
			t.Fatalf("expected a %s record at the batch commit time", record.kind)
		}
	}
}

func TestIngestBatchRejectsRevisionImport(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}

	_, err = eng.IngestBatch(ctx, BatchInput{
		EntityRevisions: []EntityRevision{{ID: "entityrev:restore", EntityID: "entity:restore"}},
	})
	if err == nil {
		t.Fatal("expected public revision import to fail")
	}
}

func TestImportedRevisionIDsDoNotCollideWithGeneratedIDs(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	rawEng.mu.Lock()
	defer rawEng.mu.Unlock()
	rawEng.factRevisions["factrev_000001"] = FactRevision{ID: "factrev_000001", FactID: "fact:restore"}
	if got := rawEng.newIDLocked("factrev"); got == "factrev_000001" {
		t.Fatalf("generated colliding revision id: %s", got)
	}
	if _, ok := rawEng.factRevisions["factrev_000001"]; !ok {
		t.Fatal("expected imported revision to remain present")
	}
}

// TestRevisionComesAfterPrefersNumericOrderAtDigitBoundary pins the revision
// ordering helper directly. A tie on transaction time is broken by the numeric
// revision order recovered from the generated revision ID, because raw text
// ordering flips at a digit boundary and would otherwise let the older
// representation win.
func TestRevisionComesAfterPrefersNumericOrderAtDigitBoundary(t *testing.T) {
	at := time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)
	older := "factrev_999999"
	newer := "factrev_1000001"
	if !(newer < older) {
		t.Fatalf("expected raw text ordering to invert the digit boundary: %s vs %s", newer, older)
	}
	if revisionOrder(newer) <= revisionOrder(older) {
		t.Fatalf("expected numeric order to keep %s after %s", newer, older)
	}
	if !revisionComesAfter(newer, at, older, at) {
		t.Fatalf("expected %s to be ordered after %s at one instant", newer, older)
	}
	if revisionComesAfter(older, at, newer, at) {
		t.Fatalf("expected %s not to be ordered after %s at one instant", older, newer)
	}
	// A later transaction time wins regardless of the ID order.
	earlier := at.Add(-time.Second)
	if revisionComesAfter(older, earlier, newer, at) {
		t.Fatalf("expected the later transaction time to win over the ID order")
	}
	if !revisionComesAfter(newer, at, older, earlier) {
		t.Fatalf("expected the later transaction time to be ordered after the earlier one")
	}
}
func TestAssertFactRequiresSupportingEpisode(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}

	entity, err := eng.UpsertEntity(ctx, EntityInput{
		SpaceID:       "default",
		Type:          "Project",
		CanonicalName: "Yeoul",
	})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}

	_, err = eng.AssertFact(ctx, FactInput{
		SpaceID:   "default",
		Predicate: "HAS_STATE",
		SubjectID: entity.ID,
		ValueText: "no provenance",
	})
	if err == nil {
		t.Fatal("expected provenance validation error")
	}
}

// TestFactSupportValidationCoversEveryPath pins the shared required-input check
// in assertFactLocked, so SupersedeFact cannot create an unsupported replacement
// and IngestBatch cannot skip the same check the public wrappers enforce.
func TestFactSupportValidationCoversEveryPath(t *testing.T) {
	ctx := context.Background()

	assertInvalid := func(t *testing.T, err error) {
		t.Helper()
		var yeErr *Error
		if !errors.As(err, &yeErr) {
			t.Fatalf("expected structured error, got %v", err)
		}
		if yeErr.Code != ErrInputInvalid {
			t.Fatalf("expected %s, got %s", ErrInputInvalid, yeErr.Code)
		}
		if yeErr.Details["field"] != "supporting_episode_ids" {
			t.Fatalf("expected supporting_episode_ids field, got %#v", yeErr.Details)
		}
	}

	seed := func(t *testing.T) (*engine, Entity) {
		t.Helper()
		eng, err := Open(ctx, Config{InMemory: true})
		if err != nil {
			t.Fatalf("open engine: %v", err)
		}
		entity, err := eng.UpsertEntity(ctx, EntityInput{
			ID:            "entity:support",
			SpaceID:       "default",
			Type:          "Project",
			CanonicalName: "Support",
		})
		if err != nil {
			t.Fatalf("upsert entity: %v", err)
		}
		return eng.(*engine), *entity
	}

	t.Run("public assert", func(t *testing.T) {
		eng, entity := seed(t)
		_, err := eng.AssertFact(ctx, FactInput{SpaceID: "default", Predicate: "HAS_STATE", SubjectID: entity.ID})
		assertInvalid(t, err)
	})

	t.Run("batch ingest", func(t *testing.T) {
		eng, _ := seed(t)
		_, err := eng.IngestBatch(ctx, BatchInput{
			Entities: []EntityInput{{ID: "entity:batch-support", SpaceID: "default", Type: "Project", CanonicalName: "Batch"}},
			Facts:    []FactInput{{ID: "fact:batch-support", SpaceID: "default", Predicate: "HAS_STATE", SubjectID: "entity:batch-support"}},
		})
		assertInvalid(t, err)
		if _, lookupErr := eng.GetFact(ctx, "fact:batch-support"); lookupErr == nil {
			t.Fatal("expected the rejected batch fact to be absent")
		}
	})

	t.Run("blank support is empty", func(t *testing.T) {
		eng, entity := seed(t)
		_, err := eng.AssertFact(ctx, FactInput{SpaceID: "default", Predicate: "HAS_STATE", SubjectID: entity.ID, SupportingEpisodeIDs: []string{"  ", ""}})
		assertInvalid(t, err)
	})

	t.Run("supersede replacement", func(t *testing.T) {
		eng, entity := seed(t)
		episode, err := eng.IngestEpisode(ctx, EpisodeInput{
			ID:      "ep-support",
			SpaceID: "default",
			Kind:    "note",
			Content: "support validation",
			Source:  SourceInput{Kind: "note", ExternalRef: "support"},
		})
		if err != nil {
			t.Fatalf("ingest episode: %v", err)
		}
		oldFact, err := eng.AssertFact(ctx, FactInput{
			ID:                   "fact:support-old",
			SpaceID:              "default",
			Predicate:            "HAS_STATE",
			SubjectID:            entity.ID,
			ValueText:            "old",
			SupportingEpisodeIDs: []string{episode.EpisodeID},
		})
		if err != nil {
			t.Fatalf("assert old fact: %v", err)
		}
		factsBefore := len(eng.facts)
		revisionsBefore := len(eng.factRevisions)

		_, err = eng.SupersedeFact(ctx, oldFact.ID, FactInput{
			ID:        "fact:support-new",
			SpaceID:   "default",
			Predicate: "HAS_STATE",
			SubjectID: entity.ID,
			ValueText: "new without support",
		}, "unsupported replacement")
		assertInvalid(t, err)

		if _, ok := eng.facts["fact:support-new"]; ok {
			t.Fatal("expected no replacement fact to be stored")
		}
		if len(eng.facts) != factsBefore {
			t.Fatalf("expected no new fact, got %d (was %d)", len(eng.facts), factsBefore)
		}
		if len(eng.factRevisions) != revisionsBefore {
			t.Fatalf("expected no new revisions, got %d (was %d)", len(eng.factRevisions), revisionsBefore)
		}
		storedOld, ok := eng.facts[oldFact.ID]
		if !ok {
			t.Fatal("expected the previously active fact to remain")
		}
		if storedOld.Status != factStatusActive {
			t.Fatalf("expected the old fact to stay active, got %q", storedOld.Status)
		}
	})
}

func TestEpisodeConflictingReplayIsRejected(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}

	_, err = eng.IngestEpisode(ctx, EpisodeInput{
		ID:      "ep-fixed",
		SpaceID: "default",
		Kind:    "note",
		Content: "original",
		Source:  SourceInput{Kind: "note"},
	})
	if err != nil {
		t.Fatalf("initial ingest: %v", err)
	}

	_, err = eng.IngestEpisode(ctx, EpisodeInput{
		ID:      "ep-fixed",
		SpaceID: "default",
		Kind:    "note",
		Content: "changed",
		Source:  SourceInput{Kind: "note"},
	})
	if err == nil {
		t.Fatal("expected conflicting replay error")
	}
}

type countingStore struct {
	state     persistedState
	saveCount int
}

func (s *countingStore) Load() (*persistedState, error) {
	state := s.state
	if state.Version == 0 {
		state = emptyPersistedState()
	}
	state.Sources = defaultMap(state.Sources)
	state.Episodes = defaultMap(state.Episodes)
	state.Entities = defaultMap(state.Entities)
	state.Facts = defaultMap(state.Facts)
	state.FactRevisions = defaultMap(state.FactRevisions)
	state.EntityRevisions = defaultMap(state.EntityRevisions)
	state.MigrationWatermarks = defaultMap(state.MigrationWatermarks)
	return &state, nil
}

func (s *countingStore) Save(state persistedState) error {
	s.saveCount++
	s.state = clonePersistedState(state)
	return nil
}

func (s *countingStore) Close() error {
	return nil
}

type failingStore struct {
	countingStore
	failSave bool
}

func (s *failingStore) Save(state persistedState) error {
	if s.failSave {
		return errors.New("save failed")
	}
	return s.countingStore.Save(state)
}

func TestSupersedeFactRestoresMemoryOnSaveFailure(t *testing.T) {
	ctx := context.Background()
	store := &failingStore{}
	eng := newEngine(Config{}, store)

	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "rollback", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{Type: "Thing", CanonicalName: "rollback"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	oldFact, err := eng.AssertFact(ctx, FactInput{Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "old", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert fact: %v", err)
	}

	store.failSave = true
	_, err = eng.SupersedeFact(ctx, oldFact.ID, FactInput{ID: "fact-new", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "new", SupportingEpisodeIDs: []string{episode.EpisodeID}}, "test")
	if err == nil {
		t.Fatal("expected save failure")
	}
	gotOld, err := eng.GetFact(ctx, oldFact.ID)
	if err != nil {
		t.Fatalf("get old fact: %v", err)
	}
	if gotOld.Status != factStatusActive {
		t.Fatalf("expected old fact restored active, got %s", gotOld.Status)
	}
	if _, err := eng.GetFact(ctx, "fact-new"); err == nil {
		t.Fatal("expected replacement fact to be rolled back")
	}
}

func TestMutatorsRestoreMemoryOnSaveFailure(t *testing.T) {
	ctx := context.Background()
	store := &failingStore{}
	eng := newEngine(Config{}, store)

	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "seed", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{Type: "Thing", CanonicalName: "seed"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	fact, err := eng.AssertFact(ctx, FactInput{Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "seed", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert fact: %v", err)
	}

	store.failSave = true
	if _, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-failed", Kind: "note", Content: "failed", Source: SourceInput{Kind: "note"}}); err == nil {
		t.Fatal("expected ingest save failure")
	}
	if _, err := eng.GetEpisode(ctx, "ep-failed"); err == nil {
		t.Fatal("expected failed episode to be rolled back")
	}
	if _, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:failed", Type: "Thing", CanonicalName: "failed"}); err == nil {
		t.Fatal("expected entity save failure")
	}
	if _, err := eng.GetEntity(ctx, "entity:failed"); err == nil {
		t.Fatal("expected failed entity to be rolled back")
	}
	if _, err := eng.AssertFact(ctx, FactInput{ID: "fact-failed", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "failed", SupportingEpisodeIDs: []string{episode.EpisodeID}}); err == nil {
		t.Fatal("expected fact save failure")
	}
	if _, err := eng.GetFact(ctx, "fact-failed"); err == nil {
		t.Fatal("expected failed fact to be rolled back")
	}
	if _, err := eng.RetractFact(ctx, fact.ID, "failed"); err == nil {
		t.Fatal("expected retract save failure")
	}
	gotFact, err := eng.GetFact(ctx, fact.ID)
	if err != nil {
		t.Fatalf("get fact: %v", err)
	}
	if gotFact.Status != factStatusActive {
		t.Fatalf("expected retraction rollback, got %s", gotFact.Status)
	}
}

func TestSourceIDsAreSpaceScoped(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	first, err := eng.IngestEpisode(ctx, EpisodeInput{SpaceID: "a", Kind: "note", Content: "same", Source: SourceInput{Kind: "note", ExternalRef: "same", Metadata: map[string]any{"space": "a"}}})
	if err != nil {
		t.Fatalf("ingest first: %v", err)
	}
	second, err := eng.IngestEpisode(ctx, EpisodeInput{SpaceID: "b", Kind: "note", Content: "same", Source: SourceInput{Kind: "note", ExternalRef: "same", Metadata: map[string]any{"space": "b"}}})
	if err != nil {
		t.Fatalf("ingest second: %v", err)
	}
	if first.SourceID == second.SourceID {
		t.Fatalf("expected space-scoped source IDs, got %q", first.SourceID)
	}
	if _, err := eng.IngestEpisode(ctx, EpisodeInput{SpaceID: "b", Kind: "note", Content: "bad", SourceID: first.SourceID, Source: SourceInput{Kind: "note"}}); err == nil {
		t.Fatal("expected explicit cross-space source reuse to fail")
	}
}

func TestCardinalityOneBackfillDoesNotInvalidateNonOverlappingCurrent(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "validity", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{Type: "Thing", CanonicalName: "validity"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	june := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	may := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	current, err := eng.AssertFact(ctx, FactInput{Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "current", ValidFrom: june, SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert current fact: %v", err)
	}
	if _, err := eng.AssertFact(ctx, FactInput{Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "backfill", ValidTo: may, Cardinality: factCardinalityOne, SupportingEpisodeIDs: []string{episode.EpisodeID}}); err != nil {
		t.Fatalf("assert bounded backfill: %v", err)
	}
	got, err := eng.GetFact(ctx, current.ID)
	if err != nil {
		t.Fatalf("get current fact: %v", err)
	}
	if got.Status != factStatusActive {
		t.Fatalf("expected current fact to remain active, got %s", got.Status)
	}
	june15 := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	facts, err := eng.LookupFacts(ctx, FactLookupRequest{SubjectIDs: []string{entity.ID}, Temporal: TemporalFilter{ValidAt: &june15}})
	if err != nil {
		t.Fatalf("lookup current valid_at: %v", err)
	}
	if len(facts.Facts) != 1 || facts.Facts[0].ID != current.ID {
		t.Fatalf("expected current fact at june valid_at, got %#v", facts.Facts)
	}
}

// TestSupersedeFactKeepsTransactionHistory pins that an explicit, target-only
// supersession still records an ordered transition: a historical cut taken
// before the supersession sees the retired fact active, and the current read
// sees the replacement.
func TestSupersedeFactKeepsTransactionHistory(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	rawEng.now = func() time.Time {
		now = now.Add(time.Microsecond)
		return now
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "correction", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{Type: "Thing", CanonicalName: "correction"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	validFrom := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	oldFact, err := eng.AssertFact(ctx, FactInput{ID: "fact:correction-old", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "old", ValidFrom: validFrom, SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert old fact: %v", err)
	}
	beforeCorrection := oldFact.CreatedAt.Add(time.Nanosecond)
	result, err := eng.SupersedeFact(ctx, oldFact.ID, FactInput{Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "new", ValidFrom: validFrom, SupportingEpisodeIDs: []string{episode.EpisodeID}}, "explicit correction")
	if err != nil {
		t.Fatalf("supersede fact: %v", err)
	}
	historical, err := eng.LookupFacts(ctx, FactLookupRequest{SubjectIDs: []string{entity.ID}, Temporal: TemporalFilter{AsOf: &beforeCorrection, ValidAt: &validFrom}})
	if err != nil {
		t.Fatalf("historical lookup: %v", err)
	}
	if len(historical.Facts) != 1 || historical.Facts[0].ID != oldFact.ID {
		t.Fatalf("expected old fact historically, got %#v", historical.Facts)
	}
	current, err := eng.LookupFacts(ctx, FactLookupRequest{SubjectIDs: []string{entity.ID}, Temporal: TemporalFilter{ValidAt: &validFrom}})
	if err != nil {
		t.Fatalf("current lookup: %v", err)
	}
	if len(current.Facts) != 1 || current.Facts[0].ID != result.NewFactID {
		t.Fatalf("expected new fact currently, got %#v", current.Facts)
	}
}
func TestLegacyBitemporalSeedPreservesHistoricalActiveFact(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	createdAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	updatedAt := createdAt.Add(time.Hour)
	asOfBeforeSupersede := createdAt.Add(time.Minute)

	rawEng.applyState(persistedState{
		Version: 1,
		Sources: map[string]Source{
			"src:legacy": {ID: "src:legacy", SpaceID: "default", Kind: "note", CreatedAt: createdAt},
		},
		Episodes: map[string]Episode{
			"ep:legacy": {ID: "ep:legacy", SpaceID: "default", Kind: "note", Content: "legacy", SourceID: "src:legacy", IngestedAt: createdAt},
		},
		Entities: map[string]Entity{
			"entity:legacy": {ID: "entity:legacy", SpaceID: "default", Type: "Thing", CanonicalName: "Legacy", CreatedAt: createdAt, UpdatedAt: createdAt},
		},
		Facts: map[string]Fact{
			"fact:legacy": {
				ID:                   "fact:legacy",
				SpaceID:              "default",
				Predicate:            "HAS_STATE",
				SubjectID:            "entity:legacy",
				ValueText:            "legacy state",
				Status:               factStatusSuperseded,
				CreatedAt:            createdAt,
				UpdatedAt:            updatedAt,
				SupportingEpisodeIDs: []string{"ep:legacy"},
				Metadata:             map[string]any{"superseded_by": "fact:new", "keep": "yes"},
			},
		},
	})

	historical, err := eng.LookupFacts(ctx, FactLookupRequest{
		SubjectIDs: []string{"entity:legacy"},
		Temporal:   TemporalFilter{AsOf: &asOfBeforeSupersede},
	})
	if err != nil {
		t.Fatalf("historical lookup: %v", err)
	}
	if len(historical.Facts) != 1 || historical.Facts[0].ID != "fact:legacy" || historical.Facts[0].Status != factStatusActive {
		t.Fatalf("expected seeded active historical fact, got %#v", historical.Facts)
	}
	if _, ok := rawEng.factRevisions["seed:fact:legacy:initial"]; !ok {
		t.Fatalf("expected initial seed revision, got %#v", rawEng.factRevisions)
	}
	if _, ok := historical.Facts[0].Metadata["superseded_by"]; ok {
		t.Fatalf("expected lifecycle metadata stripped from historical seed, got %#v", historical.Facts[0].Metadata)
	}
}

func TestTimelineAsOfUsesEpisodeIngestKnowledgeTime(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	observedAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ingestedAt := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	asOfBeforeIngest := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	rawEng.applyState(persistedState{
		Version: 1,
		Sources: map[string]Source{
			"src:late": {ID: "src:late", SpaceID: "default", Kind: "note", CreatedAt: ingestedAt},
		},
		Episodes: map[string]Episode{
			"ep:late": {ID: "ep:late", SpaceID: "default", Kind: "note", Content: "known later", SourceID: "src:late", ObservedAt: observedAt, IngestedAt: ingestedAt},
		},
	})

	timeline, err := eng.Timeline(ctx, TimelineRequest{Temporal: TemporalFilter{AsOf: &asOfBeforeIngest}})
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	if timelineHasEvent(timeline.Events, "evt:ep:late") {
		t.Fatalf("expected as_of before ingest to hide episode, got %#v", timeline.Events)
	}
}

func TestTimelineIncludesLifecycleEventsByDefaultAtTransactionTime(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	rawEng.now = func() time.Time {
		now = now.Add(time.Second)
		return now
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "backdated correction", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{Type: "Thing", CanonicalName: "timeline lifecycle"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	oldFact, err := eng.AssertFact(ctx, FactInput{Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "old", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert old: %v", err)
	}
	validFrom := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	_, err = eng.SupersedeFact(ctx, oldFact.ID, FactInput{Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "new", ValidFrom: validFrom, SupportingEpisodeIDs: []string{episode.EpisodeID}}, "backdated")
	if err != nil {
		t.Fatalf("supersede: %v", err)
	}
	oldStored, err := eng.GetFact(ctx, oldFact.ID)
	if err != nil {
		t.Fatalf("get old: %v", err)
	}

	timeline, err := eng.Timeline(ctx, TimelineRequest{AnchorIDs: []string{entity.ID}})
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	var superseded TimelineEvent
	for _, event := range timeline.Events {
		if event.EventID == "evt:"+oldFact.ID+":superseded" {
			superseded = event
			break
		}
	}
	if superseded.EventID == "" {
		t.Fatalf("expected default timeline to include superseded event, got %#v", timeline.Events)
	}
	if !superseded.Timestamp.Equal(oldStored.UpdatedAt) || superseded.Timestamp.Equal(validFrom) {
		t.Fatalf("expected superseded event at transaction time %s, got %s", oldStored.UpdatedAt, superseded.Timestamp)
	}
}

// TestSupersedeFactProvenanceRecordsOnlyTarget pins that a replacement records
// exactly the fact it retires. A sibling occupant of the same slot is neither
// reported in the lineage nor retired, and the provenance graph says the same.
func TestSupersedeFactProvenanceRecordsOnlyTarget(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "target provenance", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:target-prov", Type: "Thing", CanonicalName: "Target Provenance"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	target, err := eng.AssertFact(ctx, FactInput{ID: "fact:target-prov", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "target", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert target: %v", err)
	}
	sibling, err := eng.AssertFact(ctx, FactInput{ID: "fact:sibling-prov", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "sibling", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert sibling: %v", err)
	}
	result, err := eng.SupersedeFact(ctx, target.ID, FactInput{ID: "fact:target-prov-new", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "replacement", SupportingEpisodeIDs: []string{episode.EpisodeID}}, "explicit replacement")
	if err != nil {
		t.Fatalf("supersede target: %v", err)
	}
	stored, err := eng.GetFact(ctx, result.NewFactID)
	if err != nil {
		t.Fatalf("get replacement: %v", err)
	}
	if got := metadataStringIDs(stored.Metadata["supersedes"]); !slices.Equal(got, []string{target.ID}) {
		t.Fatalf("expected lineage %v, got %#v", []string{target.ID}, stored.Metadata)
	}

	prov, err := eng.Provenance(ctx, ProvenanceRequest{Kind: "fact", ID: result.NewFactID, Temporal: TemporalFilter{IncludeInactive: true}})
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	edges := map[string]bool{}
	for _, edge := range prov.Edges {
		if edge.Type == "SUPERSEDES" && edge.FromID == result.NewFactID {
			edges[edge.ToID] = true
		}
	}
	if !edges[target.ID] || edges[sibling.ID] {
		t.Fatalf("expected a lineage edge to %s only, got %#v", target.ID, prov.Edges)
	}
	storedSibling, err := eng.GetFact(ctx, sibling.ID)
	if err != nil {
		t.Fatalf("get sibling: %v", err)
	}
	if storedSibling.Status != factStatusActive {
		t.Fatalf("expected the sibling occupant to stay active, got %q", storedSibling.Status)
	}
}

// TestSupersedeFactIsTargetOnly pins the core guarantee: superseding one fact
// retires exactly that fact. Every other active occupant of the same
// subject + predicate slot stays active, and the replacement's lineage is
// exactly the single target as a list.
func TestSupersedeFactIsTargetOnly(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "target only", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:target-only", Type: "Thing", CanonicalName: "Target Only"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	ids := []string{"fact:target-only-a", "fact:target-only-b", "fact:target-only-c"}
	facts := make(map[string]*Fact, len(ids))
	for _, id := range ids {
		fact, err := eng.AssertFact(ctx, FactInput{ID: id, Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: id, SupportingEpisodeIDs: []string{episode.EpisodeID}})
		if err != nil {
			t.Fatalf("assert %s: %v", id, err)
		}
		facts[id] = fact
	}
	target := facts["fact:target-only-b"]
	result, err := eng.SupersedeFact(ctx, target.ID, FactInput{ID: "fact:target-only-new", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "replacement", SupportingEpisodeIDs: []string{episode.EpisodeID}}, "target only replacement")
	if err != nil {
		t.Fatalf("supersede target: %v", err)
	}
	for _, id := range ids {
		got, err := eng.GetFact(ctx, id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		wantStatus := factStatusActive
		if id == target.ID {
			wantStatus = factStatusSuperseded
		}
		if got.Status != wantStatus {
			t.Fatalf("expected %s status %q, got %q", id, wantStatus, got.Status)
		}
	}
	replacement, err := eng.GetFact(ctx, result.NewFactID)
	if err != nil {
		t.Fatalf("get replacement: %v", err)
	}
	listed, isList := replacement.Metadata["supersedes"].([]string)
	if !isList {
		t.Fatalf("expected supersedes to be recorded as a list, got %#v", replacement.Metadata["supersedes"])
	}
	if !slices.Equal(listed, []string{target.ID}) {
		t.Fatalf("expected lineage exactly %v, got %#v", []string{target.ID}, listed)
	}
	snapshot, err := Snapshot(ctx, eng)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if got := metadataStringIDs(snapshot.Facts[result.NewFactID].Metadata["supersedes"]); !slices.Equal(got, []string{target.ID}) {
		t.Fatalf("expected snapshot lineage exactly %v, got %#v", []string{target.ID}, got)
	}
}

// TestSupersedeFactMetadataSurvivesReopen pins that the replacement's lineage
// and the retired target's status are durable across a reopen of the default
// LatticeDB file database.
func TestSupersedeFactMetadataSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "supersede-metadata.db")
	eng, err := Open(ctx, Config{DatabasePath: dbPath, CreateIfMissing: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "durable supersede", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:durable", Type: "Thing", CanonicalName: "Durable"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	target, err := eng.AssertFact(ctx, FactInput{ID: "fact:durable-target", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "old", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert target: %v", err)
	}
	result, err := eng.SupersedeFact(ctx, target.ID, FactInput{ID: "fact:durable-replacement", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "new", SupportingEpisodeIDs: []string{episode.EpisodeID}}, "durable replacement")
	if err != nil {
		t.Fatalf("supersede target: %v", err)
	}
	if err := eng.Close(ctx); err != nil {
		t.Fatalf("close engine: %v", err)
	}

	reopened, err := Open(ctx, Config{DatabasePath: dbPath, ReadOnly: true})
	if err != nil {
		t.Fatalf("reopen engine: %v", err)
	}
	defer func() { _ = reopened.Close(ctx) }()
	got, err := reopened.GetFact(ctx, result.NewFactID)
	if err != nil {
		t.Fatalf("get replacement: %v", err)
	}
	if lineage := metadataStringIDs(got.Metadata["supersedes"]); !slices.Equal(lineage, []string{target.ID}) {
		t.Fatalf("expected lineage %v after reopen, got %#v", []string{target.ID}, got.Metadata)
	}
	retired, err := reopened.GetFact(ctx, target.ID)
	if err != nil {
		t.Fatalf("get target: %v", err)
	}
	if retired.Status != factStatusSuperseded {
		t.Fatalf("expected the target superseded after reopen, got %q", retired.Status)
	}
}

// TestBatchCardinalityOneConflictFailsBatch pins that a single-value conflict
// inside a batch fails the whole batch through the rollback path: neither the
// conflicting fact nor the additive earlier facts and episodes persist, and the
// identifier sequence is restored.
func TestBatchCardinalityOneConflictFailsBatch(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "batch conflict", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:batch-conflict", Type: "Thing", CanonicalName: "Batch Conflict"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	occupant, err := eng.AssertFact(ctx, FactInput{ID: "fact:batch-occupant", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "occupant", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert occupant: %v", err)
	}

	rawEng.mu.RLock()
	sequenceBefore := rawEng.sequence
	factsBefore := len(rawEng.facts)
	episodesBefore := len(rawEng.episodes)
	revisionsBefore := len(rawEng.factRevisions)
	rawEng.mu.RUnlock()

	_, err = eng.IngestBatch(ctx, BatchInput{
		Episodes: []EpisodeInput{{ID: "ep:batch-conflict", Kind: "note", Content: "rolled back", Source: SourceInput{Kind: "note"}}},
		Facts: []FactInput{
			{Predicate: "HAS_NOTE", SubjectID: entity.ID, ValueText: "additive before the conflict", SupportingEpisodeIDs: []string{episode.EpisodeID}},
			{ID: "fact:batch-conflict", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "conflict", Cardinality: factCardinalityOne, SupportingEpisodeIDs: []string{episode.EpisodeID}},
		},
	})
	requireFactConflict(t, err, []string{occupant.ID})

	if _, err := eng.GetEpisode(ctx, "ep:batch-conflict"); err == nil {
		t.Fatal("expected the batch episode to be rolled back")
	}
	if _, err := eng.GetFact(ctx, "fact:batch-conflict"); err == nil {
		t.Fatal("expected the conflicting batch fact to be rolled back")
	}
	rawEng.mu.RLock()
	defer rawEng.mu.RUnlock()
	if rawEng.sequence != sequenceBefore {
		t.Fatalf("expected the ID sequence to be restored, got %d want %d", rawEng.sequence, sequenceBefore)
	}
	if len(rawEng.facts) != factsBefore || len(rawEng.episodes) != episodesBefore {
		t.Fatalf("expected the batch to persist nothing, got facts %d want %d episodes %d want %d", len(rawEng.facts), factsBefore, len(rawEng.episodes), episodesBefore)
	}
	if len(rawEng.factRevisions) != revisionsBefore {
		t.Fatalf("expected no fact revision to survive the rollback, got %d want %d", len(rawEng.factRevisions), revisionsBefore)
	}
}
func TestCanceledContextCreatesNoRecordsOrSaves(t *testing.T) {
	store := &countingStore{}
	eng := newEngine(Config{}, store)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "canceled episode", Source: SourceInput{Kind: "note"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled ingest to fail with context.Canceled, got %v", err)
	}
	if _, err := eng.IngestBatch(ctx, BatchInput{Episodes: []EpisodeInput{{Kind: "note", Content: "canceled batch", Source: SourceInput{Kind: "note"}}}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled batch to fail with context.Canceled, got %v", err)
	}
	if _, err := eng.UpsertEntity(ctx, EntityInput{Type: "Thing", CanonicalName: "canceled"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled upsert to fail with context.Canceled, got %v", err)
	}
	if _, err := eng.AssertFact(ctx, FactInput{Predicate: "HAS_STATE", SubjectID: "entity:missing", SupportingEpisodeIDs: []string{"ep:missing"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled assert to fail with context.Canceled, got %v", err)
	}
	if _, err := eng.SupersedeFact(ctx, "fact:missing", FactInput{}, "canceled"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled supersede to fail with context.Canceled, got %v", err)
	}
	if _, err := eng.RetractFact(ctx, "fact:missing", "canceled"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled retract to fail with context.Canceled, got %v", err)
	}

	if store.saveCount != 0 {
		t.Fatalf("expected canceled mutations to skip the durable save, got %d saves", store.saveCount)
	}
	rawEng := eng
	rawEng.mu.RLock()
	defer rawEng.mu.RUnlock()
	if len(rawEng.sources) != 0 || len(rawEng.episodes) != 0 || len(rawEng.entities) != 0 || len(rawEng.facts) != 0 {
		t.Fatalf("expected no records, got sources=%d episodes=%d entities=%d facts=%d", len(rawEng.sources), len(rawEng.episodes), len(rawEng.entities), len(rawEng.facts))
	}
	if len(rawEng.factRevisions) != 0 || len(rawEng.entityRevisions) != 0 {
		t.Fatalf("expected no revisions, got fact=%d entity=%d", len(rawEng.factRevisions), len(rawEng.entityRevisions))
	}
	if rawEng.sequence != 0 {
		t.Fatalf("expected no ID sequence consumption, got %d", rawEng.sequence)
	}
}

func TestCanceledWhileWaitingForWriteLockCreatesNoRecords(t *testing.T) {
	store := &countingStore{}
	eng := newEngine(Config{}, store)
	rawEng := eng

	// Hold the write lock so the mutation below is queued behind it.
	rawEng.mu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	errs := make(chan error, 1)
	go func() {
		close(started)
		_, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "queued behind the lock", Source: SourceInput{Kind: "note"}})
		errs <- err
	}()
	<-started
	// The queued mutation waits on the lock rather than on cancellation, so give
	// it a moment to reach the lock before abandoning the request.
	time.Sleep(50 * time.Millisecond)
	cancel()
	rawEng.mu.Unlock()

	if err := <-errs; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected the queued mutation to report cancellation, got %v", err)
	}
	if store.saveCount != 0 {
		t.Fatalf("expected the abandoned mutation to skip the durable save, got %d saves", store.saveCount)
	}
	rawEng.mu.RLock()
	defer rawEng.mu.RUnlock()
	if len(rawEng.episodes) != 0 || len(rawEng.sources) != 0 {
		t.Fatalf("expected no records, got episodes=%d sources=%d", len(rawEng.episodes), len(rawEng.sources))
	}
}

// blockingSaveStore blocks inside Save so a test can cancel a mutation while its
// commit is in flight.
type blockingSaveStore struct {
	countingStore
	saveStarted chan struct{}
	release     chan struct{}
}

func (s *blockingSaveStore) Save(state persistedState) error {
	select {
	case s.saveStarted <- struct{}{}:
	default:
	}
	<-s.release
	return s.countingStore.Save(state)
}

func TestCommittedMutationIsNotReportedAsCanceled(t *testing.T) {
	store := &blockingSaveStore{saveStarted: make(chan struct{}, 1), release: make(chan struct{})}
	eng := newEngine(Config{}, store)
	ctx, cancel := context.WithCancel(context.Background())

	errs := make(chan error, 1)
	go func() {
		_, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "committed while canceled", Source: SourceInput{Kind: "note"}})
		errs <- err
	}()
	<-store.saveStarted
	if eng.mu.TryRLock() {
		eng.mu.RUnlock()
		t.Fatal("expected the engine lock to remain held while Save is running")
	}
	cancel()
	close(store.release)

	// The commit already happened when the context was canceled: reporting
	// cancellation would mislabel durable work as skipped.
	if err := <-errs; err != nil {
		t.Fatalf("expected the committed mutation to succeed, got %v", err)
	}
	if store.saveCount != 1 {
		t.Fatalf("expected exactly one durable save, got %d", store.saveCount)
	}
	if len(store.state.Episodes) != 1 {
		t.Fatalf("expected the committed episode to be persisted, got %#v", store.state.Episodes)
	}
}

// TestCanceledBeforeSaveBeginsRollsBackTheMutation covers the window between
// the mutation body finishing and the durable save starting. Nothing is durable
// in that window, so an abandoned request must roll back instead of committing:
// a mutation body that ran to completion is not itself a commit.
func TestCanceledBeforeSaveBeginsRollsBackTheMutation(t *testing.T) {
	store := &countingStore{}
	eng := newEngine(Config{}, store)
	ctx, cancel := context.WithCancel(context.Background())

	// Cancel inside the pre-save window: the mutation body has completed and
	// produced in-memory records, but no durable work has started.
	reached := make(chan struct{})
	release := make(chan struct{})
	previousHook := mutatePreSaveHook
	mutatePreSaveHook = func() {
		close(reached)
		<-release
	}
	t.Cleanup(func() { mutatePreSaveHook = previousHook })

	errs := make(chan error, 1)
	go func() {
		_, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "canceled before the save", Source: SourceInput{Kind: "note"}})
		errs <- err
	}()

	<-reached
	cancel()
	close(release)

	if err := <-errs; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected the pre-save cancellation to be reported, got %v", err)
	}
	if store.saveCount != 0 {
		t.Fatalf("expected the abandoned mutation to skip the durable save, got %d saves", store.saveCount)
	}

	rawEng := eng
	rawEng.mu.RLock()
	defer rawEng.mu.RUnlock()
	if len(rawEng.episodes) != 0 || len(rawEng.sources) != 0 {
		t.Fatalf("expected the rolled-back mutation to leave no records, got episodes=%d sources=%d", len(rawEng.episodes), len(rawEng.sources))
	}
	if rawEng.sequence != 0 {
		t.Fatalf("expected the rolled-back mutation to leave no ID sequence consumption, got %d", rawEng.sequence)
	}
}

func TestFactSupportRejectsCrossSpaceEpisodeSource(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	now := time.Now().UTC()
	rawEng.sources["src:legacy"] = Source{ID: "src:legacy", SpaceID: "a", Kind: "note", ExternalRef: "legacy", CreatedAt: now}
	rawEng.episodes["ep:bad"] = Episode{ID: "ep:bad", SpaceID: "b", Kind: "note", Content: "bad support", SourceID: "src:legacy", IngestedAt: now}
	rawEng.entities["entity:bad"] = Entity{ID: "entity:bad", SpaceID: "b", Type: "Thing", CanonicalName: "bad", CreatedAt: now, UpdatedAt: now}
	rawEng.facts["fact:bad"] = Fact{ID: "fact:bad", SpaceID: "b", Predicate: "HAS_STATE", SubjectID: "entity:bad", ValueText: "bad support", Status: factStatusActive, CreatedAt: now, UpdatedAt: now, SupportingEpisodeIDs: []string{"ep:bad"}}

	result, err := eng.Search(ctx, SearchRequest{
		Meta:      QueryMeta{SpaceID: "b"},
		QueryText: "bad support",
		Types:     []string{"fact"},
		Include:   Include{Provenance: true, SupportingEpisodes: true},
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(result.Hits) != 1 {
		t.Fatalf("expected fact hit, got %#v", result.Hits)
	}
	if len(result.Included.Episodes) != 0 || len(result.Included.Sources) != 0 {
		t.Fatalf("expected malformed support excluded, got episodes=%#v sources=%#v", result.Included.Episodes, result.Included.Sources)
	}
}

func TestLegacySourceIDIsReusedWhenSpaceMatches(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	rawEng.sources["src:note:same"] = Source{ID: "src:note:same", SpaceID: "default", Kind: "note", ExternalRef: "same", CreatedAt: time.Now().UTC()}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "same", Source: SourceInput{Kind: "note", ExternalRef: "same"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	if episode.SourceID != "src:note:same" {
		t.Fatalf("expected legacy source id reuse, got %q", episode.SourceID)
	}
}

func TestDistinctSourceRefsCreateDistinctSources(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	first, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "slashed", Source: SourceInput{Kind: "note", ExternalRef: "a/b"}})
	if err != nil {
		t.Fatalf("ingest slashed source: %v", err)
	}
	second, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "dashed", Source: SourceInput{Kind: "note", ExternalRef: "a-b"}})
	if err != nil {
		t.Fatalf("ingest dashed source: %v", err)
	}
	if first.SourceID != normalizeSourceID("default", "note", "a/b") {
		t.Fatalf("unexpected exact source id %q", first.SourceID)
	}
	if second.SourceID != normalizeSourceID("default", "note", "a-b") {
		t.Fatalf("unexpected exact source id %q", second.SourceID)
	}
	if first.SourceID == second.SourceID {
		t.Fatalf("expected distinct source ids for a/b and a-b, got %q", first.SourceID)
	}
	if first.EpisodeID == second.EpisodeID {
		t.Fatalf("expected distinct episode ids, got %q", first.EpisodeID)
	}
}

func TestExactEntityStableKeysCreateDistinctEntities(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	keys := []string{"a/b", "a-b", "Key", "key"}
	ids := make([]string, 0, len(keys))
	for _, key := range keys {
		entity, err := eng.UpsertEntity(ctx, EntityInput{
			Namespace:     "default",
			Type:          "Thing",
			CanonicalName: "ignored",
			StableKey:     key,
		})
		if err != nil {
			t.Fatalf("upsert stable key %q: %v", key, err)
		}
		ids = append(ids, entity.ID)
		if entity.ID != EntityID("default", "Thing", key) {
			t.Fatalf("expected exact entity id for %q, got %q", key, entity.ID)
		}
	}
	for i := 0; i < len(ids); i++ {
		for j := i + 1; j < len(ids); j++ {
			if ids[i] == ids[j] {
				t.Fatalf("expected distinct entity ids for %q and %q, both %q", keys[i], keys[j], ids[i])
			}
		}
	}
}

func TestLegacyEntityIDReusedWhenIdentityMatches(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	now := time.Now().UTC()
	legacyID := legacyEntityID("default", "Project", "Legacy")
	rawEng.entities[legacyID] = Entity{
		ID:            legacyID,
		SpaceID:       "default",
		Namespace:     "default",
		Type:          "Project",
		CanonicalName: "Legacy",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	got, err := eng.UpsertEntity(ctx, EntityInput{
		Namespace:     "default",
		Type:          "Project",
		CanonicalName: "Legacy",
	})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	if got.ID != legacyID {
		t.Fatalf("expected legacy entity id reuse %q, got %q", legacyID, got.ID)
	}
	if got.ID == EntityID("default", "Project", "Legacy") {
		t.Fatalf("expected legacy id %q to differ from exact id", got.ID)
	}
	if got.CanonicalName != "Legacy" {
		t.Fatalf("expected legacy canonical name, got %q", got.CanonicalName)
	}
}

func TestDerivedEntityIDCollisionRejectsDifferentCanonicalName(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	now := time.Now().UTC()
	id := EntityID("default", "Thing", "a/b")
	rawEng.entities[id] = Entity{
		ID:            id,
		SpaceID:       "default",
		Namespace:     "default",
		Type:          "Thing",
		CanonicalName: "Stored Name",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	_, err = eng.UpsertEntity(ctx, EntityInput{
		Namespace:     "default",
		Type:          "Thing",
		CanonicalName: "a/b",
	})
	if err == nil || !strings.Contains(err.Error(), "different identity") {
		t.Fatalf("expected different identity rejection, got %v", err)
	}
	got, err := eng.GetEntity(ctx, id)
	if err != nil {
		t.Fatalf("get entity: %v", err)
	}
	if got.CanonicalName != "Stored Name" {
		t.Fatalf("expected stored entity unchanged, got %q", got.CanonicalName)
	}
}

func TestDerivedSourceIDCollisionRejectsDifferentIdentity(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	now := time.Now().UTC()
	id := normalizeSourceID("default", "note", "same")
	rawEng.sources[id] = Source{
		ID:          id,
		SpaceID:     "default",
		Kind:        "note",
		ExternalRef: "DIFFERENT",
		CreatedAt:   now,
	}
	_, err = eng.IngestEpisode(ctx, EpisodeInput{
		Kind:    "note",
		Content: "content",
		Source:  SourceInput{Kind: "note", ExternalRef: "same"},
	})
	if err == nil || !strings.Contains(err.Error(), "different identity") {
		t.Fatalf("expected source identity rejection, got %v", err)
	}
	got, err := eng.GetSource(ctx, id)
	if err != nil {
		t.Fatalf("get source: %v", err)
	}
	if got.ExternalRef != "DIFFERENT" {
		t.Fatalf("expected stored source unchanged, got %q", got.ExternalRef)
	}
}

func TestEpisodeSourceKindFilterMissingSourceFailsClosed(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	now := time.Now().UTC()
	episode := Episode{ID: "ep:missing-source", SpaceID: "default", Kind: "note", Content: "missing source", SourceID: "src:missing", IngestedAt: now}
	rawEng.episodes[episode.ID] = episode
	sr, err := eng.Search(ctx, SearchRequest{QueryText: "missing", Scope: ScopeFilter{SourceKinds: []string{"note"}}})
	if err != nil {
		t.Fatalf("search missing source: %v", err)
	}
	if len(sr.Hits) != 0 {
		t.Fatal("expected missing source to fail closed")
	}
}

func TestNestedMetadataIsDeepCopied(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "metadata", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	metadata := map[string]any{"nested": map[string]any{"k": "v"}}
	entity, err := eng.UpsertEntity(ctx, EntityInput{Type: "Thing", CanonicalName: "metadata", Metadata: metadata})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	fact, err := eng.AssertFact(ctx, FactInput{Predicate: "HAS_META", SubjectID: entity.ID, ValueText: "metadata", SupportingEpisodeIDs: []string{episode.EpisodeID}, Metadata: metadata})
	if err != nil {
		t.Fatalf("assert fact: %v", err)
	}
	metadata["nested"].(map[string]any)["k"] = "mutated input"
	gotFact, err := eng.GetFact(ctx, fact.ID)
	if err != nil {
		t.Fatalf("get fact: %v", err)
	}
	gotFact.Metadata["nested"].(map[string]any)["k"] = "mutated output"
	gotFactAgain, err := eng.GetFact(ctx, fact.ID)
	if err != nil {
		t.Fatalf("get fact again: %v", err)
	}
	if gotFactAgain.Metadata["nested"].(map[string]any)["k"] != "v" {
		t.Fatalf("expected fact metadata deep copy, got %#v", gotFactAgain.Metadata)
	}
	gotEntity, err := eng.GetEntity(ctx, entity.ID)
	if err != nil {
		t.Fatalf("get entity: %v", err)
	}
	if gotEntity.Metadata["nested"].(map[string]any)["k"] != "v" {
		t.Fatalf("expected entity metadata deep copy, got %#v", gotEntity.Metadata)
	}
}

func TestSupersedeFactPersistsOnce(t *testing.T) {
	ctx := context.Background()
	store := &countingStore{}
	eng := newEngine(Config{}, store)

	episode, err := eng.IngestEpisode(ctx, EpisodeInput{
		SpaceID: "default",
		Kind:    "note",
		Content: "Ownership moved from A to B.",
		Source:  SourceInput{Kind: "note"},
	})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	task, err := eng.UpsertEntity(ctx, EntityInput{
		SpaceID:       "default",
		Type:          "Task",
		CanonicalName: "api-spec-finalization",
	})
	if err != nil {
		t.Fatalf("upsert task: %v", err)
	}
	ownerA, err := eng.UpsertEntity(ctx, EntityInput{
		SpaceID:       "default",
		Type:          "Person",
		CanonicalName: "A",
	})
	if err != nil {
		t.Fatalf("upsert owner A: %v", err)
	}
	ownerB, err := eng.UpsertEntity(ctx, EntityInput{
		SpaceID:       "default",
		Type:          "Person",
		CanonicalName: "B",
	})
	if err != nil {
		t.Fatalf("upsert owner B: %v", err)
	}
	oldFact, err := eng.AssertFact(ctx, FactInput{
		SpaceID:              "default",
		Predicate:            "OWNED_BY",
		SubjectID:            task.ID,
		ObjectID:             ownerA.ID,
		SupportingEpisodeIDs: []string{episode.EpisodeID},
	})
	if err != nil {
		t.Fatalf("assert fact: %v", err)
	}

	before := store.saveCount
	if _, err := eng.SupersedeFact(ctx, oldFact.ID, FactInput{
		SpaceID:              "default",
		Predicate:            "OWNED_BY",
		SubjectID:            task.ID,
		ObjectID:             ownerB.ID,
		SupportingEpisodeIDs: []string{episode.EpisodeID},
		ValidFrom:            time.Now().UTC(),
	}, "owner changed"); err != nil {
		t.Fatalf("supersede fact: %v", err)
	}
	if got := store.saveCount - before; got != 1 {
		t.Fatalf("expected exactly one durable save during supersede, got %d", got)
	}
}

type closeFailureStore struct {
	saveErr  error
	closeErr error
	closed   bool
}

func (s *closeFailureStore) Load() (*persistedState, error) {
	return &persistedState{Version: 1}, nil
}

func (s *closeFailureStore) Save(persistedState) error {
	return s.saveErr
}

func (s *closeFailureStore) Close() error {
	s.closed = true
	return s.closeErr
}

func TestEngineCloseReleasesStoreAfterSaveFailure(t *testing.T) {
	saveErr := errors.New("save failed")
	store := &closeFailureStore{saveErr: saveErr}
	eng := newEngine(Config{DatabasePath: "test.ltdb"}, store)

	err := eng.Close(context.Background())
	if !errors.Is(err, saveErr) {
		t.Fatalf("expected the save failure to be reported, got %v", err)
	}
	if !store.closed {
		t.Fatal("expected the store to be closed even when saving fails")
	}
}

func TestEngineCloseJoinsStoreCloseError(t *testing.T) {
	saveErr := errors.New("save failed")
	closeErr := errors.New("close failed")
	store := &closeFailureStore{saveErr: saveErr, closeErr: closeErr}
	eng := newEngine(Config{DatabasePath: "test.ltdb"}, store)

	err := eng.Close(context.Background())
	if !errors.Is(err, saveErr) || !errors.Is(err, closeErr) {
		t.Fatalf("expected both failures to be reported, got %v", err)
	}
	if !store.closed {
		t.Fatal("expected the store close to be attempted")
	}
}

// neighborhoodFixture builds a small two-space graph: an entity, a fact, and
// one episode per space.
func neighborhoodFixture(t *testing.T, eng Engine) (factID, episodeID string) {
	t.Helper()
	ctx := context.Background()
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-graph", Kind: "note", Content: "graph fixture", Source: SourceInput{Kind: "note", ExternalRef: "graph"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:graph", Type: "Thing", CanonicalName: "Graph"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	fact, err := eng.AssertFact(ctx, FactInput{ID: "fact:graph", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "graph", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert fact: %v", err)
	}
	return fact.ID, episode.EpisodeID
}

func assertNoDanglingEdges(t *testing.T, resp *NeighborhoodResponse) {
	t.Helper()
	present := make(map[string]struct{}, len(resp.Nodes))
	for _, node := range resp.Nodes {
		present[node.ID] = struct{}{}
	}
	for _, edge := range resp.Edges {
		if _, ok := present[edge.FromID]; !ok {
			t.Fatalf("edge %s from %s has no node in response: %#v", edge.ID, edge.FromID, resp.Nodes)
		}
		if _, ok := present[edge.ToID]; !ok {
			t.Fatalf("edge %s to %s has no node in response: %#v", edge.ID, edge.ToID, resp.Nodes)
		}
	}
}

func TestNeighborhoodMaxNodesKeepsEdgesWithinReturnedNodes(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	factID, _ := neighborhoodFixture(t, eng)

	for _, maxNodes := range []int{1, 2, 3} {
		resp, err := eng.Neighborhood(ctx, NeighborhoodRequest{AnchorIDs: []string{factID}, MaxHops: 2, MaxNodes: maxNodes})
		if err != nil {
			t.Fatalf("neighborhood max_nodes=%d: %v", maxNodes, err)
		}
		if len(resp.Nodes) > maxNodes {
			t.Fatalf("max_nodes=%d returned %d nodes: %#v", maxNodes, len(resp.Nodes), resp.Nodes)
		}
		assertNoDanglingEdges(t, resp)
		if !resp.Truncated {
			t.Fatalf("max_nodes=%d should report truncation: %#v", maxNodes, resp)
		}
	}
}

func TestNeighborhoodMaxNodesKeepsAnchor(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	factID, _ := neighborhoodFixture(t, eng)

	resp, err := eng.Neighborhood(ctx, NeighborhoodRequest{AnchorIDs: []string{factID}, MaxHops: 2, MaxNodes: 1})
	if err != nil {
		t.Fatalf("neighborhood: %v", err)
	}
	if len(resp.Nodes) != 1 || resp.Nodes[0].ID != factID {
		t.Fatalf("max_nodes=1 should keep the anchor only, got %#v", resp.Nodes)
	}
	if len(resp.Edges) != 0 {
		t.Fatalf("max_nodes=1 should drop edges whose endpoints are gone, got %#v", resp.Edges)
	}
}

func TestNeighborhoodExcludesFilteredSupportWithoutPhantomNodes(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	permitted, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-permitted", Kind: "note", Content: "permitted support", Source: SourceInput{Kind: "note", ExternalRef: "permitted"}})
	if err != nil {
		t.Fatalf("ingest permitted: %v", err)
	}
	excluded, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-excluded", Kind: "chat", Content: "excluded support", Source: SourceInput{Kind: "chat", ExternalRef: "excluded"}})
	if err != nil {
		t.Fatalf("ingest excluded: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:multi", Type: "Thing", CanonicalName: "Multi"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	fact, err := eng.AssertFact(ctx, FactInput{ID: "fact:multi", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "multi", SupportingEpisodeIDs: []string{permitted.EpisodeID, excluded.EpisodeID}})
	if err != nil {
		t.Fatalf("assert fact: %v", err)
	}

	resp, err := eng.Neighborhood(ctx, NeighborhoodRequest{
		AnchorIDs: []string{fact.ID},
		MaxHops:   2,
		Scope:     ScopeFilter{SourceKinds: []string{"note"}},
	})
	if err != nil {
		t.Fatalf("neighborhood: %v", err)
	}
	for _, node := range resp.Nodes {
		if node.ID == excluded.EpisodeID {
			t.Fatalf("excluded support node leaked into neighborhood: %#v", resp.Nodes)
		}
		if node.ID == "" {
			t.Fatalf("neighborhood materialized an empty phantom node: %#v", resp.Nodes)
		}
	}
	assertNoDanglingEdges(t, resp)
}

func TestAssertFactRejectsWhitespacePaddedSupportingEpisodeID(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	// The padded episode id is stored verbatim, so a fact that references the
	// padded spelling used to validate against it and then store the trimmed id,
	// silently retargeting support to a different episode.
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{ID: " ep-padded ", Kind: "note", Content: "padded", Source: SourceInput{Kind: "note", ExternalRef: "padded"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:padded", Type: "Thing", CanonicalName: "Padded"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}

	_, err = eng.AssertFact(ctx, FactInput{ID: "fact:padded", Predicate: "HAS_STATE", SubjectID: entity.ID, SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err == nil {
		t.Fatal("expected padded supporting episode id to be rejected")
	}
	var yeoulErr *Error
	if !errors.As(err, &yeoulErr) || yeoulErr.Code != ErrInputInvalid {
		t.Fatalf("expected YEOUL_INPUT_INVALID, got %v", err)
	}
}

func TestAssertFactRejectsWhitespaceOnlySupportingEpisodeID(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	// A whitespace-only episode id can be ingested verbatim; referencing it used
	// to validate and then store an empty support list.
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "   ", Kind: "note", Content: "blank", Source: SourceInput{Kind: "note", ExternalRef: "blank"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:blank", Type: "Thing", CanonicalName: "Blank"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}

	_, err = eng.AssertFact(ctx, FactInput{ID: "fact:blank", Predicate: "HAS_STATE", SubjectID: entity.ID, SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err == nil {
		t.Fatal("expected whitespace-only supporting episode id to be rejected")
	}
	var yeoulErr *Error
	if !errors.As(err, &yeoulErr) || yeoulErr.Code != ErrInputInvalid {
		t.Fatalf("expected YEOUL_INPUT_INVALID, got %v", err)
	}
}

func TestAssertFactRejectsSupportingEpisodeIDThatRedirectsAcrossSpaces(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	// Space A owns the trimmed id; space B owns a padded variant. A fact in B
	// referencing the padded id must not validate and then store the trimmed id,
	// which would point support at space A's episode.
	if _, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep", SpaceID: "space-a", Kind: "note", Content: "trimmed", Source: SourceInput{Kind: "note", ExternalRef: "a"}}); err != nil {
		t.Fatalf("ingest space-a episode: %v", err)
	}
	padded, err := eng.IngestEpisode(ctx, EpisodeInput{ID: " ep ", SpaceID: "space-b", Kind: "note", Content: "padded", Source: SourceInput{Kind: "note", ExternalRef: "b"}})
	if err != nil {
		t.Fatalf("ingest space-b episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:space-b", SpaceID: "space-b", Type: "Thing", CanonicalName: "Space B"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}

	_, err = eng.AssertFact(ctx, FactInput{ID: "fact:space-b", SpaceID: "space-b", Predicate: "HAS_STATE", SubjectID: entity.ID, SupportingEpisodeIDs: []string{padded.EpisodeID}})
	if err == nil {
		t.Fatal("expected cross-space redirecting support id to be rejected")
	}
	var yeoulErr *Error
	if !errors.As(err, &yeoulErr) || yeoulErr.Code != ErrInputInvalid {
		t.Fatalf("expected YEOUL_INPUT_INVALID, got %v", err)
	}
}

func TestProvenanceSkipsSupportingEpisodeFromAnotherSpace(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep:prov", Kind: "note", Content: "prov", Source: SourceInput{Kind: "note", ExternalRef: "prov"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:prov", Type: "Thing", CanonicalName: "Prov"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	fact, err := eng.AssertFact(ctx, FactInput{ID: "fact:prov", Predicate: "HAS_STATE", SubjectID: entity.ID, SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert fact: %v", err)
	}

	// Simulate a legacy cross-space reference that bypassed ingress validation.
	rawEng := eng.(*engine)
	rawEng.mu.Lock()
	stored := rawEng.facts[fact.ID]
	stored.SupportingEpisodeIDs = []string{episode.EpisodeID}
	rawEng.facts[fact.ID] = stored
	foreign := rawEng.episodes[episode.EpisodeID]
	foreign.SpaceID = "other"
	rawEng.episodes[episode.EpisodeID] = foreign
	rawEng.mu.Unlock()

	prov, err := eng.Provenance(ctx, ProvenanceRequest{Kind: "fact", ID: fact.ID, MaxDepth: 2})
	if err != nil {
		t.Fatalf("provenance: %v", err)
	}
	if provenanceHasNode(prov.Nodes, episode.EpisodeID) {
		t.Fatalf("expected cross-space supporting episode to be excluded, got %#v", prov.Nodes)
	}
}

func TestTimelineRetractionKeepsEarlierSupersession(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-lifecycle", Kind: "note", Content: "lifecycle", Source: SourceInput{Kind: "note", ExternalRef: "lifecycle"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:lifecycle", Type: "Thing", CanonicalName: "Lifecycle"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	factA, err := eng.AssertFact(ctx, FactInput{ID: "fact:a", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "a", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert a: %v", err)
	}
	if _, err := eng.SupersedeFact(ctx, factA.ID, FactInput{ID: "fact:b", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "b", SupportingEpisodeIDs: []string{episode.EpisodeID}}, "replaced"); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	if _, err := eng.RetractFact(ctx, factA.ID, "reverted"); err != nil {
		t.Fatalf("retract: %v", err)
	}

	timeline, err := eng.Timeline(ctx, TimelineRequest{AnchorIDs: []string{entity.ID}})
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	if !timelineHasEvent(timeline.Events, "evt:"+factA.ID+":created") {
		t.Fatalf("expected fact creation event, got %#v", timeline.Events)
	}
	if !timelineHasEvent(timeline.Events, "evt:"+factA.ID+":superseded") {
		t.Fatalf("expected supersession to survive later retraction, got %#v", timeline.Events)
	}
	if !timelineHasEvent(timeline.Events, "evt:"+factA.ID+":retracted") {
		t.Fatalf("expected retraction event, got %#v", timeline.Events)
	}

	// The as_of prefix must still expose the supersession before the retraction.
	var supersededAt, retractedAt time.Time
	for _, event := range timeline.Events {
		switch event.EventID {
		case "evt:" + factA.ID + ":superseded":
			supersededAt = event.Timestamp
		case "evt:" + factA.ID + ":retracted":
			retractedAt = event.Timestamp
		}
	}
	if supersededAt.IsZero() || retractedAt.IsZero() || supersededAt.After(retractedAt) {
		t.Fatalf("expected supersession before retraction, got superseded=%s retracted=%s", supersededAt, retractedAt)
	}
	asOf := supersededAt
	prefix, err := eng.Timeline(ctx, TimelineRequest{AnchorIDs: []string{entity.ID}, Temporal: TemporalFilter{AsOf: &asOf}})
	if err != nil {
		t.Fatalf("timeline as_of: %v", err)
	}
	if !timelineHasEvent(prefix.Events, "evt:"+factA.ID+":superseded") || timelineHasEvent(prefix.Events, "evt:"+factA.ID+":retracted") {
		t.Fatalf("expected as_of prefix to keep supersession and drop retraction, got %#v", prefix.Events)
	}
}

// TestTimelineRetractionOrderingSurvivesOneInstant pins the retraction's
// ordering when the clock cannot separate the transitions. A coarse platform
// clock (Windows advances roughly every 15ms) reports one instant for a
// supersession and the retraction that follows it, and the timeline expresses
// the historical cut as a time. If the two transitions share the instant, an
// as_of prefix taken at the supersession still exposes the retraction, so the
// retraction has to be stamped strictly after the transition it follows.
func TestTimelineRetractionOrderingSurvivesOneInstant(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	// One instant for every clock read: no transition can be separated by the
	// clock alone, which is what a coarse Windows clock reports.
	frozen := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	eng.(*engine).now = func() time.Time { return frozen }

	episode, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-one-instant", Kind: "note", Content: "one instant", Source: SourceInput{Kind: "note", ExternalRef: "one-instant"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:one-instant", Type: "Thing", CanonicalName: "One Instant"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	factA, err := eng.AssertFact(ctx, FactInput{ID: "fact:one-instant", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "a", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert a: %v", err)
	}
	if _, err := eng.SupersedeFact(ctx, factA.ID, FactInput{ID: "fact:one-instant-b", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "b", SupportingEpisodeIDs: []string{episode.EpisodeID}}, "replaced"); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	if _, err := eng.RetractFact(ctx, factA.ID, "reverted"); err != nil {
		t.Fatalf("retract: %v", err)
	}

	timeline, err := eng.Timeline(ctx, TimelineRequest{AnchorIDs: []string{entity.ID}})
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	var supersededAt, retractedAt time.Time
	for _, event := range timeline.Events {
		switch event.EventID {
		case "evt:" + factA.ID + ":superseded":
			supersededAt = event.Timestamp
		case "evt:" + factA.ID + ":retracted":
			retractedAt = event.Timestamp
		}
	}
	if supersededAt.IsZero() || retractedAt.IsZero() {
		t.Fatalf("expected both lifecycle events, got %#v", timeline.Events)
	}
	if !retractedAt.After(supersededAt) {
		t.Fatalf("expected the retraction after the supersession even on one instant, got superseded=%s retracted=%s", supersededAt, retractedAt)
	}

	// The same cut as the Windows failure: the prefix taken at the supersession
	// keeps the supersession and drops the retraction that came after it.
	asOf := supersededAt
	prefix, err := eng.Timeline(ctx, TimelineRequest{AnchorIDs: []string{entity.ID}, Temporal: TemporalFilter{AsOf: &asOf}})
	if err != nil {
		t.Fatalf("timeline as_of: %v", err)
	}
	if !timelineHasEvent(prefix.Events, "evt:"+factA.ID+":superseded") || timelineHasEvent(prefix.Events, "evt:"+factA.ID+":retracted") {
		t.Fatalf("expected as_of prefix to keep supersession and drop retraction, got %#v", prefix.Events)
	}
}

// TestSupersessionOrderingSurvivesOneInstant pins the supersession's ordering
// when the clock cannot separate the transitions. A coarse platform clock
// (Windows advances roughly every 15ms) reports one instant for the assert of
// fact A and the supersession that retires it, and the historical cut is
// expressed as a time. If the successor is created at the same instant as the
// fact it retires, a cut taken at the retired fact's own last pre-transition
// stamp still includes the retirement, so the fact comes back superseded and
// the successor is visible beside it. The successor's creation is therefore
// carried strictly past the instant the retired fact's state became current.
func TestSupersessionOrderingSurvivesOneInstant(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	// One instant for every clock read: no transition can be separated by the
	// clock alone, which is what a coarse Windows clock reports.
	frozen := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	eng.(*engine).now = func() time.Time { return frozen }

	episode, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-supersede-instant", Kind: "note", Content: "one instant", Source: SourceInput{Kind: "note", ExternalRef: "supersede-instant"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:supersede-instant", Type: "Thing", CanonicalName: "Supersede Instant"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	oldFact, err := eng.AssertFact(ctx, FactInput{ID: "fact:supersede-old", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "old", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert old fact: %v", err)
	}
	if _, err := eng.SupersedeFact(ctx, oldFact.ID, FactInput{ID: "fact:supersede-new", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "new", SupportingEpisodeIDs: []string{episode.EpisodeID}}, "replaced"); err != nil {
		t.Fatalf("supersede: %v", err)
	}

	// The cut at the retired fact's own pre-transition stamp must still return it
	// active and alone: the successor is stamped strictly later, so it is excluded
	// even though the clock read the same instant for both transitions.
	cut := oldFact.CreatedAt
	historical, err := eng.LookupFacts(ctx, FactLookupRequest{
		SubjectIDs: []string{entity.ID},
		Temporal:   TemporalFilter{AsOf: &cut, IncludeInactive: true},
	})
	if err != nil {
		t.Fatalf("historical lookup: %v", err)
	}
	if len(historical.Facts) != 1 {
		t.Fatalf("expected exactly one fact before the supersession, got %#v", historical.Facts)
	}
	if historical.Facts[0].ID != oldFact.ID {
		t.Fatalf("expected the pre-supersede fact %q, got %#v", oldFact.ID, historical.Facts)
	}
	if historical.Facts[0].Status != factStatusActive {
		t.Fatalf("expected the pre-supersede fact to be active, got status %q", historical.Facts[0].Status)
	}
}

// TestExplicitSupersedeOrderingSurvivesOneInstant pins the ordered-transition
// invariant for an explicit supersession. The retirement is stamped strictly
// after the instant the retired fact's previous state became current, so a cut
// taken at that earlier stamp still returns it active and alone even when a
// coarse clock reads one instant for both transitions; the transition instant
// itself returns the replacement.
func TestExplicitSupersedeOrderingSurvivesOneInstant(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	// One instant for every clock read: no transition can be separated by the
	// clock alone, which is what a coarse Windows clock reports.
	frozen := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	eng.(*engine).now = func() time.Time { return frozen }

	episode, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-explicit-instant", Kind: "note", Content: "one instant", Source: SourceInput{Kind: "note", ExternalRef: "explicit-instant"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:explicit-instant", Type: "Thing", CanonicalName: "Explicit Instant"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	oldFact, err := eng.AssertFact(ctx, FactInput{ID: "fact:explicit-instant-old", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "old", SupportingEpisodeIDs: []string{episode.EpisodeID}})
	if err != nil {
		t.Fatalf("assert old fact: %v", err)
	}
	result, err := eng.SupersedeFact(ctx, oldFact.ID, FactInput{ID: "fact:explicit-instant-new", Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: "new", SupportingEpisodeIDs: []string{episode.EpisodeID}}, "one instant")
	if err != nil {
		t.Fatalf("supersede fact: %v", err)
	}

	// The cut at the retired fact's own pre-transition stamp must still return it
	// active and alone: the successor is stamped strictly later, so it is excluded
	// even though the clock read the same instant for both transitions.
	cut := oldFact.CreatedAt
	historical, err := eng.LookupFacts(ctx, FactLookupRequest{SubjectIDs: []string{entity.ID}, Temporal: TemporalFilter{AsOf: &cut, IncludeInactive: true}})
	if err != nil {
		t.Fatalf("historical lookup: %v", err)
	}
	if len(historical.Facts) != 1 {
		t.Fatalf("expected exactly one fact before the supersession, got %#v", historical.Facts)
	}
	if historical.Facts[0].ID != oldFact.ID {
		t.Fatalf("expected the pre-supersede fact %q, got %#v", oldFact.ID, historical.Facts)
	}
	if historical.Facts[0].Status != factStatusActive {
		t.Fatalf("expected the pre-supersede fact to be active, got status %q", historical.Facts[0].Status)
	}

	transition := result.NewFactID
	fact, err := eng.GetFact(ctx, transition)
	if err != nil {
		t.Fatalf("get replacement: %v", err)
	}
	atTransition := fact.CreatedAt
	current, err := eng.LookupFacts(ctx, FactLookupRequest{SubjectIDs: []string{entity.ID}, Temporal: TemporalFilter{AsOf: &atTransition}})
	if err != nil {
		t.Fatalf("transition lookup: %v", err)
	}
	if len(current.Facts) != 1 || current.Facts[0].ID != result.NewFactID {
		t.Fatalf("expected only the replacement at the transition instant, got %#v", current.Facts)
	}
}
func TestTimelineOrdersEventsSharingOneInstantByRecord(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	// Every event of this transaction shares one instant, as a coarse platform
	// clock reports.
	frozen := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	eng.(*engine).now = func() time.Time { return frozen }

	episode, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-tie", Kind: "note", Content: "tie", Source: SourceInput{Kind: "note", ExternalRef: "tie"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "entity:tie", Type: "Thing", CanonicalName: "Tie"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	for _, id := range []string{"fact:tie:a", "fact:tie:b", "fact:tie:c"} {
		if _, err := eng.AssertFact(ctx, FactInput{ID: id, Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: id, SupportingEpisodeIDs: []string{episode.EpisodeID}}); err != nil {
			t.Fatalf("assert %s: %v", id, err)
		}
	}

	request := TimelineRequest{AnchorIDs: []string{entity.ID}}
	first, err := eng.Timeline(ctx, request)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	// Rebuild the engine over the same records to prove the order is derived
	// from the records and not from the map iteration of one process.
	second, err := eng.Timeline(ctx, request)
	if err != nil {
		t.Fatalf("timeline again: %v", err)
	}
	if len(first.Events) != len(second.Events) {
		t.Fatalf("timeline length changed between builds: %d then %d", len(first.Events), len(second.Events))
	}
	for i := range first.Events {
		if first.Events[i].EventID != second.Events[i].EventID {
			t.Fatalf("timeline order is not deterministic at %d: %s then %s", i, first.Events[i].EventID, second.Events[i].EventID)
		}
	}
	// The anchored facts were all recorded at one instant, so they are ordered
	// by record ID: a, then b, then c. The episode is not anchored to the
	// entity, so only the fact events are in scope.
	recordIDs := make([]string, 0, len(first.Events))
	for _, event := range first.Events {
		recordIDs = append(recordIDs, event.RecordID)
	}
	want := []string{"fact:tie:a", "fact:tie:b", "fact:tie:c"}
	if len(recordIDs) != len(want) {
		t.Fatalf("expected one event per record, got %#v", recordIDs)
	}
	for i := range want {
		if recordIDs[i] != want[i] {
			t.Fatalf("expected records ordered by id %#v, got %#v", want, recordIDs)
		}
	}
}

// lifecycleRevisionAllocationBudget bounds the bytes a timeline over a fact
// revision log may allocate per known revision. A single indexed pass copies
// each revision once (one FactRevision) and derives a couple of small events,
// so this ceiling is generous. A per-fact rescan instead allocates a revision
// capacity slice for every fact, exceeding this budget by orders of magnitude.
const lifecycleRevisionAllocationBudget = 16 * int(unsafe.Sizeof(FactRevision{}))

// TestTimelineLifecycleDerivationStaysLinearInRevisions proves timeline
// construction consumes the prebuilt revision index instead of rescanning the
// whole revision log for every fact. The regression it guards against is
// quadratic: it allocates a revision-capacity slice per fact, so the measured
// allocation grows with facts x revisions rather than with revisions.
func TestTimelineLifecycleDerivationStaysLinearInRevisions(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	rawEng := eng.(*engine)
	now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	rawEng.now = func() time.Time {
		now = now.Add(time.Second)
		return now
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "lifecycle scale", Source: SourceInput{Kind: "note"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{Type: "Thing", CanonicalName: "lifecycle scale"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}

	const factCount = 1000
	firstFactID := ""
	for i := 0; i < factCount; i++ {
		fact, err := eng.AssertFact(ctx, FactInput{Predicate: "HAS_STATE", SubjectID: entity.ID, ValueText: fmt.Sprintf("value-%d", i), SupportingEpisodeIDs: []string{episode.EpisodeID}})
		if err != nil {
			t.Fatalf("assert fact %d: %v", i, err)
		}
		if i == 0 {
			firstFactID = fact.ID
		}
		if _, err := eng.RetractFact(ctx, fact.ID, "scale harness"); err != nil {
			t.Fatalf("retract fact %d: %v", i, err)
		}
	}
	revisionCount := len(rawEng.factRevisions)
	if revisionCount < 2*factCount {
		t.Fatalf("expected assert and retract revisions for %d facts, got %d revisions", factCount, revisionCount)
	}

	// Warm once so one-time allocations stay out of the measured call.
	if _, err := eng.Timeline(ctx, TimelineRequest{}); err != nil {
		t.Fatalf("warm timeline: %v", err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	timeline, err := eng.Timeline(ctx, TimelineRequest{})
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	runtime.ReadMemStats(&after)

	// The derivation must have actually run, otherwise the budget below is
	// vacuous: every fact contributes a creation event and a retraction event
	// on top of the single episode event.
	if len(timeline.Events) != 2*factCount+1 {
		t.Fatalf("expected a created and a retracted event for each of %d facts, got %d events", factCount, len(timeline.Events))
	}
	if !timelineHasEvent(timeline.Events, "evt:"+firstFactID+":retracted") {
		t.Fatalf("expected retraction event for %s, got %#v", firstFactID, timeline.Events)
	}

	allocated := int64(after.TotalAlloc - before.TotalAlloc)
	budget := int64(revisionCount) * int64(lifecycleRevisionAllocationBudget)
	if allocated > budget {
		t.Fatalf("timeline over %d facts and %d revisions allocated %d bytes, want at most %d (about %d revision copies); lifecycle derivation is rescanning the revision log once per fact",
			factCount, revisionCount, allocated, budget, allocated/int64(unsafe.Sizeof(FactRevision{})))
	}
}

func TestSearchPaginationBoundsIncludedRecords(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	epA, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-a", Kind: "note", Content: "unrelated note a", Source: SourceInput{Kind: "note", ExternalRef: "a"}})
	if err != nil {
		t.Fatalf("ingest ep-a: %v", err)
	}
	epB, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-b", Kind: "note", Content: "unrelated note b", Source: SourceInput{Kind: "note", ExternalRef: "b"}})
	if err != nil {
		t.Fatalf("ingest ep-b: %v", err)
	}
	projectA, err := eng.UpsertEntity(ctx, EntityInput{ID: "project:alpha", Type: "Project", CanonicalName: "Alpha"})
	if err != nil {
		t.Fatalf("upsert alpha: %v", err)
	}
	projectB, err := eng.UpsertEntity(ctx, EntityInput{ID: "project:beta", Type: "Project", CanonicalName: "Beta"})
	if err != nil {
		t.Fatalf("upsert beta: %v", err)
	}
	if _, err := eng.AssertFact(ctx, FactInput{ID: "fact-a", Predicate: "HAS_NEEDLE", SubjectID: projectA.ID, ValueText: "shared needle value", SupportingEpisodeIDs: []string{epA.EpisodeID}}); err != nil {
		t.Fatalf("assert fact-a: %v", err)
	}
	if _, err := eng.AssertFact(ctx, FactInput{ID: "fact-b", Predicate: "HAS_NEEDLE", SubjectID: projectB.ID, ValueText: "shared needle value", SupportingEpisodeIDs: []string{epB.EpisodeID}}); err != nil {
		t.Fatalf("assert fact-b: %v", err)
	}

	include := Include{Provenance: true, SupportingFacts: true, SupportingEpisodes: true, RelatedEntities: true}
	page1, err := eng.Search(ctx, SearchRequest{
		QueryText: "shared needle value",
		Types:     []string{"fact"},
		Include:   include,
		Page:      Page{Limit: 1},
	})
	if err != nil {
		t.Fatalf("search page1: %v", err)
	}
	if len(page1.Hits) != 1 || page1.Hits[0].RecordID != "fact-a" {
		t.Fatalf("expected page1 to return fact-a, got %#v", page1.Hits)
	}
	if len(page1.Included.Facts) != 1 || page1.Included.Facts[0].ID != "fact-a" {
		t.Fatalf("expected page1 includes to be bounded to fact-a, got %#v", page1.Included.Facts)
	}
	if len(page1.Included.Episodes) != 1 || page1.Included.Episodes[0].ID != "ep-a" {
		t.Fatalf("expected page1 includes to carry only ep-a, got %#v", page1.Included.Episodes)
	}
	if len(page1.Included.Entities) != 1 || page1.Included.Entities[0].ID != "project:alpha" {
		t.Fatalf("expected page1 includes to carry only project:alpha, got %#v", page1.Included.Entities)
	}
	if page1.Meta.NextCursor == "" {
		t.Fatal("expected a next cursor for page1")
	}

	page2, err := eng.Search(ctx, SearchRequest{
		QueryText: "shared needle value",
		Types:     []string{"fact"},
		Include:   include,
		Page:      Page{Limit: 1, Cursor: page1.Meta.NextCursor},
	})
	if err != nil {
		t.Fatalf("search page2: %v", err)
	}
	if len(page2.Hits) != 1 || page2.Hits[0].RecordID != "fact-b" {
		t.Fatalf("expected page2 to return fact-b, got %#v", page2.Hits)
	}
	if len(page2.Included.Facts) != 1 || page2.Included.Facts[0].ID != "fact-b" {
		t.Fatalf("expected page2 includes to be bounded to fact-b, got %#v", page2.Included.Facts)
	}
	if len(page2.Included.Episodes) != 1 || page2.Included.Episodes[0].ID != "ep-b" {
		t.Fatalf("expected page2 includes to carry only ep-b, got %#v", page2.Included.Episodes)
	}

	emptyPage, err := eng.Search(ctx, SearchRequest{
		QueryText: "shared needle value",
		Types:     []string{"fact"},
		Include:   include,
		Page:      Page{Limit: 1, Cursor: "offset:50"},
	})
	if err != nil {
		t.Fatalf("search empty page: %v", err)
	}
	if len(emptyPage.Hits) != 0 {
		t.Fatalf("expected empty page hits, got %#v", emptyPage.Hits)
	}
	if len(emptyPage.Included.Facts) != 0 || len(emptyPage.Included.Episodes) != 0 || len(emptyPage.Included.Entities) != 0 || len(emptyPage.Included.Sources) != 0 {
		t.Fatalf("expected empty page includes, got %#v", emptyPage.Included)
	}

	lookupPage1, err := eng.LookupFacts(ctx, FactLookupRequest{
		SubjectIDs: []string{projectA.ID, projectB.ID},
		Include:    Include{Provenance: true, SupportingFacts: true, SupportingEpisodes: true, RelatedEntities: true},
		Page:       Page{Limit: 1},
	})
	if err != nil {
		t.Fatalf("lookup facts page1: %v", err)
	}
	if len(lookupPage1.Facts) != 1 || lookupPage1.Facts[0].ID != "fact-a" {
		t.Fatalf("expected lookup page1 to return fact-a, got %#v", lookupPage1.Facts)
	}
	if len(lookupPage1.Included.Episodes) != 1 || lookupPage1.Included.Episodes[0].ID != "ep-a" {
		t.Fatalf("expected lookup page1 includes bounded to ep-a, got %#v", lookupPage1.Included.Episodes)
	}
	if len(lookupPage1.Included.Facts) != 1 || lookupPage1.Included.Facts[0].ID != "fact-a" {
		t.Fatalf("expected lookup page1 to include only fact-a, got %#v", lookupPage1.Included.Facts)
	}
}

func TestSearchIncludeFlagsAreIndependentAndDedupeSharedSupport(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	epShared, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-shared", Kind: "note", Content: "shared needle note", Source: SourceInput{Kind: "note", ExternalRef: "shared"}})
	if err != nil {
		t.Fatalf("ingest shared episode: %v", err)
	}
	project, err := eng.UpsertEntity(ctx, EntityInput{ID: "project:alpha", Type: "Project", CanonicalName: "Alpha"})
	if err != nil {
		t.Fatalf("upsert project: %v", err)
	}
	database, err := eng.UpsertEntity(ctx, EntityInput{ID: "database:shared", Type: "Database", CanonicalName: "Shared"})
	if err != nil {
		t.Fatalf("upsert database: %v", err)
	}
	for _, id := range []string{"fact-a", "fact-b"} {
		if _, err := eng.AssertFact(ctx, FactInput{ID: id, Predicate: "HAS_NEEDLE", SubjectID: project.ID, ObjectID: database.ID, ValueText: "shared needle value", SupportingEpisodeIDs: []string{epShared.EpisodeID}}); err != nil {
			t.Fatalf("assert %s: %v", id, err)
		}
	}

	search := func(t *testing.T, include Include) *SearchResponse {
		t.Helper()
		resp, err := eng.Search(ctx, SearchRequest{QueryText: "shared needle value", Types: []string{"fact"}, Include: include})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if len(resp.Hits) != 2 {
			t.Fatalf("expected two fact hits, got %#v", resp.Hits)
		}
		return resp
	}

	noFlags := search(t, Include{})
	if len(noFlags.Included.Facts) != 0 || len(noFlags.Included.Episodes) != 0 || len(noFlags.Included.Entities) != 0 || len(noFlags.Included.Sources) != 0 {
		t.Fatalf("expected no includes without flags, got %#v", noFlags.Included)
	}

	factsOnly := search(t, Include{SupportingFacts: true})
	if len(factsOnly.Included.Facts) != 2 {
		t.Fatalf("expected supporting_facts to include both facts, got %#v", factsOnly.Included.Facts)
	}
	if len(factsOnly.Included.Episodes) != 0 || len(factsOnly.Included.Entities) != 0 || len(factsOnly.Included.Sources) != 0 {
		t.Fatalf("expected supporting_facts to exclude other families, got %#v", factsOnly.Included)
	}

	episodesOnly := search(t, Include{SupportingEpisodes: true})
	if len(episodesOnly.Included.Episodes) != 1 || episodesOnly.Included.Episodes[0].ID != "ep-shared" {
		t.Fatalf("expected shared support to dedupe to one episode, got %#v", episodesOnly.Included.Episodes)
	}
	if len(episodesOnly.Included.Sources) != 1 || episodesOnly.Included.Sources[0].Kind != "note" {
		t.Fatalf("expected an included episode to carry its source once, got %#v", episodesOnly.Included.Sources)
	}
	if len(episodesOnly.Included.Facts) != 0 || len(episodesOnly.Included.Entities) != 0 {
		t.Fatalf("expected supporting_episodes to exclude other families, got %#v", episodesOnly.Included)
	}

	provenance := search(t, Include{Provenance: true})
	if len(provenance.Included.Episodes) != 1 || provenance.Included.Episodes[0].ID != "ep-shared" {
		t.Fatalf("expected provenance to include the shared episode once, got %#v", provenance.Included.Episodes)
	}
	if len(provenance.Included.Sources) != 1 || provenance.Included.Sources[0].Kind != "note" {
		t.Fatalf("expected provenance to imply the episode source, got %#v", provenance.Included.Sources)
	}
	if len(provenance.Included.Facts) != 0 || len(provenance.Included.Entities) != 0 {
		t.Fatalf("expected provenance to exclude facts and entities, got %#v", provenance.Included)
	}

	entitiesOnly := search(t, Include{RelatedEntities: true})
	if len(entitiesOnly.Included.Entities) != 2 {
		t.Fatalf("expected related_entities to include the deduped subject and object, got %#v", entitiesOnly.Included.Entities)
	}
	if len(entitiesOnly.Included.Facts) != 0 || len(entitiesOnly.Included.Episodes) != 0 || len(entitiesOnly.Included.Sources) != 0 {
		t.Fatalf("expected related_entities to exclude other families, got %#v", entitiesOnly.Included)
	}

	snippetsOnly := search(t, Include{Snippets: true})
	if len(snippetsOnly.Included.Facts) != 0 || len(snippetsOnly.Included.Episodes) != 0 || len(snippetsOnly.Included.Entities) != 0 || len(snippetsOnly.Included.Sources) != 0 {
		t.Fatalf("expected snippets to select no included family, got %#v", snippetsOnly.Included)
	}
}

// TestSearchUnanchoredHitsDoNotClaimAnchorMatch guards the anchor score bonus
// and reason: matchesAnchors treats an empty filter as eligible, so callers
// must require a supplied anchor before reporting anchor_match evidence.
func TestSearchUnanchoredHitsDoNotClaimAnchorMatch(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{InMemory: true})
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	episode, err := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep-anchor", Kind: "note", Content: "anchor needle episode", Source: SourceInput{Kind: "note", ExternalRef: "anchor"}})
	if err != nil {
		t.Fatalf("ingest episode: %v", err)
	}
	entity, err := eng.UpsertEntity(ctx, EntityInput{ID: "project:anchor", Type: "Project", CanonicalName: "AnchorNeedle"})
	if err != nil {
		t.Fatalf("upsert entity: %v", err)
	}
	if _, err := eng.AssertFact(ctx, FactInput{ID: "fact-anchor", Predicate: "HAS_ANCHOR", SubjectID: entity.ID, ValueText: "anchor needle value", SupportingEpisodeIDs: []string{episode.EpisodeID}}); err != nil {
		t.Fatalf("assert fact: %v", err)
	}

	search := func(anchorIDs []string) *SearchResponse {
		t.Helper()
		resp, err := eng.Search(ctx, SearchRequest{QueryText: "anchor needle", AnchorIDs: anchorIDs})
		if err != nil {
			t.Fatalf("search anchors=%v: %v", anchorIDs, err)
		}
		return resp
	}

	unanchored := search(nil)
	if len(unanchored.Hits) == 0 {
		t.Fatal("expected unanchored hits")
	}
	for _, hit := range unanchored.Hits {
		if slices.Contains(hit.Reasons, "anchor_match") {
			t.Fatalf("unanchored hit %s claimed anchor_match: %#v", hit.RecordID, hit.Reasons)
		}
	}

	anchored := search([]string{entity.ID})
	if !searchHitHasReason(anchored.Hits, "fact-anchor", "anchor_match") {
		t.Fatalf("expected supplied anchor to produce anchor_match, got %#v", anchored.Hits)
	}
}
