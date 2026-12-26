package yeoul

import (
	"context"
	"errors"
	"math"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	lstore "github.com/mrchypark/yeoul/internal/storage/lattice"
)

func (e *engine) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	query := strings.TrimSpace(strings.ToLower(req.QueryText))
	if query == "" {
		return nil, errorf(ErrInputInvalid, "query_text is required", map[string]any{"field": "query_text"}, nil)
	}

	types := req.Types
	if len(types) == 0 {
		types = []string{"fact", "episode", "entity"}
	}
	mode := req.Mode
	if mode == "" {
		mode = SearchModeHybrid
	}
	switch mode {
	case SearchModeHybrid, SearchModeKeyword, SearchModeSemantic, SearchModeFullText:
	default:
		return nil, errorf(ErrInputInvalid, "unsupported search mode", map[string]any{"mode": mode}, nil)
	}
	if mode == SearchModeFullText && req.Temporal.AsOf != nil {
		return nil, errorf(ErrNotSupported, "fulltext search does not support as_of; use keyword or hybrid mode", nil, nil)
	}
	if err := validateSearchRanking(mode, req.Ranking, req.AnchorIDs); err != nil {
		return nil, err
	}
	if err := validateScopeTags(req.Scope); err != nil {
		return nil, err
	}
	offset, err := decodeCursor(req.Page.Cursor)
	if err != nil {
		return nil, err
	}

	e.mu.RLock()
	defer e.mu.RUnlock()
	if err := e.poisonedErrorLocked(); err != nil {
		return nil, err
	}
	useRRF := mode == SearchModeHybrid && req.Ranking != nil && (req.Ranking.Rerank == SearchRerankRRF || len(req.Ranking.ArmBoosts) > 0)
	nativeScores := map[string]float64(nil)
	if mode == SearchModeFullText {
		store, ok := e.store.(nativeFullTextStore)
		if !ok {
			return nil, errorf(ErrNotSupported, "fulltext search requires a native index or predicate supported by the selected storage driver", nil, nil)
		}
		nativeScores, err = store.SearchCandidates(ctx, query, map[string]int{
			"Fact":    len(e.facts),
			"Episode": len(e.episodes),
			"Entity":  len(e.entities),
		})
		if errors.Is(err, lstore.ErrSearchIndexUnavailable) {
			return nil, errorf(ErrNotSupported, "fulltext search index is unavailable; open the database writable to build it", nil, err)
		}
		if err != nil {
			return nil, errorf(ErrStorageFailed, "query native fulltext index", nil, err)
		}
	} else if useRRF && req.Temporal.AsOf == nil {
		if store, ok := e.store.(nativeFullTextStore); ok {
			if scores, ftsErr := store.SearchCandidates(ctx, query, map[string]int{
				"Fact":    len(e.facts),
				"Episode": len(e.episodes),
				"Entity":  len(e.entities),
			}); ftsErr == nil {
				nativeScores = scores
			}
		}
	}
	spaceID := normalizeSpaceID(req.Meta.SpaceID)
	index := newTemporalIndex(e)
	anchorIDs := e.canonicalEntityIDsAtLocked(req.AnchorIDs, req.Temporal, index)

	hits := make([]SearchHit, 0)
	graphSeeds := map[string]float64{}
	seenHits := map[string]bool{}
	var stats *sparseCorpusStats
	if mode != SearchModeKeyword && mode != SearchModeFullText {
		stats = e.searchCorpusStats(types, req, spaceID, index)
	}

	if slices.Contains(types, "fact") {
		for id, fact := range e.facts {
			if mode == SearchModeFullText && !hasNativeSearchCandidate(nativeScores, "Fact", id) {
				continue
			}
			factRecord := e.factVersionAt(fact, req.Temporal, index)
			if factRecord == nil || factRecord.SpaceID != spaceID || !e.matchesScopeForFact(*factRecord, req.Scope, req.Temporal, index) {
				continue
			}
			if len(req.Predicates) > 0 && !slices.Contains(req.Predicates, factRecord.Predicate) {
				continue
			}
			subjectID := e.canonicalEntityIDAtLocked(factRecord.SubjectID, req.Temporal, index)
			objectID := e.canonicalEntityIDAtLocked(factRecord.ObjectID, req.Temporal, index)
			anchorMatched := matchesAnchors(anchorIDs, append([]string{factRecord.ID, subjectID, objectID}, factRecord.SupportingEpisodeIDs...)...)
			if len(req.AnchorIDs) > 0 && !anchorMatched {
				continue
			}
			text := e.factSearchTextLocked(*factRecord, req.Temporal, index)
			matched, baseScore, reason := matchSearchCandidate(mode, query, text, factRecord.ID, "Fact", stats, nativeScores)
			if !matched && useRRF && hasNativeSearchCandidate(nativeScores, "Fact", id) {
				matched = true
				baseScore = nativeScores[nativeSearchCandidateKey("Fact", id)]
				reason = "native_fulltext"
			}
			if matched {
				score := baseScore + 0.4
				reasons := []string{reason}
				if anchorMatched && len(req.AnchorIDs) > 0 {
					score += 0.15
					reasons = append(reasons, "anchor_match")
				}
				if len(req.Predicates) > 0 {
					score += 0.1
					reasons = append(reasons, "predicate_filter")
				}
				hits = append(hits, SearchHit{
					HitID:       "hit_" + factRecord.ID,
					HitType:     "fact",
					RecordID:    factRecord.ID,
					Score:       score,
					MatchedText: factRecord.ValueText,
					Reasons:     reasons,
				})
				seenHits["fact:"+factRecord.ID] = true
				addGraphSeeds(graphSeeds, score, factRecord.ID, subjectID, objectID)
				addGraphSeeds(graphSeeds, score, factRecord.SupportingEpisodeIDs...)
			}
		}
	}
	if slices.Contains(types, "episode") {
		for id, episode := range e.episodes {
			if mode == SearchModeFullText && !hasNativeSearchCandidate(nativeScores, "Episode", id) {
				continue
			}
			if episode.SpaceID != spaceID || !e.episodeVisibleAt(episode, req.Temporal) || !matchesScopeForEpisode(episode, req.Scope, e.sources) {
				continue
			}
			if len(req.Predicates) > 0 {
				continue
			}
			mentioned := e.canonicalEntityIDsAtLocked(episode.MentionedEntityIDs, req.Temporal, index)
			anchorMatched := matchesAnchors(anchorIDs, append([]string{episode.ID, episode.SourceID}, mentioned...)...)
			if len(req.AnchorIDs) > 0 && !anchorMatched {
				continue
			}
			matched, baseScore, reason := matchSearchCandidate(mode, query, strings.ToLower(episode.Content), episode.ID, "Episode", stats, nativeScores)
			if !matched && useRRF && hasNativeSearchCandidate(nativeScores, "Episode", id) {
				matched = true
				baseScore = nativeScores[nativeSearchCandidateKey("Episode", id)]
				reason = "native_fulltext"
			}
			if matched {
				score := baseScore + 0.2
				reasons := []string{reason}
				if anchorMatched && len(req.AnchorIDs) > 0 {
					score += 0.15
					reasons = append(reasons, "anchor_match")
				}
				hits = append(hits, SearchHit{
					HitID:       "hit_" + episode.ID,
					HitType:     "episode",
					RecordID:    episode.ID,
					Score:       score,
					MatchedText: episode.Content,
					Reasons:     reasons,
				})
				seenHits["episode:"+episode.ID] = true
				addGraphSeeds(graphSeeds, score, episode.ID, episode.SourceID)
				addGraphSeeds(graphSeeds, score, mentioned...)
			}
		}
	}
	if slices.Contains(types, "entity") {
		for id, entity := range e.entities {
			if mode == SearchModeFullText && !hasNativeSearchCandidate(nativeScores, "Entity", id) {
				continue
			}
			entityRecord := e.entityVersionAt(entity, req.Temporal, index)
			if entityRecord == nil || entityRecord.SpaceID != spaceID || !matchesEntityType(*entityRecord, req.Scope.EntityTypes) || !matchesScopeTags(entityRecord.Tags, req.Scope) {
				continue
			}
			if entityMarkedDuplicate(*entityRecord) {
				continue
			}
			if len(req.Predicates) > 0 {
				continue
			}
			anchorMatched := matchesAnchors(anchorIDs, entityRecord.ID)
			if len(req.AnchorIDs) > 0 && !anchorMatched {
				continue
			}
			text := strings.ToLower(entityRecord.CanonicalName + " " + strings.Join(entityRecord.Aliases, " "))
			matched, baseScore, reason := matchSearchCandidate(mode, query, text, entityRecord.ID, "Entity", stats, nativeScores)
			if !matched && useRRF && hasNativeSearchCandidate(nativeScores, "Entity", id) {
				matched = true
				baseScore = nativeScores[nativeSearchCandidateKey("Entity", id)]
				reason = "native_fulltext"
			}
			if matched {
				score := baseScore
				reasons := []string{reason}
				if anchorMatched && len(req.AnchorIDs) > 0 {
					score += 0.15
					reasons = append(reasons, "anchor_match")
				}
				hits = append(hits, SearchHit{
					HitID:       "hit_" + entity.ID,
					HitType:     "entity",
					RecordID:    entityRecord.ID,
					Score:       score,
					MatchedText: entityRecord.CanonicalName,
					Reasons:     reasons,
				})
				seenHits["entity:"+entityRecord.ID] = true
				addGraphSeeds(graphSeeds, score, entityRecord.ID)
			}
		}
	}
	if mode != SearchModeKeyword && mode != SearchModeFullText && slices.Contains(types, "fact") && len(graphSeeds) > 0 {
		maxHops := defaultGraphHops
		maxFanout := 0
		if req.Ranking != nil {
			if req.Ranking.GraphHops > 0 {
				maxHops = req.Ranking.GraphHops
			}
			maxFanout = req.Ranking.MaxPerNodeFanout
		}
		currentSeeds := graphSeeds
		for hop := 1; hop <= maxHops && len(currentSeeds) > 0; hop++ {
			nextSeeds := map[string]float64{}
			fanoutUsed := map[string]int{}
			// Deterministic iteration order when hub fanout cap is active.
			factIDs := make([]string, 0, len(e.facts))
			for id := range e.facts {
				factIDs = append(factIDs, id)
			}
			if maxFanout > 0 {
				sort.Strings(factIDs)
			}
			reason := "graph_expansion"
			if hop > 1 {
				reason = "graph_expansion_bfs"
			}
			for _, id := range factIDs {
				fact := e.facts[id]
				factRecord := e.factVersionAt(fact, req.Temporal, index)
				if factRecord == nil || seenHits["fact:"+factRecord.ID] || factRecord.SpaceID != spaceID || !e.matchesScopeForFact(*factRecord, req.Scope, req.Temporal, index) {
					continue
				}
				if len(req.Predicates) > 0 && !slices.Contains(req.Predicates, factRecord.Predicate) {
					continue
				}
				score, bestSeed := e.graphExpansionScoreWithSeedLocked(currentSeeds, *factRecord, req.Temporal, index, fanoutUsed, maxFanout)
				if score <= 0 {
					continue
				}
				if maxFanout > 0 && bestSeed != "" {
					fanoutUsed[bestSeed]++
				}
				hits = append(hits, SearchHit{
					HitID:       "hit_" + factRecord.ID,
					HitType:     "fact",
					RecordID:    factRecord.ID,
					Score:       score,
					MatchedText: factRecord.ValueText,
					Reasons:     []string{reason},
				})
				seenHits["fact:"+factRecord.ID] = true
				if hop < maxHops {
					addGraphSeeds(nextSeeds, score, factRecord.ID, e.canonicalEntityIDAtLocked(factRecord.SubjectID, req.Temporal, index), e.canonicalEntityIDAtLocked(factRecord.ObjectID, req.Temporal, index))
					addGraphSeeds(nextSeeds, score, factRecord.SupportingEpisodeIDs...)
				}
			}
			currentSeeds = nextSeeds
		}
	}

	if useRRF && len(hits) > 0 {
		lexicalRank := make([]SearchHit, 0, len(hits))
		ftsRank := make([]SearchHit, 0, len(hits))
		graphRank := make([]SearchHit, 0, len(hits))
		for _, h := range hits {
			isGraph := slices.Contains(h.Reasons, "graph_expansion") || slices.Contains(h.Reasons, "graph_expansion_bfs")
			if isGraph {
				graphRank = append(graphRank, h)
			} else if !slices.Contains(h.Reasons, "native_fulltext") {
				lexicalRank = append(lexicalRank, h)
			}
			label := hitTypeToNativeLabel(h.HitType)
			if label != "" && hasNativeSearchCandidate(nativeScores, label, h.RecordID) {
				fh := h
				fh.Score = nativeScores[nativeSearchCandidateKey(label, h.RecordID)]
				ftsRank = append(ftsRank, fh)
			}
		}
		orderHitKeys := func(list []SearchHit) []string {
			sort.SliceStable(list, func(i, j int) bool {
				if list[i].Score == list[j].Score {
					return list[i].RecordID < list[j].RecordID
				}
				return list[i].Score > list[j].Score
			})
			keys := make([]string, len(list))
			for i, h := range list {
				keys[i] = h.HitType + ":" + h.RecordID
			}
			return keys
		}
		arms := map[string][]string{
			"lexical": orderHitKeys(lexicalRank),
			"fts":     orderHitKeys(ftsRank),
			"graph":   orderHitKeys(graphRank),
		}
		rrfScores := rankSpaceRRF(arms, req.Ranking.ArmBoosts)
		for i := range hits {
			h := &hits[i]
			key := h.HitType + ":" + h.RecordID
			base := rrfScores[key]
			switch h.HitType {
			case "fact":
				base += 0.4
			case "episode":
				base += 0.2
			}
			if slices.Contains(h.Reasons, "anchor_match") {
				base += 0.15
			}
			if slices.Contains(h.Reasons, "predicate_filter") {
				base += 0.1
			}
			h.Score = base
			h.Reasons = append(h.Reasons, "rrf_fusion")
		}
	}

	e.applySignalBoostsLocked(hits, req.Ranking, req.Temporal, index)

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score == hits[j].Score {
			return hits[i].RecordID < hits[j].RecordID
		}
		return hits[i].Score > hits[j].Score
	})

	hits = e.applyRerankerLocked(hits, req, spaceID, index)

	if req.MinScore != nil {
		filtered := hits[:0]
		for _, h := range hits {
			if h.Score >= *req.MinScore {
				filtered = append(filtered, h)
			}
		}
		hits = filtered
	}

	hitsPage, nextCursor, err := paginate(hits, offset, req.Page.Limit)
	if err != nil {
		return nil, err
	}

	response := &SearchResponse{
		Meta: newQueryMeta(req.Meta.SpaceID, e.now()),
		Hits: hitsPage,
	}
	response.Meta.NextCursor = nextCursor
	response.Included = e.assembleIncludes(req.Include, req.Scope, req.Temporal, hitsPage, spaceID, index)
	return response, nil
}

