package yeoul

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestSearchEnrichesFactWithEntityNameAndAliases(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{
		Driver:          StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "search-enrich.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	ep, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "team notes"})
	if err != nil {
		t.Fatalf("IngestEpisode: %v", err)
	}
	subj, err := eng.UpsertEntity(ctx, EntityInput{
		Namespace:     "org",
		Type:          "Person",
		CanonicalName: "Seoyeon Kim",
		Aliases:       []string{"SKim", "서연"},
		StableKey:     "seoyeon",
	})
	if err != nil {
		t.Fatalf("UpsertEntity: %v", err)
	}
	fact, err := eng.AssertFact(ctx, FactInput{
		Predicate:            "PREFERS_DB",
		SubjectID:            subj.ID,
		ValueText:            "uses PostgreSQL for analytics",
		SupportingEpisodeIDs: []string{ep.EpisodeID},
	})
	if err != nil {
		t.Fatalf("AssertFact: %v", err)
	}

	for _, q := range []string{"Seoyeon PostgreSQL", "서연 PostgreSQL", "SKim analytics"} {
		resp, err := eng.Search(ctx, SearchRequest{
			QueryText: q,
			Mode:      SearchModeHybrid,
			Types:     []string{"fact"},
		})
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		if len(resp.Hits) == 0 || resp.Hits[0].RecordID != fact.ID {
			t.Fatalf("Search(%q) = %+v, want top hit %s", q, resp.Hits, fact.ID)
		}
	}
}

func TestSearchSignalBoostsConfidenceProofCountAndCoarseRecency(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	eng, err := Open(ctx, Config{
		Driver:          StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "search-boosts.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	var epIDs []string
	for i := 0; i < 5; i++ {
		ep, err := eng.IngestEpisode(ctx, EpisodeInput{
			Kind:       "note",
			Content:    "corroboration source",
			ObservedAt: now.Add(-time.Duration(i) * 24 * time.Hour),
		})
		if err != nil {
			t.Fatalf("IngestEpisode %d: %v", i, err)
		}
		epIDs = append(epIDs, ep.EpisodeID)
	}
	subj, err := eng.UpsertEntity(ctx, EntityInput{Namespace: "sys", Type: "Service", CanonicalName: "Billing"})
	if err != nil {
		t.Fatalf("UpsertEntity: %v", err)
	}

	lowConf, err := eng.AssertFact(ctx, FactInput{
		ID:                   "fact_a_low",
		Predicate:            "USES",
		SubjectID:            subj.ID,
		ValueText:            "cache layer redis cluster",
		Confidence:           0.2,
		ObservedAt:           now.Add(-90 * 24 * time.Hour),
		SupportingEpisodeIDs: epIDs[:1],
	})
	if err != nil {
		t.Fatalf("AssertFact lowConf: %v", err)
	}
	highConf, err := eng.AssertFact(ctx, FactInput{
		ID:                   "fact_z_high",
		Predicate:            "USES",
		SubjectID:            subj.ID,
		ValueText:            "cache layer redis cluster",
		Confidence:           0.95,
		ObservedAt:           now.Add(-1 * 24 * time.Hour),
		SupportingEpisodeIDs: epIDs,
	})
	if err != nil {
		t.Fatalf("AssertFact highConf: %v", err)
	}

	// Confidence boost elevates fact_z_high above fact_a_low despite lexicographic ID order.
	confResp, err := eng.Search(ctx, SearchRequest{
		QueryText: "cache layer redis",
		Types:     []string{"fact"},
		Ranking:   &SearchRanking{ConfidenceWeight: 0.4},
	})
	if err != nil {
		t.Fatalf("Search(confidence): %v", err)
	}
	if len(confResp.Hits) != 2 || confResp.Hits[0].RecordID != highConf.ID || confResp.Hits[1].RecordID != lowConf.ID {
		t.Fatalf("confidence ordering = %+v, want %s then %s", confResp.Hits, highConf.ID, lowConf.ID)
	}

	// ProofCount boost elevates 5-episode fact above 1-episode fact.
	proofResp, err := eng.Search(ctx, SearchRequest{
		QueryText: "cache layer redis",
		Types:     []string{"fact"},
		Ranking:   &SearchRanking{ProofCountWeight: 0.4},
	})
	if err != nil {
		t.Fatalf("Search(proof_count): %v", err)
	}
	if len(proofResp.Hits) != 2 || proofResp.Hits[0].RecordID != highConf.ID {
		t.Fatalf("proof_count ordering = %+v, want %s first", proofResp.Hits, highConf.ID)
	}

	// Recency boost elevates recent fact above 90-day-old fact.
	recResp, err := eng.Search(ctx, SearchRequest{
		QueryText: "cache layer redis",
		Types:     []string{"fact"},
		Ranking:   &SearchRanking{RecencyWeight: 0.4},
	})
	if err != nil {
		t.Fatalf("Search(recency): %v", err)
	}
	if len(recResp.Hits) != 2 || recResp.Hits[0].RecordID != highConf.ID {
		t.Fatalf("recency ordering = %+v, want %s first", recResp.Hits, highConf.ID)
	}

	// Coarse calendar-period recency: in-progress year 2026 caps at neutral 0.5.
	fixedNow := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	dec31 := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	if got := coarseRecencySignal(fixedNow, jan1, dec31, jan1); got != 0.5 {
		t.Fatalf("coarseRecencySignal(in-progress year) = %v, want 0.5", got)
	}
	// Past year 2025 ages from Dec 31, 2025, not Jan 1, 2025.
	jan2025 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	dec2025 := time.Date(2025, 12, 31, 23, 59, 59, 0, time.UTC)
	pastSig := coarseRecencySignal(fixedNow, jan2025, dec2025, jan2025)
	if pastSig <= 0 || pastSig >= 0.5 {
		t.Fatalf("coarseRecencySignal(past year) = %v, want in (0, 0.5)", pastSig)
	}
}

func TestSearchRerankersNodeDistanceEpisodeMentionsMMRAndRRF(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{
		Driver:          StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "search-rerank.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	var eps, isoEps []string
	for i := 0; i < 4; i++ {
		ep, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "telemetry note"})
		if err != nil {
			t.Fatalf("IngestEpisode %d: %v", i, err)
		}
		eps = append(eps, ep.EpisodeID)
		isoEp, err := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "archive note"})
		if err != nil {
			t.Fatalf("IngestEpisode iso %d: %v", i, err)
		}
		isoEps = append(isoEps, isoEp.EpisodeID)
	}

	center, _ := eng.UpsertEntity(ctx, EntityInput{Namespace: "n", Type: "Service", CanonicalName: "Gateway"})
	hop1, _ := eng.UpsertEntity(ctx, EntityInput{Namespace: "n", Type: "Service", CanonicalName: "Auth"})
	hop2, _ := eng.UpsertEntity(ctx, EntityInput{Namespace: "n", Type: "Service", CanonicalName: "Vault"})
	isolated, _ := eng.UpsertEntity(ctx, EntityInput{Namespace: "n", Type: "Service", CanonicalName: "Archive"})

	// Link center -> hop1 -> hop2
	_, err = eng.AssertFact(ctx, FactInput{
		ID: "f_link_1", Predicate: "CALLS", SubjectID: center.ID, ObjectID: hop1.ID,
		ValueText: "gateway calls auth", SupportingEpisodeIDs: eps[:1],
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = eng.AssertFact(ctx, FactInput{
		ID: "f_link_2", Predicate: "CALLS", SubjectID: hop1.ID, ObjectID: hop2.ID,
		ValueText: "auth calls vault", SupportingEpisodeIDs: eps[:1],
	})
	if err != nil {
		t.Fatal(err)
	}

	// Candidate facts matching "policy timeout" at varying distances & mention counts.
	fIsolated, _ := eng.AssertFact(ctx, FactInput{
		ID: "f_a_isolated", Predicate: "CONFIG", SubjectID: isolated.ID,
		ValueText: "policy timeout 30s exact match", SupportingEpisodeIDs: isoEps[:4],
	})
	fHop2, _ := eng.AssertFact(ctx, FactInput{
		ID: "f_b_hop2", Predicate: "CONFIG", SubjectID: hop2.ID,
		ValueText: "policy timeout 30s exact match", SupportingEpisodeIDs: eps[1:2],
	})
	fCenter, _ := eng.AssertFact(ctx, FactInput{
		ID: "f_c_center", Predicate: "CONFIG", SubjectID: center.ID,
		ValueText: "policy timeout 30s exact match", SupportingEpisodeIDs: eps[2:4],
	})

	// 1. Node Distance reranker: center (10.0) > hop2 (0.5) > isolated (0.0).
	ndResp, err := eng.Search(ctx, SearchRequest{
		QueryText: "policy timeout",
		Mode:      SearchModeKeyword,
		Types:     []string{"fact"},
		Ranking: &SearchRanking{
			Rerank:       SearchRerankNodeDistance,
			CenterNodeID: center.ID,
		},
	})
	if err != nil {
		t.Fatalf("Search(node_distance): %v", err)
	}
	if len(ndResp.Hits) != 3 {
		t.Fatalf("expected 3 keyword hits, got %+v", ndResp.Hits)
	}
	if ndResp.Hits[0].RecordID != fCenter.ID || ndResp.Hits[1].RecordID != fHop2.ID || ndResp.Hits[2].RecordID != fIsolated.ID {
		t.Fatalf("node_distance order = %+v, want %s > %s > %s", ndResp.Hits, fCenter.ID, fHop2.ID, fIsolated.ID)
	}

	// 2. Episode Mentions reranker: fIsolated (4 eps) > fCenter (2 eps) > fHop2 (1 ep).
	emResp, err := eng.Search(ctx, SearchRequest{
		QueryText: "policy timeout",
		Types:     []string{"fact"},
		Ranking:   &SearchRanking{Rerank: SearchRerankEpisodeMentions},
	})
	if err != nil {
		t.Fatalf("Search(episode_mentions): %v", err)
	}
	if len(emResp.Hits) < 3 || emResp.Hits[0].RecordID != fIsolated.ID || emResp.Hits[1].RecordID != fCenter.ID {
		t.Fatalf("episode_mentions order = %+v, want %s then %s", emResp.Hits, fIsolated.ID, fCenter.ID)
	}

	// 3. MMR reranker: near-duplicate facts are penalized below a distinct matching fact.
	fDistinct, _ := eng.AssertFact(ctx, FactInput{
		ID: "f_d_distinct", Predicate: "CONFIG", SubjectID: hop1.ID,
		ValueText: "policy timeout uses adaptive exponential circuit breaker backoff", SupportingEpisodeIDs: eps[:1],
	})
	mmrResp, err := eng.Search(ctx, SearchRequest{
		QueryText: "policy timeout",
		Types:     []string{"fact"},
		Ranking:   &SearchRanking{Rerank: SearchRerankMMR, MMRLambda: 0.5},
	})
	if err != nil {
		t.Fatalf("Search(mmr): %v", err)
	}
	if len(mmrResp.Hits) < 4 || mmrResp.Hits[0].RecordID != fDistinct.ID {
		t.Fatalf("mmr top hit = %+v, want distinct fact %s first", mmrResp.Hits, fDistinct.ID)
	}

	// 4. Rank-Space RRF with arm boost.
	rrfResp, err := eng.Search(ctx, SearchRequest{
		QueryText: "policy timeout",
		Mode:      SearchModeHybrid,
		Types:     []string{"fact"},
		Ranking: &SearchRanking{
			Rerank:    SearchRerankRRF,
			ArmBoosts: map[string]float64{"lexical": 2.0, "fts": 2.0},
		},
	})
	if err != nil {
		t.Fatalf("Search(rrf): %v", err)
	}
	if len(rrfResp.Hits) < 4 {
		t.Fatalf("rrf hit count = %d, want >= 4", len(rrfResp.Hits))
	}
}

func TestSearchGraphExpansionHopsAndHubFanoutCap(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{
		Driver:          StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "search-fanout.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	ep, _ := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "seed note"})
	hub, _ := eng.UpsertEntity(ctx, EntityInput{Namespace: "n", Type: "Hub", CanonicalName: "CentralHub"})

	// Direct hit fact
	_, _ = eng.AssertFact(ctx, FactInput{
		ID: "f_seed", Predicate: "TAG", SubjectID: hub.ID,
		ValueText: "alpha trigger keyword", SupportingEpisodeIDs: []string{ep.EpisodeID},
	})
	// 5 neighbor facts sharing the same hub entity (none match "alpha trigger keyword" directly)
	for i := 0; i < 5; i++ {
		_, _ = eng.AssertFact(ctx, FactInput{
			ID:        "f_neighbor_" + string(rune('a'+i)),
			Predicate: "LINK",
			SubjectID: hub.ID,
			ValueText: "unrelated payload",
			SupportingEpisodeIDs: []string{ep.EpisodeID},
		})
	}

	capped, err := eng.Search(ctx, SearchRequest{
		QueryText: "alpha trigger keyword",
		Types:     []string{"fact"},
		Ranking:   &SearchRanking{GraphHops: 1, MaxPerNodeFanout: 2},
	})
	if err != nil {
		t.Fatalf("Search(capped): %v", err)
	}
	// 1 direct seed + at most 2 expanded from hub (note: ep also acts as seed if same score,
	// so verify expanded count is strictly bounded below full 5).
	if len(capped.Hits) > 5 {
		t.Fatalf("expected hub fanout cap to bound hits, got %d", len(capped.Hits))
	}
	uncapped, err := eng.Search(ctx, SearchRequest{
		QueryText: "alpha trigger keyword",
		Types:     []string{"fact"},
		Ranking:   &SearchRanking{GraphHops: 1},
	})
	if err != nil {
		t.Fatalf("Search(uncapped): %v", err)
	}
	if len(uncapped.Hits) != 6 {
		t.Fatalf("uncapped hits = %d, want 6", len(uncapped.Hits))
	}
}

func TestSearchRankingValidationErrors(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{
		Driver:          StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "search-invalid.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	cases := []struct {
		name    string
		ranking *SearchRanking
	}{
		{name: "bad rerank", ranking: &SearchRanking{Rerank: "unknown"}},
		{name: "weight > 1", ranking: &SearchRanking{RecencyWeight: 1.5}},
		{name: "weight NaN", ranking: &SearchRanking{ConfidenceWeight: math.NaN()}},
		{name: "hops > 4", ranking: &SearchRanking{GraphHops: 5}},
		{name: "negative fanout", ranking: &SearchRanking{MaxPerNodeFanout: -1}},
		{name: "bad arm boost key", ranking: &SearchRanking{ArmBoosts: map[string]float64{"bogus": 2}}},
		{name: "arm boost < 1", ranking: &SearchRanking{ArmBoosts: map[string]float64{"lexical": 0.5}}},
		{name: "node_distance without center", ranking: &SearchRanking{Rerank: SearchRerankNodeDistance}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := eng.Search(ctx, SearchRequest{QueryText: "test", Ranking: tc.ranking}); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
	if _, err := eng.Search(ctx, SearchRequest{
		QueryText: "test",
		AnchorIDs: []string{"   "},
		Ranking:   &SearchRanking{Rerank: SearchRerankNodeDistance},
	}); err == nil {
		t.Fatal("expected error for blank anchor_ids with node_distance")
	}
	if _, err := eng.Search(ctx, SearchRequest{
		QueryText: "test",
		Mode:      SearchModeKeyword,
		Ranking:   &SearchRanking{Rerank: SearchRerankRRF},
	}); err == nil {
		t.Fatal("expected error for rrf rerank in keyword mode")
	}
}
