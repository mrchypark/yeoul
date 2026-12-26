package yeoul

import (
	"context"
	"path/filepath"
	"testing"
)

func TestResolveEntityFuzzyGatesAndCooccurrence(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(ctx, Config{
		Driver:          StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "fuzzy.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	// Seed entities for gate testing.
	pg, _ := eng.UpsertEntity(ctx, EntityInput{Namespace: "infra", Type: "Service", CanonicalName: "PostgreSQL Cluster"})
	_, _ = eng.UpsertEntity(ctx, EntityInput{Namespace: "loc", Type: "Room", CanonicalName: "Room 101"})
	_, _ = eng.UpsertEntity(ctx, EntityInput{Namespace: "org", Type: "Person", CanonicalName: "John Smith"})
	_, _ = eng.UpsertEntity(ctx, EntityInput{Namespace: "org", Type: "Person", CanonicalName: "Bob"})
	boeing, _ := eng.UpsertEntity(ctx, EntityInput{Namespace: "air", Type: "Aircraft", CanonicalName: "Boeing 737 MAX 8"})

	// 1. Typo variant matches with IncludeFuzzy.
	res, err := eng.ResolveEntity(ctx, EntityResolveRequest{
		Namespace:      "infra",
		Type:           "Service",
		CanonicalName:  "PostgreSQL Clustr",
		IncludeFuzzy:   true,
		FuzzyThreshold: 0.65,
	})
	if err != nil {
		t.Fatalf("ResolveEntity(fuzzy typo): %v", err)
	}
	if len(res.FuzzyMatches) != 1 || res.FuzzyMatches[0].Entity.ID != pg.ID {
		t.Fatalf("fuzzy typo matches = %+v, want %s", res.FuzzyMatches, pg.ID)
	}

	// 2. Disjoint numbers ("Room 102" vs "Room 101") MUST NOT match.
	if _, err := eng.ResolveEntity(ctx, EntityResolveRequest{
		Namespace:      "loc",
		Type:           "Room",
		CanonicalName:  "Room 102",
		IncludeFuzzy:   true,
		FuzzyThreshold: 0.5,
	}); err == nil {
		t.Fatal("expected Room 102 NOT to fuzzy-match Room 101")
	}

	// 3. Subset numbers ("Boeing 737 MAX" vs "Boeing 737 MAX 8") CAN match.
	bRes, err := eng.ResolveEntity(ctx, EntityResolveRequest{
		Namespace:      "air",
		Type:           "Aircraft",
		CanonicalName:  "Boeing 737 MAX",
		IncludeFuzzy:   true,
		FuzzyThreshold: 0.6,
	})
	if err != nil || len(bRes.FuzzyMatches) != 1 || bRes.FuzzyMatches[0].Entity.ID != boeing.ID {
		t.Fatalf("Boeing subset number match = %+v, err=%v", bRes, err)
	}

	// 4. Incompatible multi-word tokens ("Jane Smith" vs "John Smith") MUST NOT match.
	if _, err := eng.ResolveEntity(ctx, EntityResolveRequest{
		Namespace:      "org",
		Type:           "Person",
		CanonicalName:  "Jane Smith",
		IncludeFuzzy:   true,
		FuzzyThreshold: 0.4,
	}); err == nil {
		t.Fatal("expected Jane Smith NOT to fuzzy-match John Smith")
	}

	// 5. Short low-entropy Latin string ("Rob" vs "Bob") blocked by entropy gate.
	if _, err := eng.ResolveEntity(ctx, EntityResolveRequest{
		Namespace:      "org",
		Type:           "Person",
		CanonicalName:  "Rob",
		IncludeFuzzy:   true,
		FuzzyThreshold: 0.3,
	}); err == nil {
		t.Fatal("expected short low-entropy Rob NOT to fuzzy-match Bob")
	}

	// 6. Embedded alphanumeric version numbers ("PostgreSQL15" vs "PostgreSQL16") MUST NOT match.
	_, _ = eng.UpsertEntity(ctx, EntityInput{Namespace: "db", Type: "Engine", CanonicalName: "PostgreSQL15"})
	if _, err := eng.ResolveEntity(ctx, EntityResolveRequest{
		Namespace:      "db",
		Type:           "Engine",
		CanonicalName:  "PostgreSQL16",
		IncludeFuzzy:   true,
		FuzzyThreshold: 0.6,
	}); err == nil {
		t.Fatal("expected PostgreSQL16 NOT to fuzzy-match PostgreSQL15")
	}

	// 7. Korean CJK single-token names pass entropy gate and match via bigram Jaccard.
	seoulHQ, _ := eng.UpsertEntity(ctx, EntityInput{Namespace: "loc", Type: "Office", CanonicalName: "서울본사"})
	koRes, err := eng.ResolveEntity(ctx, EntityResolveRequest{
		Namespace:      "loc",
		Type:           "Office",
		CanonicalName:  "서울본사팀",
		IncludeFuzzy:   true,
		FuzzyThreshold: 0.6,
	})
	if err != nil || len(koRes.FuzzyMatches) != 1 || koRes.FuzzyMatches[0].Entity.ID != seoulHQ.ID {
		t.Fatalf("Korean CJK fuzzy match = %+v, err=%v", koRes, err)
	}

	// 8. CooccurringEntityIDs hub-damped co-occurrence boost works.
	epCo, _ := eng.IngestEpisode(ctx, EpisodeInput{Kind: "note", Content: "co-occurrence"})
	partner, _ := eng.UpsertEntity(ctx, EntityInput{Namespace: "infra", Type: "Service", CanonicalName: "MetricsCollector"})
	_, _ = eng.AssertFact(ctx, FactInput{
		Predicate: "REPORTS_TO", SubjectID: pg.ID, ObjectID: partner.ID,
		SupportingEpisodeIDs: []string{epCo.EpisodeID},
	})
	coRes, err := eng.ResolveEntity(ctx, EntityResolveRequest{
		Namespace:            "infra",
		Type:                 "Service",
		CanonicalName:        "PostgreSQL Clustr",
		IncludeFuzzy:         true,
		FuzzyThreshold:       0.6,
		CooccurringEntityIDs: []string{partner.ID, partner.ID, "  "},
	})
	if err != nil || len(coRes.FuzzyMatches) != 1 || coRes.FuzzyMatches[0].Entity.ID != pg.ID {
		t.Fatalf("co-occurrence fuzzy match = %+v, err=%v", coRes, err)
	}

	// 9. Invalid FuzzyThreshold (negative or > 1) rejected with ErrInputInvalid.
	if _, err := eng.ResolveEntity(ctx, EntityResolveRequest{
		Type:           "Service",
		CanonicalName:  "PostgreSQL",
		IncludeFuzzy:   true,
		FuzzyThreshold: -0.1,
	}); err == nil {
		t.Fatal("expected negative FuzzyThreshold to be rejected")
	}
}