func matchSearchCandidate(mode SearchMode, query, text, id, label string, stats *sparseCorpusStats, nativeScores map[string]float64) (bool, float64, string) {
	if mode == SearchModeFullText {
		score, ok := nativeScores[nativeSearchCandidateKey(label, id)]
		return ok, score, "native_fulltext"
	}
	return matchSearchWithStats(mode, query, text, stats)
}

func hasNativeSearchCandidate(candidates map[string]float64, label, id string) bool {
	_, ok := candidates[nativeSearchCandidateKey(label, id)]
	return ok
}

func nativeSearchCandidateKey(label, id string) string {
	return label + "\x00" + id
}

type sparseCorpusStats struct {
	DocCount int
	DF       map[string]int
}

func (e *engine) searchCorpusStats(types []string, req SearchRequest, spaceID string, index *temporalIndex) *sparseCorpusStats {
	anchorIDs := e.canonicalEntityIDsAtLocked(req.AnchorIDs, req.Temporal, index)
	stats := &sparseCorpusStats{DF: map[string]int{}}
	observe := func(text string) {
		tokens := tokenize(text)
		if len(tokens) == 0 {
			return
		}
		stats.DocCount++
		for _, token := range tokens {
			stats.DF[token]++
		}
	}
	if slices.Contains(types, "fact") {
		for _, fact := range e.facts {
			factRecord := e.factVersionAt(fact, req.Temporal, index)
			if factRecord == nil || factRecord.SpaceID != spaceID || !e.matchesScopeForFact(*factRecord, req.Scope, req.Temporal, index) {
				continue
			}
			if len(req.Predicates) > 0 && !slices.Contains(req.Predicates, factRecord.Predicate) {
				continue
			}
			if len(anchorIDs) > 0 && !matchesAnchors(anchorIDs, append([]string{factRecord.ID, e.canonicalEntityIDAtLocked(factRecord.SubjectID, req.Temporal, index), e.canonicalEntityIDAtLocked(factRecord.ObjectID, req.Temporal, index)}, factRecord.SupportingEpisodeIDs...)...) {
				continue
			}
			observe(e.factSearchTextLocked(*factRecord, req.Temporal, index))
		}
	}
	if slices.Contains(types, "episode") && len(req.Predicates) == 0 {
		for _, episode := range e.episodes {
			if episode.SpaceID != spaceID || !e.episodeVisibleAt(episode, req.Temporal) || !matchesScopeForEpisode(episode, req.Scope, e.sources) {
				continue
			}
			if len(anchorIDs) > 0 && !matchesAnchors(anchorIDs, append([]string{episode.ID, episode.SourceID}, e.canonicalEntityIDsAtLocked(episode.MentionedEntityIDs, req.Temporal, index)...)...) {
				continue
			}
			observe(episode.Content)
		}
	}
	if slices.Contains(types, "entity") && len(req.Predicates) == 0 {
		for _, entity := range e.entities {
			entityRecord := e.entityVersionAt(entity, req.Temporal, index)
			if entityRecord == nil || entityRecord.SpaceID != spaceID || !matchesEntityType(*entityRecord, req.Scope.EntityTypes) || !matchesScopeTags(entityRecord.Tags, req.Scope) || entityMarkedDuplicate(*entityRecord) {
				continue
			}
			if len(anchorIDs) > 0 && !matchesAnchors(anchorIDs, entityRecord.ID) {
				continue
			}
			observe(entityRecord.CanonicalName + " " + strings.Join(entityRecord.Aliases, " "))
		}
	}
	if stats.DocCount == 0 {
		return nil
	}
	return stats
}

