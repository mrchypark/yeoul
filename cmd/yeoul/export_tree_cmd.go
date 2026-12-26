package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/mrchypark/yeoul/pkg/retrieval"
)

func (c cli) runExportTree(ctx context.Context, args []string) error {
	usage := strings.TrimSpace(`
Usage:
  yeoul export-tree --db PATH --out DIR [--space ID] [--read-only-files] [--json]
`)
	fs := newFlagSet("export-tree")
	var dbPath, outDir, spaceID string
	var readOnlyFiles, jsonOut bool
	fs.StringVar(&dbPath, "db", "", "database path")
	fs.StringVar(&outDir, "out", "", "output directory for Markdown tree")
	fs.StringVar(&spaceID, "space", "", "space id (default: default)")
	fs.BoolVar(&readOnlyFiles, "read-only-files", false, "write exported .md files with 0444 permissions")
	fs.BoolVar(&jsonOut, "json", false, "emit JSON output")
	handled, err := parseFlagSet(fs, usage, args, c.stdout)
	if err != nil {
		return err
	}
	if handled {
		return nil
	}
	if fs.NArg() != 0 || strings.TrimSpace(dbPath) == "" || strings.TrimSpace(outDir) == "" {
		return &usageError{message: usage}
	}

	eng, err := openReadEngine(ctx, dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = eng.Close(ctx) }()

	result, err := retrieval.ExportMemoryTree(ctx, eng, outDir, retrieval.TreeExportOptions{
		SpaceID:       spaceID,
		ReadOnlyFiles: readOnlyFiles,
	})
	if err != nil {
		return err
	}
	if jsonOut {
		return writeJSON(c.stdout, result)
	}
	_, err = fmt.Fprintf(c.stdout, "exported %d files to %s\n", result.FileCount, result.OutputDir)
	return err
}
