package lattice

import (
	"context"
	"path/filepath"
	"testing"

	latticedb "github.com/mrchypark/latticedb-go"
)

func TestSearchCandidatesBM25AndCJK(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "test.ltdb")

	store, err := Open(dbPath, true, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.EnsureNodeIDIndex("Fact"); err != nil {
		t.Fatalf("EnsureNodeIDIndex: %v", err)
	}
	if err := store.Update(ctx, func(tx *latticedb.Tx) error {
		for _, item := range []struct {
			id   string
			text string
		}{
			{id: "fact_ko", text: "서울 본사 데이터베이스 장애 복구 절차"},
			{id: "fact_en_1", text: "database failover recovery runbook"},
			{id: "fact_en_2", text: "database database database general note"},
		} {
			if _, err := tx.CreateNode(latticedb.CreateNodeOptions{
				Labels: []string{"Fact"},
				Properties: map[string]latticedb.Value{
					"id":          item.id,
					"search_text": item.text,
				},
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed facts: %v", err)
	}

	if err := store.EnsureSearchIndexes(ctx, []SearchDocument{
		{Label: "Fact", ID: "fact_ko", Text: "서울 본사 데이터베이스 장애 복구 절차"},
		{Label: "Fact", ID: "fact_en_1", Text: "database failover recovery runbook"},
		{Label: "Fact", ID: "fact_en_2", Text: "database database database general note"},
	}); err != nil {
		t.Fatalf("EnsureSearchIndexes: %v", err)
	}

	// Verify Korean query uses CJKBigram and matches Korean text.
	if got := ftsAnalyzerForQuery("장애 복구"); got != latticedb.FTSAnalyzerCJKBigram {
		t.Fatalf("ftsAnalyzerForQuery(Korean) = %v, want CJKBigram", got)
	}
	koHits, err := store.SearchCandidates(ctx, "장애 복구", map[string]int{"Fact": 3})
	if err != nil {
		t.Fatalf("SearchCandidates(Korean): %v", err)
	}
	if score, ok := koHits["Fact\x00fact_ko"]; !ok || score <= 0 {
		t.Fatalf("Korean search did not match fact_ko: %+v", koHits)
	}

	// Verify ASCII query uses Standard analyzer + BM25 (rarer term "failover" scores fact_en_1)
	// and normalizes top per-label score to 1.0 for cross-label boost compatibility.
	if got := ftsAnalyzerForQuery("database failover"); got != latticedb.FTSAnalyzerStandard {
		t.Fatalf("ftsAnalyzerForQuery(ASCII) = %v, want Standard", got)
	}
	enHits, err := store.SearchCandidates(ctx, "database failover", map[string]int{"Fact": 3})
	if err != nil {
		t.Fatalf("SearchCandidates(ASCII): %v", err)
	}
	if enHits["Fact\x00fact_en_1"] != 1.0 {
		t.Fatalf("expected top normalized BM25 score 1.0 for fact_en_1, got %v", enHits["Fact\x00fact_en_1"])
	}
	if enHits["Fact\x00fact_en_1"] <= enHits["Fact\x00fact_en_2"] {
		t.Fatalf("expected BM25 to rank fact_en_1 (contains rare term failover) above fact_en_2: %+v", enHits)
	}

	// Verify mixed CJK+ASCII query uses CJKBigram and matches both scripts.
	if got := ftsAnalyzerForQuery("database 장애"); got != latticedb.FTSAnalyzerCJKBigram {
		t.Fatalf("ftsAnalyzerForQuery(mixed) = %v, want CJKBigram", got)
	}
	mixedHits, err := store.SearchCandidates(ctx, "database 장애", map[string]int{"Fact": 3})
	if err != nil {
		t.Fatalf("SearchCandidates(mixed): %v", err)
	}
	if score, ok := mixedHits["Fact\x00fact_ko"]; !ok || score <= 0 || score > 1.0 {
		t.Fatalf("mixed search did not match fact_ko in (0,1]: %+v", mixedHits)
	}
}