func matchesEntityType(entity Entity, types []string) bool {
	return len(types) == 0 || slices.Contains(types, entity.Type)
}

// RecordSearchText returns the canonical, lowercased text a search matches a
// record against. Core search and derived indexes must share this text so
// keyword and semantic decisions agree across backends.
func RecordSearchText(record any) string {
	switch value := record.(type) {
	case *Fact:
		return strings.ToLower(value.ValueText + " " + value.Predicate + " " + value.SubjectID + " " + value.ObjectID)
	case *Episode:
		return strings.ToLower(value.Content)
	case *Entity:
		return strings.ToLower(value.CanonicalName + " " + strings.Join(value.Aliases, " "))
	default:
		return ""
	}
}

func validFactStatus(status string) bool {
	switch status {
	case factStatusActive, factStatusSuperseded, factStatusRetracted:
		return true
	default:
		return false
	}
}

func matchesAnchors(anchors []string, ids ...string) bool {
	if len(anchors) == 0 {
		return true
	}
	for _, id := range ids {
		if id != "" && slices.Contains(anchors, id) {
			return true
		}
	}
	return false
}

func addGraphSeeds(seeds map[string]float64, score float64, ids ...string) {
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || seeds[id] >= score {
			continue
		}
		seeds[id] = score
	}
}

