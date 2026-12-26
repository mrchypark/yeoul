package yeoul

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestEpisodeMentionedEntityIDsAcrossSearchTimelineAndNeighborhood(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{
		Driver:          StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "mentions.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	proj, err := eng.UpsertEntity(ctx, EntityInput{
		Namespace:     "org",
		Type:          "Project",
		CanonicalName: "Yeoul",
		StableKey:     "yeoul",
	})
	if err != nil {
		t.Fatalf("UpsertEntity: %v", err)
	}
	ep, err := eng.IngestEpisode(ctx, EpisodeInput{
		Kind:               "note",
		Content:            "unpromoted raw experience discussing cluster rollout",
		MentionedEntityIDs: []string{proj.ID},
	})
	if err != nil {
		t.Fatalf("IngestEpisode: %v", err)
	}

	// 1. Entity-anchored Search finds unpromoted raw episode.
	sr, err := eng.Search(ctx, SearchRequest{
		QueryText: "cluster rollout",
		Types:     []string{"episode"},
		AnchorIDs: []string{proj.ID},
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(sr.Hits) != 1 || sr.Hits[0].RecordID != ep.EpisodeID {
		t.Fatalf("entity-anchored Search = %+v, want episode %s", sr.Hits, ep.EpisodeID)
	}

	// 2. Entity-anchored Timeline includes raw episode mentioning the entity.
	tl, err := eng.Timeline(ctx, TimelineRequest{AnchorIDs: []string{proj.ID}})
	if err != nil {
		t.Fatalf("Timeline: %v", err)
	}
	if len(tl.Events) != 1 || tl.Events[0].RecordID != ep.EpisodeID {
		t.Fatalf("entity-anchored Timeline = %+v, want episode %s", tl.Events, ep.EpisodeID)
	}

	// 3. Neighborhood traverses MENTIONS edge between Episode and Entity.
	nb, err := eng.Neighborhood(ctx, NeighborhoodRequest{AnchorIDs: []string{proj.ID}, MaxHops: 1})
	if err != nil {
		t.Fatalf("Neighborhood: %v", err)
	}
	foundMentions := false
	for _, edge := range nb.Edges {
		if edge.Type == "MENTIONS" && edge.FromID == ep.EpisodeID && edge.ToID == proj.ID {
			foundMentions = true
			break
		}
	}
	if !foundMentions {
		t.Fatalf("expected MENTIONS edge in Neighborhood, got edges=%+v", nb.Edges)
	}
}

func TestTagsMatchModesAndTagGroupAST(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{
		Driver:          StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "tags.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	epUntagged, _ := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep_untagged", Kind: "note", Content: "shared keyword"})
	epProd, _ := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep_prod", Kind: "note", Content: "shared keyword", Tags: []string{"prod", "db"}})
	epStaging, _ := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep_staging", Kind: "note", Content: "shared keyword", Tags: []string{"staging", "db"}})
	_ = epUntagged

	searchIDs := func(scope ScopeFilter) map[string]bool {
		resp, err := eng.Search(ctx, SearchRequest{QueryText: "shared keyword", Types: []string{"episode"}, Scope: scope})
		if err != nil {
			t.Fatalf("Search(%+v): %v", scope, err)
		}
		got := map[string]bool{}
		for _, h := range resp.Hits {
			got[h.RecordID] = true
		}
		return got
	}

	// any (default): OR + untagged
	anyHits := searchIDs(ScopeFilter{Tags: []string{"prod"}, TagsMatch: TagsMatchAny})
	if !anyHits[epProd.EpisodeID] || !anyHits["ep_untagged"] || anyHits[epStaging.EpisodeID] {
		t.Fatalf("TagsMatchAny = %+v", anyHits)
	}
	// any_strict: OR, tagged only
	anyStrict := searchIDs(ScopeFilter{Tags: []string{"prod"}, TagsMatch: TagsMatchAnyStrict})
	if !anyStrict[epProd.EpisodeID] || anyStrict["ep_untagged"] || anyStrict[epStaging.EpisodeID] {
		t.Fatalf("TagsMatchAnyStrict = %+v", anyStrict)
	}
	// all_strict: AND, tagged only
	allStrict := searchIDs(ScopeFilter{Tags: []string{"prod", "db"}, TagsMatch: TagsMatchAllStrict})
	if len(allStrict) != 1 || !allStrict[epProd.EpisodeID] {
		t.Fatalf("TagsMatchAllStrict = %+v", allStrict)
	}
	// exact with empty tags: untagged only
	exactEmpty := searchIDs(ScopeFilter{TagsMatch: TagsMatchExact})
	if len(exactEmpty) != 1 || !exactEmpty["ep_untagged"] {
		t.Fatalf("TagsMatchExact(empty) = %+v", exactEmpty)
	}
	// TagGroup boolean AST: db AND NOT staging
	astHits := searchIDs(ScopeFilter{
		TagGroup: &TagGroupFilter{
			All: []TagGroupFilter{
				{Tag: "db"},
				{Not: &TagGroupFilter{Tag: "staging"}},
			},
		},
	})
	if len(astHits) != 1 || !astHits[epProd.EpisodeID] {
		t.Fatalf("TagGroup AST = %+v", astHits)
	}

	// Secret scanner rejects credentials pasted into Tags.
	if _, err := eng.IngestEpisode(ctx, EpisodeInput{
		Kind:    "note",
		Content: "clean content",
		Tags:    []string{"sk-ant-1234567890123456789012345"},
	}); err == nil {
		t.Fatal("expected secret in Tags to be rejected")
	}
}

