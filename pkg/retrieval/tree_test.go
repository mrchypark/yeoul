package retrieval

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mrchypark/yeoul/pkg/yeoul"
)

func TestExportMemoryTreeDeterministicAndReadOnly(t *testing.T) {
	ctx := context.Background()
	eng, err := yeoul.Open(ctx, yeoul.Config{
		Driver:          yeoul.StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "tree.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	ts := time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)
	ep1, _ := eng.IngestEpisode(ctx, yeoul.EpisodeInput{Kind: "note", Content: "promoted decision", ObservedAt: ts})
	ep2, _ := eng.IngestEpisode(ctx, yeoul.EpisodeInput{Kind: "note", Content: "unpromoted scratch note", ObservedAt: ts})
	_ = ep2

	proj, _ := eng.UpsertEntity(ctx, yeoul.EntityInput{Namespace: "org", Type: "Project", CanonicalName: "Yeoul", Tags: []string{"core"}})
	mm, _ := eng.UpsertEntity(ctx, yeoul.EntityInput{Namespace: "org", Type: "MentalModel", CanonicalName: "Overview"})

	_, _ = eng.AssertFact(ctx, yeoul.FactInput{
		Predicate:            "USES",
		SubjectID:            proj.ID,
		ValueText:            "uses Rhiza v0.55.0",
		SupportingEpisodeIDs: []string{ep1.EpisodeID},
	})
	_, _ = eng.AssertFact(ctx, yeoul.FactInput{
		Predicate:            "SYNTHESIZES",
		SubjectID:            mm.ID,
		ValueText:            "Yeoul is a deterministic temporal memory engine.",
		SupportingEpisodeIDs: []string{ep1.EpisodeID},
	})

	outDir := filepath.Join(t.TempDir(), "exported")
	t.Cleanup(func() {
		_ = filepath.Walk(outDir, func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				_ = os.Chmod(p, 0o644)
			}
			return nil
		})
	})
	res, err := ExportMemoryTree(ctx, eng, outDir, TreeExportOptions{ReadOnlyFiles: true})
	if err != nil {
		t.Fatalf("ExportMemoryTree: %v", err)
	}
	if res.FileCount != 4 {
		t.Fatalf("FileCount = %d (%v), want 4 (index, mental-models, 1 topic, 1 misc month)", res.FileCount, res.Files)
	}
	idxBytes, err := os.ReadFile(filepath.Join(outDir, "index.md"))
	if err != nil {
		t.Fatalf("read index.md: %v", err)
	}
	if !strings.Contains(string(idxBytes), "Yeoul (Project)") || !strings.Contains(string(idxBytes), "2026-11") {
		t.Fatalf("index.md missing expected links:\n%s", string(idxBytes))
	}
	info, err := os.Stat(filepath.Join(outDir, "index.md"))
	if err != nil {
		t.Fatalf("stat index.md: %v", err)
	}
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("index.md mode = %o, want 0444", info.Mode().Perm())
	}
	// Re-exporting over 0444 files must succeed cleanly.
	if _, err := ExportMemoryTree(ctx, eng, outDir, TreeExportOptions{ReadOnlyFiles: true}); err != nil {
		t.Fatalf("re-export over read-only files failed: %v", err)
	}
}