// graphExpansionScoreWithSeedLocked scores a fact against unsaturated graph
// seeds using the canonical forms of its endpoints, returning both the best
// score and the highest-scoring unsaturated seed ID.
func (e *engine) graphExpansionScoreWithSeedLocked(seeds map[string]float64, fact Fact, filter TemporalFilter, index *temporalIndex, fanoutUsed map[string]int, maxFanout int) (float64, string) {
	best := 0.0
	bestSeed := ""
	for _, id := range append([]string{e.canonicalEntityIDAtLocked(fact.SubjectID, filter, index), e.canonicalEntityIDAtLocked(fact.ObjectID, filter, index)}, fact.SupportingEpisodeIDs...) {
		if maxFanout > 0 && id != "" && fanoutUsed[id] >= maxFanout {
			continue
		}
		if score := seeds[id] * 0.45; score > best {
			best = score
			bestSeed = id
		}
	}
	return best, bestSeed
}

func hitTypeToNativeLabel(hitType string) string {
	switch hitType {
	case "fact":
		return "Fact"
	case "episode":
		return "Episode"
	case "entity":
		return "Entity"
	default:
		return ""
	}
}

func matchSearchWithStats(mode SearchMode, query, text string, stats *sparseCorpusStats) (bool, float64, string) {
	query = strings.TrimSpace(strings.ToLower(query))
	text = strings.TrimSpace(strings.ToLower(text))
	if query == "" || text == "" {
		return false, 0, ""
	}
	if strings.Contains(text, query) {
		switch mode {
		case SearchModeKeyword:
			return true, 1.0, "keyword_match"
		case SearchModeSemantic:
			return true, 0.9, "semantic_fallback"
		default:
			return true, 1.0, "hybrid_keyword_match"
		}
	}
	if mode == SearchModeKeyword {
		return false, 0, ""
	}

	score := sparseTermScore(query, text, stats)
	switch mode {
	case SearchModeSemantic:
		if score <= 0 {
			vectorScore := charNgramCosine(query, text)
			if vectorScore < 0.25 {
				return false, 0, ""
			}
			return true, 0.35 + vectorScore*0.4, "semantic_vector_similarity"
		}
		return true, 0.5 + score*0.5, "semantic_token_overlap"
	default:
		if score <= 0 {
			vectorScore := charNgramCosine(query, text)
			if vectorScore < 0.25 {
				return false, 0, ""
			}
			return true, 0.25 + vectorScore*0.35, "hybrid_vector_similarity"
		}
		return true, 0.35 + score*0.45, "hybrid_token_overlap"
	}
}