func TestBriefingAndReflectWorklist(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{
		Driver:          StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "briefing.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	ep1, _ := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep_1", Kind: "note", Content: "initial decision", ObservedAt: t1})
	ep2, _ := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep_2", Kind: "note", Content: "corroboration", ObservedAt: t1})
	epUnpromoted, _ := eng.IngestEpisode(ctx, EpisodeInput{ID: "ep_raw", Kind: "note", Content: "brand new observation", ObservedAt: t2})

	proj, _ := eng.UpsertEntity(ctx, EntityInput{Namespace: "org", Type: "Project", CanonicalName: "Yeoul"})
	mmEnt, _ := eng.UpsertEntity(ctx, EntityInput{Namespace: "org", Type: "MentalModel", CanonicalName: "StorageArchitecture"})

	// Grounding fact that will be superseded
	fOld, err := eng.AssertFact(ctx, FactInput{
		ID:                   "fact_old",
		Predicate:            "USES_STORAGE",
		SubjectID:            proj.ID,
		ValueText:            "uses legacy storage",
		Confidence:           0.9,
		SupportingEpisodeIDs: []string{ep1.EpisodeID, ep2.EpisodeID},
	})
	if err != nil {
		t.Fatalf("AssertFact old: %v", err)
	}
	// MentalModel fact citing fact_old via metadata["based_on"]
	fMM, err := eng.AssertFact(ctx, FactInput{
		ID:                   "fact_mm",
		Predicate:            "SYNTHESIZES",
		SubjectID:            mmEnt.ID,
		ValueText:            "Standing summary: Yeoul uses legacy storage.",
		SupportingEpisodeIDs: []string{ep1.EpisodeID},
		Metadata:             map[string]any{"based_on": []string{fOld.ID}},
	})
	if err != nil {
		t.Fatalf("AssertFact mm: %v", err)
	}
	// Supersede fact_old -> fact_new (now fact_mm is stale!)
	sup, err := eng.SupersedeFact(ctx, fOld.ID, FactInput{
		ID:                   "fact_new",
		Predicate:            "USES_STORAGE",
		SubjectID:            proj.ID,
		ValueText:            "uses Rhiza v0.55.0",
		Confidence:           0.95,
		SupportingEpisodeIDs: []string{ep1.EpisodeID, ep2.EpisodeID},
	}, "upgraded to Rhiza")
	if err != nil {
		t.Fatalf("SupersedeFact: %v", err)
	}
	// Add a second active USES_STORAGE fact to trigger PotentialConflicts
	_, err = eng.AssertFact(ctx, FactInput{
		ID:                   "fact_conflict",
		Predicate:            "USES_STORAGE",
		SubjectID:            proj.ID,
		ValueText:            "uses LatticeDB standalone",
		SupportingEpisodeIDs: []string{ep2.EpisodeID},
	})
	if err != nil {
		t.Fatalf("AssertFact conflict: %v", err)
	}

	// 1. Briefing
	br, err := eng.Briefing(ctx, BriefingRequest{})
	if err != nil {
		t.Fatalf("Briefing: %v", err)
	}
	if len(br.MentalModels) != 1 || br.MentalModels[0].ID != fMM.ID {
		t.Fatalf("Briefing.MentalModels = %+v, want [%s]", br.MentalModels, fMM.ID)
	}
	if len(br.KeyFacts) != 2 || br.KeyFacts[0].ID != sup.NewFactID {
		t.Fatalf("Briefing.KeyFacts = %+v, want %s first", br.KeyFacts, sup.NewFactID)
	}
	if len(br.UnpromotedEpisodes) != 1 || br.UnpromotedEpisodes[0].ID != epUnpromoted.EpisodeID {
		t.Fatalf("Briefing.UnpromotedEpisodes = %+v, want [%s]", br.UnpromotedEpisodes, epUnpromoted.EpisodeID)
	}

	// 2. ReflectWorklist
	wl, err := eng.ReflectWorklist(ctx, ReflectWorklistRequest{Since: &t1})
	if err != nil {
		t.Fatalf("ReflectWorklist: %v", err)
	}
	if len(wl.StaleDerivations) != 1 {
		t.Fatalf("StaleDerivations = %+v, want 1", wl.StaleDerivations)
	}
	sd := wl.StaleDerivations[0]
	if sd.DerivedFact.ID != fMM.ID || sd.StaleGroundingID != fOld.ID || sd.GroundingStatus != "superseded" || sd.ReplacementFactID != sup.NewFactID || sd.GroundingText != "uses legacy storage" {
		t.Fatalf("unexpected StaleDerivation: %+v", sd)
	}
	if len(wl.UnpromotedEpisodes) != 1 || wl.UnpromotedEpisodes[0].ID != epUnpromoted.EpisodeID {
		t.Fatalf("UnpromotedEpisodes = %+v, want [%s]", wl.UnpromotedEpisodes, epUnpromoted.EpisodeID)
	}
	if len(wl.PotentialConflicts) != 1 || wl.PotentialConflicts[0].Predicate != "USES_STORAGE" || len(wl.PotentialConflicts[0].Facts) != 2 {
		t.Fatalf("PotentialConflicts = %+v, want 1 USES_STORAGE conflict group", wl.PotentialConflicts)
	}
}
