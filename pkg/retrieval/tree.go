package retrieval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/mrchypark/yeoul/pkg/yeoul"
)

type TreeExportOptions struct {
	SpaceID       string
	ReadOnlyFiles bool
}

type TreeExportResult struct {
	OutputDir string   `json:"output_dir"`
	FileCount int      `json:"file_count"`
	Files     []string `json:"files"`
}

// ExportMemoryTree deterministically projects active memory from eng into a
// grep/rg-friendly Markdown folder hierarchy (index.md, mental-models.md,
// topics/<entity>.md, and misc/<YYYY-MM>.md) with zero LLM calls. Stale
// previously exported .md files in topics/, misc/, and mental-models.md are
// pruned on re-export.
func ExportMemoryTree(ctx context.Context, eng yeoul.Engine, outDir string, opts TreeExportOptions) (*TreeExportResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(outDir) == "" {
		return nil, fmt.Errorf("output directory is required")
	}
	snap, err := yeoul.Snapshot(ctx, eng)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spaceID := strings.TrimSpace(opts.SpaceID)
	if spaceID == "" {
		spaceID = "default"
	}

	if err := ensureNotSymlink(outDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(outDir, "topics"), 0o755); err != nil {
		return nil, err
	}
	if err := ensureNotSymlink(filepath.Join(outDir, "topics")); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(outDir, "misc"), 0o755); err != nil {
		return nil, err
	}
	if err := ensureNotSymlink(filepath.Join(outDir, "misc")); err != nil {
		return nil, err
	}

	canonicalID := func(id string) string {
		cur := id
		seen := make(map[string]struct{}, 4)
		for cur != "" {
			if _, loop := seen[cur]; loop {
				break
			}
			seen[cur] = struct{}{}
			ent, ok := snap.Entities[cur]
			if !ok {
				break
			}
			dup, _ := ent.Metadata["duplicate_of"].(string)
			if dup == "" {
				break
			}
			cur = dup
		}
		return cur
	}

	entities := make(map[string]yeoul.Entity)
	for id, ent := range snap.Entities {
		if normalizeSpace(ent.SpaceID) != spaceID {
			continue
		}
		if dup, _ := ent.Metadata["duplicate_of"].(string); dup != "" {
			continue
		}
		entities[id] = ent
	}

	factsByEntity := make(map[string][]yeoul.Fact)
	promotedEpisodes := make(map[string]struct{})
	var mentalModels, observations []yeoul.Fact
	for _, fact := range snap.Facts {
		if normalizeSpace(fact.SpaceID) != spaceID || fact.Status != "active" {
			continue
		}
		for _, epID := range fact.SupportingEpisodeIDs {
			promotedEpisodes[epID] = struct{}{}
		}
		subjID := canonicalID(fact.SubjectID)
		subj, hasSubj := entities[subjID]
		switch {
		case (hasSubj && strings.EqualFold(subj.Type, "MentalModel")) || strings.EqualFold(fact.Predicate, "SYNTHESIZES"):
			mentalModels = append(mentalModels, fact)
		case (hasSubj && strings.EqualFold(subj.Type, "Observation")) || strings.EqualFold(fact.Predicate, "OBSERVED"):
			observations = append(observations, fact)
		default:
			if hasSubj {
				factsByEntity[subjID] = append(factsByEntity[subjID], fact)
			}
		}
	}

	episodesByEntity := make(map[string][]yeoul.Episode)
	miscByMonth := make(map[string][]yeoul.Episode)
	for _, ep := range snap.Episodes {
		if normalizeSpace(ep.SpaceID) != spaceID {
			continue
		}
		seenCanon := make(map[string]struct{}, len(ep.MentionedEntityIDs))
		for _, entID := range ep.MentionedEntityIDs {
			canon := canonicalID(entID)
			if _, dup := seenCanon[canon]; dup {
				continue
			}
			seenCanon[canon] = struct{}{}
			if _, ok := entities[canon]; ok {
				episodesByEntity[canon] = append(episodesByEntity[canon], ep)
			}
		}
		if _, promoted := promotedEpisodes[ep.ID]; !promoted {
			ts := ep.ObservedAt
			if ts.IsZero() {
				ts = ep.IngestedAt
			}
			month := "undated"
			if !ts.IsZero() {
				month = ts.UTC().Format("2006-01")
			}
			miscByMonth[month] = append(miscByMonth[month], ep)
		}
	}

	formatFactBody := func(f yeoul.Fact) string {
		val := singleLine(f.ValueText)
		if f.ObjectID != "" {
			objID := canonicalID(f.ObjectID)
			objLabel := objID
			if objEnt, ok := entities[objID]; ok && objEnt.CanonicalName != "" {
				objLabel = fmt.Sprintf("%s (%s)", singleLine(objEnt.CanonicalName), objID)
			}
			if val == "" {
				return "-> " + objLabel
			}
			return fmt.Sprintf("-> %s: %s", objLabel, val)
		}
		return val
	}

	writtenSet := make(map[string]struct{})
	var written []string
	writeMD := func(relPath, content string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		full := filepath.Join(outDir, relPath)
		if info, err := os.Lstat(full); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to overwrite symlink %s", relPath)
			}
			if err := os.Chmod(full, 0o644); err != nil {
				return err
			}
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			return err
		}
		if opts.ReadOnlyFiles {
			if err := os.Chmod(full, 0o444); err != nil {
				return err
			}
		}
		cleanRel := filepath.ToSlash(relPath)
		writtenSet[cleanRel] = struct{}{}
		written = append(written, cleanRel)
		return nil
	}

	// 1. mental-models.md
	sortFactsForTree(mentalModels)
	sortFactsForTree(observations)
	if len(mentalModels) > 0 || len(observations) > 0 {
		var b strings.Builder
		b.WriteString("---\nkind: mental_models\nspace_id: " + yamlQuote(spaceID) + "\n---\n\n")
		b.WriteString("# Mental Models & Observations\n\n")
		if len(mentalModels) > 0 {
			b.WriteString("## Mental Models\n\n")
			for _, f := range mentalModels {
				fmt.Fprintf(&b, "- **[%s]** `%s`: %s _(proof: %d)_\n", f.ID, f.Predicate, formatFactBody(f), len(f.SupportingEpisodeIDs))
			}
			b.WriteByte('\n')
		}
		if len(observations) > 0 {
			b.WriteString("## Observations\n\n")
			for _, f := range observations {
				fmt.Fprintf(&b, "- **[%s]** `%s`: %s _(proof: %d)_\n", f.ID, f.Predicate, formatFactBody(f), len(f.SupportingEpisodeIDs))
			}
		}
		if err := writeMD("mental-models.md", b.String()); err != nil {
			return nil, err
		}
	}

	// 2. topics/<entity>.md
	entityIDs := make([]string, 0, len(entities))
	for id := range entities {
		if len(factsByEntity[id]) > 0 || len(episodesByEntity[id]) > 0 {
			entityIDs = append(entityIDs, id)
		}
	}
	sort.Strings(entityIDs)
	topicLinks := make([]string, 0, len(entityIDs))
	for _, id := range entityIDs {
		ent := entities[id]
		facts := factsByEntity[id]
		eps := episodesByEntity[id]
		sortFactsForTree(facts)
		sortEpisodesForTree(eps)

		rel := filepath.Join("topics", entityFilename(ent))
		var b strings.Builder
		b.WriteString("---\n")
		b.WriteString("id: " + yamlQuote(ent.ID) + "\n")
		b.WriteString("type: " + yamlQuote(ent.Type) + "\n")
		if ent.Namespace != "" {
			b.WriteString("namespace: " + yamlQuote(ent.Namespace) + "\n")
		}
		b.WriteString("canonical_name: " + yamlQuote(ent.CanonicalName) + "\n")
		if len(ent.Tags) > 0 {
			b.WriteString("tags: [" + strings.Join(quoteSlice(ent.Tags), ", ") + "]\n")
		}
		b.WriteString("---\n\n")
		fmt.Fprintf(&b, "# %s (%s)\n\n", singleLine(ent.CanonicalName), singleLine(ent.Type))
		if len(ent.Aliases) > 0 {
			cleanAliases := make([]string, len(ent.Aliases))
			for i, a := range ent.Aliases {
				cleanAliases[i] = singleLine(a)
			}
			fmt.Fprintf(&b, "Aliases: %s\n\n", strings.Join(cleanAliases, ", "))
		}
		if len(facts) > 0 {
			b.WriteString("## Active Facts\n\n")
			for _, f := range facts {
				fmt.Fprintf(&b, "- **[%s]** `%s`: %s _(proof: %d)_\n", f.ID, f.Predicate, formatFactBody(f), len(f.SupportingEpisodeIDs))
			}
			b.WriteByte('\n')
		}
		if len(eps) > 0 {
			b.WriteString("## Mentioned Episodes\n\n")
			for _, ep := range eps {
				fmt.Fprintf(&b, "- **[%s]** (%s): %s\n", ep.ID, singleLine(ep.Kind), singleLine(ep.Content))
			}
		}
		if err := writeMD(rel, b.String()); err != nil {
			return nil, err
		}
		linkLabel := escapeMarkdownLinkText(fmt.Sprintf("%s (%s)", singleLine(ent.CanonicalName), singleLine(ent.Type)))
		topicLinks = append(topicLinks, fmt.Sprintf("- [%s](%s) — %d facts, %d episodes", linkLabel, filepath.ToSlash(rel), len(facts), len(eps)))
	}

	// 3. misc/<YYYY-MM>.md
	months := make([]string, 0, len(miscByMonth))
	for m := range miscByMonth {
		months = append(months, m)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(months)))
	miscLinks := make([]string, 0, len(months))
	for _, month := range months {
		eps := miscByMonth[month]
		sortEpisodesForTree(eps)
		rel := filepath.Join("misc", month+".md")
		var b strings.Builder
		b.WriteString("---\nkind: unpromoted_episodes\nmonth: " + yamlQuote(month) + "\n---\n\n")
		fmt.Fprintf(&b, "# Unpromoted Episodes (%s)\n\n", month)
		for _, ep := range eps {
			fmt.Fprintf(&b, "- **[%s]** (%s): %s\n", ep.ID, singleLine(ep.Kind), singleLine(ep.Content))
		}
		if err := writeMD(rel, b.String()); err != nil {
			return nil, err
		}
		miscLinks = append(miscLinks, fmt.Sprintf("- [%s](%s) — %d episodes", month, filepath.ToSlash(rel), len(eps)))
	}

	// 4. index.md
	var idx strings.Builder
	idx.WriteString("---\nkind: index\nspace_id: " + yamlQuote(spaceID) + "\n---\n\n")
	fmt.Fprintf(&idx, "# Yeoul Memory Tree (%s)\n\n", singleLine(spaceID))
	if len(mentalModels) > 0 || len(observations) > 0 {
		fmt.Fprintf(&idx, "- [Mental Models & Observations](mental-models.md) — %d mental models, %d observations\n\n", len(mentalModels), len(observations))
	}
	if len(topicLinks) > 0 {
		idx.WriteString("## Topics\n\n")
		idx.WriteString(strings.Join(topicLinks, "\n") + "\n\n")
	}
	if len(miscLinks) > 0 {
		idx.WriteString("## Unpromoted Episodes\n\n")
		idx.WriteString(strings.Join(miscLinks, "\n") + "\n")
	}
	if err := writeMD("index.md", idx.String()); err != nil {
		return nil, err
	}

	// 5. Prune stale previously exported .md files in topics/, misc/, and mental-models.md.
	if err := pruneStaleTreeFiles(ctx, outDir, writtenSet); err != nil {
		return nil, err
	}

	sort.Strings(written)
	return &TreeExportResult{
		OutputDir: outDir,
		FileCount: len(written),
		Files:     written,
	}, nil
}