func charNgramCosine(query, text string) float64 {
	queryVector := charNgramVector(query, 3)
	textVector := charNgramVector(text, 3)
	if len(queryVector) == 0 || len(textVector) == 0 {
		return 0
	}
	dot := 0.0
	queryNorm := 0.0
	textNorm := 0.0
	for gram, count := range queryVector {
		queryNorm += count * count
		dot += count * textVector[gram]
	}
	for _, count := range textVector {
		textNorm += count * count
	}
	if queryNorm == 0 || textNorm == 0 {
		return 0
	}
	return dot / (math.Sqrt(queryNorm) * math.Sqrt(textNorm))
}

func charNgramVector(value string, n int) map[string]float64 {
	value = strings.Join(strings.Fields(strings.ToLower(value)), " ")
	runes := []rune(value)
	if len(runes) < n {
		return nil
	}
	out := map[string]float64{}
	for i := 0; i <= len(runes)-n; i++ {
		out[string(runes[i:i+n])]++
	}
	return out
}

func sparseTermScore(query, text string, stats *sparseCorpusStats) float64 {
	queryTokens := tokenize(query)
	if len(queryTokens) == 0 {
		return 0
	}
	textTerms := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '-' || r == '_' || r == ':' || r == ',' || r == '.'
	})
	if len(textTerms) == 0 {
		return 0
	}
	tf := make(map[string]int)
	for _, token := range textTerms {
		token = strings.TrimSpace(token)
		if token != "" {
			tf[token]++
		}
	}
	score := 0.0
	for _, token := range queryTokens {
		count := tf[token]
		if count == 0 {
			continue
		}
		idf := 1.0
		if stats != nil && stats.DocCount > 0 {
			df := stats.DF[token]
			idf = math.Log(1 + (float64(stats.DocCount)-float64(df)+0.5)/(float64(df)+0.5))
		}
		score += idf * float64(count) / (float64(count) + 1.2 + 0.25*float64(len(textTerms)))
	}
	score = score / float64(len(queryTokens))
	if score > 1 {
		return 1
	}
	return score
}

func tokenize(value string) []string {
	parts := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '-' || r == '_' || r == ':' || r == ',' || r == '.'
	})
	return dedupeStrings(parts)
}

func summarize(content string) string {
	content = strings.TrimSpace(content)
	if len(content) <= 80 {
		return content
	}
	return truncateUTF8(content, 77) + "..."
}

// truncateUTF8 returns the longest prefix of s within n bytes that does not
// split a UTF-8 sequence, so previews stay valid for multibyte text.
func truncateUTF8(s string, n int) string {
	if n >= len(s) {
		return s
	}
	if n < 0 {
		n = 0
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
