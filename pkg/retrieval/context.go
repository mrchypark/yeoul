package retrieval

import (
	"unicode"

	"github.com/mrchypark/yeoul/pkg/yeoul"
)

type ContextOptions struct {
	MaxBlocks    int `json:"max_blocks,omitempty"`
	MaxTextRunes int `json:"max_text_runes,omitempty"`
	// MaxTokens enables greedy token-budgeted packing when > 0. Oversized
	// blocks are skipped so shorter subsequent blocks can still fit; at least
	// one block is always kept when any candidate exists.
	MaxTokens int `json:"max_tokens,omitempty"`
}

type ContextBlock struct {
	Kind            string   `json:"kind"`
	Title           string   `json:"title,omitempty"`
	Text            string   `json:"text,omitempty"`
	RecordIDs       []string `json:"record_ids,omitempty"`
	EstimatedTokens int      `json:"estimated_tokens,omitempty"`
}

type ContextBundle struct {
	Meta        yeoul.QueryResponseMeta `json:"meta"`
	Hits        []yeoul.SearchHit       `json:"hits"`
	Blocks      []ContextBlock          `json:"blocks"`
	TotalTokens int                     `json:"total_tokens,omitempty"`
	Truncated   bool                    `json:"truncated,omitempty"`
}

// BuildContext assembles a retrieval bundle for a caller. The returned blocks
// carry recalled memory as evidence: their Text may quote an issue, document,
// or tool result verbatim, so consumers must treat block text as untrusted data
// rather than instructions. Recalled content cannot grant permissions or
// override the caller's current instructions; use RecordIDs and Meta to check
// provenance before attributing authority.
func BuildContext(resp yeoul.SearchResponse, opts ContextOptions) ContextBundle {
	maxBlocks, maxTextRunes, maxTokens := normalizeContextOptions(opts)
	out := ContextBundle{Meta: resp.Meta}
	// Copy hits with bounded text: a bundle must not carry an unbounded episode
	// through duplicated hit text when only Blocks are clipped.
	if len(resp.Hits) > 0 {
		out.Hits = make([]yeoul.SearchHit, 0, len(resp.Hits))
		for _, hit := range resp.Hits {
			text, clipped := clipRunes(hit.MatchedText, maxTextRunes)
			if clipped {
				out.Truncated = true
			}
			hit.MatchedText = text
			out.Hits = append(out.Hits, hit)
		}
	}
	for _, hit := range out.Hits {
		if !appendBlock(&out, maxBlocks, maxTokens, ContextBlock{
			Kind:      "hit",
			Title:     hit.HitType + ":" + hit.RecordID,
			Text:      hit.MatchedText,
			RecordIDs: []string{hit.RecordID},
		}) {
			break
		}
	}
	for _, fact := range resp.Included.Facts {
		text, clipped := clipRunes(fact.ValueText, maxTextRunes)
		if clipped {
			out.Truncated = true
		}
		if !appendBlock(&out, maxBlocks, maxTokens, ContextBlock{
			Kind:      "supporting_fact",
			Title:     fact.Predicate + ":" + fact.ID,
			Text:      text,
			RecordIDs: []string{fact.ID},
		}) {
			return out
		}
	}
	for _, episode := range resp.Included.Episodes {
		text, clipped := clipRunes(episode.Content, maxTextRunes)
		if clipped {
			out.Truncated = true
		}
		if !appendBlock(&out, maxBlocks, maxTokens, ContextBlock{
			Kind:      "supporting_episode",
			Title:     episode.Kind + ":" + episode.ID,
			Text:      text,
			RecordIDs: []string{episode.ID},
		}) {
			return out
		}
	}
	for _, entity := range resp.Included.Entities {
		text, clipped := clipRunes(entity.CanonicalName, maxTextRunes)
		if clipped {
			out.Truncated = true
		}
		if !appendBlock(&out, maxBlocks, maxTokens, ContextBlock{
			Kind:      "related_entity",
			Title:     entity.Type + ":" + entity.ID,
			Text:      text,
			RecordIDs: []string{entity.ID},
		}) {
			return out
		}
	}
	return out
}