func ensureNotSymlink(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to operate on symlink %s", path)
	}
	return nil
}

func pruneStaleTreeFiles(ctx context.Context, outDir string, keep map[string]struct{}) error {
	removeFile := func(full string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Lstat(full)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to prune symlink %s", full)
		}
		_ = os.Chmod(full, 0o644)
		return os.Remove(full)
	}
	if _, ok := keep["mental-models.md"]; !ok {
		mmPath := filepath.Join(outDir, "mental-models.md")
		if _, err := os.Lstat(mmPath); err == nil {
			if err := removeFile(mmPath); err != nil {
				return err
			}
		}
	}
	for _, sub := range []string{"topics", "misc"} {
		dir := filepath.Join(outDir, sub)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
				continue
			}
			rel := sub + "/" + entry.Name()
			if _, ok := keep[rel]; !ok {
				if err := removeFile(filepath.Join(dir, entry.Name())); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func normalizeSpace(s string) string {
	if strings.TrimSpace(s) == "" {
		return "default"
	}
	return s
}

func entityFilename(ent yeoul.Entity) string {
	slug := slugify(ent.Type + "-" + ent.CanonicalName)
	sum := sha256.Sum256([]byte(ent.ID))
	return fmt.Sprintf("%s-%s.md", slug, hex.EncodeToString(sum[:6]))
}

func slugify(s string) string {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "entity"
	}
	return out
}

func sortFactsForTree(facts []yeoul.Fact) {
	sort.SliceStable(facts, func(i, j int) bool {
		if len(facts[i].SupportingEpisodeIDs) != len(facts[j].SupportingEpisodeIDs) {
			return len(facts[i].SupportingEpisodeIDs) > len(facts[j].SupportingEpisodeIDs)
		}
		return facts[i].ID < facts[j].ID
	})
}

func sortEpisodesForTree(eps []yeoul.Episode) {
	sort.SliceStable(eps, func(i, j int) bool {
		ti := eps[i].ObservedAt
		if ti.IsZero() {
			ti = eps[i].IngestedAt
		}
		tj := eps[j].ObservedAt
		if tj.IsZero() {
			tj = eps[j].IngestedAt
		}
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return eps[i].ID < eps[j].ID
	})
}

func singleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func escapeMarkdownLinkText(s string) string {
	replacer := strings.NewReplacer("[", `\[`, "]", `\]`)
	return replacer.Replace(s)
}

func yamlQuote(s string) string {
	return fmt.Sprintf("%q", s)
}

func quoteSlice(items []string) []string {
	out := make([]string, len(items))
	for i, s := range items {
		out[i] = yamlQuote(s)
	}
	return out
}
