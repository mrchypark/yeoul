package retrieval

import (
	"strings"
	"testing"

	"github.com/mrchypark/yeoul/pkg/yeoul"
)

func TestBuildContextGreedyTokenBudget(t *testing.T) {
	resp := yeoul.SearchResponse{
		Hits: []yeoul.SearchHit{
			{HitType: "fact", RecordID: "f1", MatchedText: "short first hit"},
			{HitType: "fact", RecordID: "f2", MatchedText: strings.Repeat("oversized block text ", 40)},
			{HitType: "fact", RecordID: "f3", MatchedText: "tiny third hit"},
		},
	}

	bundle := BuildContext(resp, ContextOptions{MaxBlocks: 10, MaxTextRunes: 1024, MaxTokens: 30})
	if !bundle.Truncated {
		t.Fatal("expected bundle.Truncated = true when oversized block was skipped")
	}
	if len(bundle.Blocks) != 2 {
		t.Fatalf("expected greedy packing to keep f1 and f3 (skipping oversized f2), got %+v", bundle.Blocks)
	}
	if bundle.Blocks[0].RecordIDs[0] != "f1" || bundle.Blocks[1].RecordIDs[0] != "f3" {
		t.Fatalf("unexpected packed blocks: %+v", bundle.Blocks)
	}
	if bundle.TotalTokens > 30 || bundle.TotalTokens <= 0 {
		t.Fatalf("TotalTokens = %d, want in (0, 30]", bundle.TotalTokens)
	}
}

func TestBuildBriefingContextEpistemicOrder(t *testing.T) {
	resp := yeoul.BriefingResponse{
		MentalModels:       []yeoul.Fact{{ID: "mm1", Predicate: "SYNTHESIZES", ValueText: "standing summary"}},
		KeyFacts:           []yeoul.Fact{{ID: "f1", Predicate: "USES", ValueText: "uses rhiza"}},
		Observations:       []yeoul.Fact{{ID: "o1", Predicate: "OBSERVED", ValueText: "latency improved"}},
		UnpromotedEpisodes: []yeoul.Episode{{ID: "ep1", Kind: "note", Content: "raw note"}},
	}
	bundle := BuildBriefingContext(resp, ContextOptions{MaxBlocks: 10, MaxTokens: 200})
	if len(bundle.Blocks) != 4 {
		t.Fatalf("expected 4 epistemic blocks, got %d", len(bundle.Blocks))
	}
	wantKinds := []string{"mental_model", "key_fact", "observation", "unpromoted_episode"}
	for i, want := range wantKinds {
		if bundle.Blocks[i].Kind != want {
			t.Fatalf("block[%d].Kind = %q, want %q", i, bundle.Blocks[i].Kind, want)
		}
	}
}