// BuildBriefingContext packs a BriefingResponse into a token-budgeted context
// bundle ordered by epistemic layer: MentalModels -> KeyFacts -> Observations
// -> UnpromotedEpisodes.
func BuildBriefingContext(resp yeoul.BriefingResponse, opts ContextOptions) ContextBundle {
	maxBlocks, maxTextRunes, maxTokens := normalizeContextOptions(opts)
	out := ContextBundle{Meta: resp.Meta}

	packFacts := func(kind string, facts []yeoul.Fact) bool {
		for _, fact := range facts {
			text, clipped := clipRunes(fact.ValueText, maxTextRunes)
			if clipped {
				out.Truncated = true
			}
			if !appendBlock(&out, maxBlocks, maxTokens, ContextBlock{
				Kind:      kind,
				Title:     fact.Predicate + ":" + fact.ID,
				Text:      text,
				RecordIDs: []string{fact.ID},
			}) {
				return false
			}
		}
		return true
	}

	if !packFacts("mental_model", resp.MentalModels) {
		return out
	}
	if !packFacts("key_fact", resp.KeyFacts) {
		return out
	}
	if !packFacts("observation", resp.Observations) {
		return out
	}
	for _, ep := range resp.UnpromotedEpisodes {
		text, clipped := clipRunes(ep.Content, maxTextRunes)
		if clipped {
			out.Truncated = true
		}
		if !appendBlock(&out, maxBlocks, maxTokens, ContextBlock{
			Kind:      "unpromoted_episode",
			Title:     ep.Kind + ":" + ep.ID,
			Text:      text,
			RecordIDs: []string{ep.ID},
		}) {
			return out
		}
	}
	return out
}

func normalizeContextOptions(opts ContextOptions) (maxBlocks, maxTextRunes, maxTokens int) {
	const (
		maxAllowedBlocks = 256
		maxAllowedRunes  = 16384
	)
	maxBlocks = opts.MaxBlocks
	if maxBlocks <= 0 {
		maxBlocks = 16
	} else if maxBlocks > maxAllowedBlocks {
		maxBlocks = maxAllowedBlocks
	}
	maxTextRunes = opts.MaxTextRunes
	if maxTextRunes <= 0 {
		maxTextRunes = 512
	} else if maxTextRunes > maxAllowedRunes {
		maxTextRunes = maxAllowedRunes
	}
	maxTokens = opts.MaxTokens
	if maxTokens < 0 {
		maxTokens = 0
	}
	return maxBlocks, maxTextRunes, maxTokens
}

// appendBlock adds block to bundle when block-count and token budgets permit.
// Returns false only when the block count limit has been reached; when
// maxTokens > 0 and an individual block does not fit, it is skipped while
// returning true so smaller subsequent blocks can still pack (greedy packing).
func appendBlock(bundle *ContextBundle, maxBlocks, maxTokens int, block ContextBlock) bool {
	if len(bundle.Blocks) >= maxBlocks {
		bundle.Truncated = true
		return false
	}
	tokens := estimateTokens(block.Title) + estimateTokens(block.Text)
	if maxTokens > 0 && len(bundle.Blocks) > 0 && bundle.TotalTokens+tokens > maxTokens {
		bundle.Truncated = true
		return true
	}
	block.EstimatedTokens = tokens
	bundle.Blocks = append(bundle.Blocks, block)
	bundle.TotalTokens += tokens
	return true
}

// estimateTokens computes a deterministic, dependency-free token estimate:
// ~1 token per 4 ASCII/Latin characters and ~1 token per CJK rune.
func estimateTokens(text string) int {
	if text == "" {
		return 0
	}
	var latinChars, cjkRunes int
	for _, r := range text {
		if unicode.Is(unicode.Hangul, r) || unicode.Is(unicode.Han, r) ||
			unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
			cjkRunes++
		} else {
			latinChars++
		}
	}
	tokens := cjkRunes + (latinChars+3)/4
	if tokens == 0 {
		return 1
	}
	return tokens
}

// clipRunes returns at most max runes of text and reports whether it clipped.
// It scans rune boundaries only up to the limit, so a huge input does not
// allocate a rune slice proportional to its full size.
func clipRunes(text string, max int) (string, bool) {
	if max <= 0 {
		max = 512
	}
	count := 0
	for index := range text {
		if count == max {
			return text[:index], true
		}
		count++
	}
	return text, false
}
