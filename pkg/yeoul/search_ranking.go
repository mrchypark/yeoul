package yeoul

import (
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	defaultGraphHops  = 2
	maxGraphHops      = 4
	defaultRRFK       = 60.0
	defaultMMRLambda  = 0.5
	coarseSpanMinDays = 28.0
	recencyHalfLifeD  = 30.0
)

func resolveCenterNodeID(r *SearchRanking, anchorIDs []string) string {
	if r != nil {
		if id := strings.TrimSpace(r.CenterNodeID); id != "" {
			return id
		}
	}
	for _, a := range anchorIDs {
		if id := strings.TrimSpace(a); id != "" {
			return id
		}
	}
	return ""
}

func validateSearchRanking(mode SearchMode, r *SearchRanking, anchorIDs []string) error {
	if r == nil {
		return nil
	}
	switch r.Rerank {
	case SearchRerankNone, SearchRerankRRF, SearchRerankNodeDistance, SearchRerankEpisodeMentions, SearchRerankMMR:
	default:
		return errorf(ErrInputInvalid, "unsupported search rerank mode", map[string]any{"rerank": r.Rerank}, nil)
	}
	if (r.Rerank == SearchRerankRRF || len(r.ArmBoosts) > 0) && mode != SearchModeHybrid {
		return errorf(ErrInputInvalid, "rrf rerank and arm_boosts require hybrid search mode", map[string]any{"mode": mode}, nil)
	}
	for name, val := range map[string]float64{
		"recency_weight":     r.RecencyWeight,
		"confidence_weight":  r.ConfidenceWeight,
		"proof_count_weight": r.ProofCountWeight,
		"mmr_lambda":         r.MMRLambda,
	} {
		if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 || val > 1 {
			return errorf(ErrInputInvalid, name+" must be in [0, 1]", map[string]any{"field": name, "value": val}, nil)
		}
	}
	if r.GraphHops < 0 || r.GraphHops > maxGraphHops {
		return errorf(ErrInputInvalid, "graph_hops must be between 0 and 4", map[string]any{"graph_hops": r.GraphHops}, nil)
	}
	if r.MaxPerNodeFanout < 0 {
		return errorf(ErrInputInvalid, "max_per_node_fanout must be >= 0", map[string]any{"max_per_node_fanout": r.MaxPerNodeFanout}, nil)
	}
	for arm, div := range r.ArmBoosts {
		switch arm {
		case "lexical", "fts", "graph":
		default:
			return errorf(ErrInputInvalid, "unsupported arm_boosts key", map[string]any{"arm": arm}, nil)
		}
		if math.IsNaN(div) || math.IsInf(div, 0) || div < 1 {
			return errorf(ErrInputInvalid, "arm_boosts divisor must be >= 1", map[string]any{"arm": arm, "value": div}, nil)
		}
	}
	if r.Rerank == SearchRerankNodeDistance && resolveCenterNodeID(r, anchorIDs) == "" {
		return errorf(ErrInputInvalid, "node_distance rerank requires non-empty center_node_id or anchor_ids", nil, nil)
	}
	return nil
}

// factSearchTextLocked builds canonical searchable text for a fact, enriching
// raw SubjectID/ObjectID with resolved entity CanonicalName and Aliases.
func (e *engine) factSearchTextLocked(fact Fact, filter TemporalFilter, index *temporalIndex) string {
	var b strings.Builder
	b.WriteString(fact.ValueText)
	b.WriteByte(' ')
	b.WriteString(fact.Predicate)
	b.WriteByte(' ')
	b.WriteString(fact.SubjectID)
	if fact.ObjectID != "" {
		b.WriteByte(' ')
		b.WriteString(fact.ObjectID)
	}
	appendEntity := func(rawID string) {
		if rawID == "" {
			return
		}
		canonID := e.canonicalEntityIDAtLocked(rawID, filter, index)
		ent, ok := e.entities[canonID]
		if !ok {
			ent, ok = e.entities[rawID]
		}
		if !ok {
			return
		}
		ver := e.entityVersionAt(ent, filter, index)
		if ver == nil {
			return
		}
		if ver.CanonicalName != "" {
			b.WriteByte(' ')
			b.WriteString(ver.CanonicalName)
		}
		for _, alias := range ver.Aliases {
			if alias != "" {
				b.WriteByte(' ')
				b.WriteString(alias)
			}
		}
	}
	appendEntity(fact.SubjectID)
	appendEntity(fact.ObjectID)
	return strings.ToLower(b.String())
}

// rankSpaceRRF computes deterministic rank-space boosted Reciprocal Rank Fusion:
// score(d) = sum_a 1 / (k + rank_a(d) / d_a), normalized to (0, 1].
func rankSpaceRRF(arms map[string][]string, boosts map[string]float64) map[string]float64 {
	raw := make(map[string]float64)
	for _, arm := range slices.Sorted(maps.Keys(arms)) {
		orderedIDs := arms[arm]
		if len(orderedIDs) == 0 {
			continue
		}
		div := 1.0
		if boosts != nil && boosts[arm] >= 1.0 {
			div = boosts[arm]
		}
		for idx, key := range orderedIDs {
			rank := float64(idx + 1)
			raw[key] += 1.0 / (defaultRRFK + rank/div)
		}
	}
	var maxScore float64
	for _, s := range raw {
		if s > maxScore {
			maxScore = s
		}
	}
	if maxScore <= 0 {
		return raw
	}
	for k, s := range raw {
		raw[k] = s / maxScore
	}
	return raw
}

// coarseRecencySignal computes a recency signal in [0, 1] following Hindsight's
// Coarse Calendar-Period Recency: spans >= 28 days age from period end and cap
// freshness at neutral 0.5 so an in-progress year/month gets neither false
// staleness nor invented freshness. Decay uses a true 30-day half-life.
func coarseRecencySignal(now, validFrom, validTo, observedAt time.Time) float64 {
	if !validFrom.IsZero() && !validTo.IsZero() {
		spanDays := validTo.Sub(validFrom).Hours() / 24.0
		if spanDays >= coarseSpanMinDays {
			if !now.After(validTo) {
				return 0.5
			}
			ageDays := now.Sub(validTo).Hours() / 24.0
			return 0.5 * math.Exp(-math.Ln2*ageDays/recencyHalfLifeD)
		}
	}
	ref := observedAt
	if ref.IsZero() && !validFrom.IsZero() {
		ref = validFrom
	}
	if ref.IsZero() {
		return 0.5
	}
	ageDays := now.Sub(ref).Hours() / 24.0
	if ageDays <= 0 {
		return 1.0
	}
	return math.Exp(-math.Ln2 * ageDays / recencyHalfLifeD)
}

func proofCountSignal(proofCount int) float64 {
	if proofCount <= 1 {
		return 0.5
	}
	sig := 0.5 + math.Log(float64(proofCount))/10.0
	if sig > 1.0 {
		return 1.0
	}
	return sig
}

func multiplicativeBoost(signal, alpha float64) float64 {
	if alpha <= 0 {
		return 1.0
	}
	return 1.0 + alpha*(signal-0.5)
}

func (e *engine) applySignalBoostsLocked(hits []SearchHit, ranking *SearchRanking, filter TemporalFilter, index *temporalIndex) {
	if ranking == nil || (ranking.RecencyWeight == 0 && ranking.ConfidenceWeight == 0 && ranking.ProofCountWeight == 0) {
		return
	}
	// Anchor recency to bitemporal query time when specified so historical
	// as_of/valid_at queries remain deterministic over wall-clock time.
	refNow := e.now()
	if filter.ValidAt != nil {
		refNow = *filter.ValidAt
	} else if filter.AsOf != nil {
		refNow = *filter.AsOf
	}
	for i := range hits {
		hit := &hits[i]
		mult := 1.0
		switch hit.HitType {
		case "fact":
			fact, ok := e.facts[hit.RecordID]
			if !ok {
				continue
			}
			ver := e.factVersionAt(fact, filter, index)
			if ver == nil {
				continue
			}
			if ranking.RecencyWeight > 0 {
				sig := coarseRecencySignal(refNow, ver.ValidFrom, ver.ValidTo, ver.ObservedAt)
				mult *= multiplicativeBoost(sig, ranking.RecencyWeight)
			}
			// Confidence == 0 is unset (Go zero value / omitempty), so keep neutral 1.0x.
			if ranking.ConfidenceWeight > 0 && ver.Confidence > 0 {
				conf := ver.Confidence
				if conf > 1 {
					conf = 1
				}
				mult *= multiplicativeBoost(conf, ranking.ConfidenceWeight)
			}
			if ranking.ProofCountWeight > 0 {
				sig := proofCountSignal(len(ver.SupportingEpisodeIDs))
				mult *= multiplicativeBoost(sig, ranking.ProofCountWeight)
			}
		case "episode":
			if ep, ok := e.episodes[hit.RecordID]; ok && ranking.RecencyWeight > 0 {
				sig := coarseRecencySignal(refNow, time.Time{}, time.Time{}, ep.ObservedAt)
				mult *= multiplicativeBoost(sig, ranking.RecencyWeight)
			}
		case "entity":
			if ent, ok := e.entities[hit.RecordID]; ok && ranking.RecencyWeight > 0 {
				ver := e.entityVersionAt(ent, filter, index)
				if ver != nil {
					sig := coarseRecencySignal(refNow, time.Time{}, time.Time{}, ver.UpdatedAt)
					mult *= multiplicativeBoost(sig, ranking.RecencyWeight)
				}
			}
		}
		hit.Score *= mult
	}
}

func (e *engine) applyRerankerLocked(hits []SearchHit, req SearchRequest, spaceID string, index *temporalIndex) []SearchHit {
	if req.Ranking == nil || len(hits) == 0 {
		return hits
	}
	switch req.Ranking.Rerank {
	case SearchRerankNodeDistance:
		center := e.canonicalEntityIDAtLocked(resolveCenterNodeID(req.Ranking, req.AnchorIDs), req.Temporal, index)
		dists := e.shortestUndirectedHopDistancesLocked(center, spaceID, req.Scope, req.Temporal, index)
		for i := range hits {
			d := e.hitDistanceFromCenterLocked(hits[i], center, dists, req.Temporal, index)
			if math.IsInf(d, 1) {
				hits[i].Score = 0
			} else {
				hits[i].Score = 1.0 / d
			}
			hits[i].Reasons = append(hits[i].Reasons, "rerank_node_distance")
		}
		// Keep prior relevance order on equal distances.
		sort.SliceStable(hits, func(i, j int) bool {
			return hits[i].Score > hits[j].Score
		})
	case SearchRerankEpisodeMentions:
		var entityMentions map[string]int
		for _, hit := range hits {
			if hit.HitType == "entity" {
				entityMentions = e.precomputeEntityMentionCountsLocked(spaceID, req.Scope, req.Temporal, index)
				break
			}
		}
		counts := make([]int, len(hits))
		for i, hit := range hits {
			switch hit.HitType {
			case "entity":
				canon := e.canonicalEntityIDAtLocked(hit.RecordID, req.Temporal, index)
				counts[i] = entityMentions[canon]
			default:
				counts[i] = e.hitMentionCountLocked(hit, spaceID, req.Scope, req.Temporal, index)
			}
			hits[i].Reasons = append(hits[i].Reasons, "rerank_episode_mentions")
		}
		order := make([]int, len(hits))
		for i := range order {
			order[i] = i
		}
		sort.SliceStable(order, func(a, b int) bool {
			ia, ib := order[a], order[b]
			if counts[ia] != counts[ib] {
				return counts[ia] > counts[ib]
			}
			return hits[ia].Score > hits[ib].Score
		})
		reordered := make([]SearchHit, len(hits))
		for i, idx := range order {
			reordered[i] = hits[idx]
		}
		return reordered
	case SearchRerankMMR:
		lambda := req.Ranking.MMRLambda
		if lambda == 0 {
			lambda = defaultMMRLambda
		}
		applySinglePassMMR(hits, lambda)
	}
	return hits
}

func (e *engine) shortestUndirectedHopDistancesLocked(center, spaceID string, scope ScopeFilter, filter TemporalFilter, index *temporalIndex) map[string]int {
	adj := make(map[string][]string)
	addEdge := func(a, b string) {
		if a == "" || b == "" || a == b {
			return
		}
		adj[a] = append(adj[a], b)
		adj[b] = append(adj[b], a)
	}
	for _, fact := range e.facts {
		ver := e.factVersionAt(fact, filter, index)
		if ver == nil || ver.SpaceID != spaceID || !e.matchesScopeForFact(*ver, scope, filter, index) {
			continue
		}
		subj := e.canonicalEntityIDAtLocked(ver.SubjectID, filter, index)
		obj := e.canonicalEntityIDAtLocked(ver.ObjectID, filter, index)
		addEdge(subj, obj)
		for _, epID := range ver.SupportingEpisodeIDs {
			addEdge(subj, epID)
			addEdge(obj, epID)
		}
	}
	for _, episode := range e.episodes {
		if episode.SpaceID != spaceID || !e.episodeVisibleAt(episode, filter) || !matchesScopeForEpisode(episode, scope, e.sources) {
			continue
		}
		for _, entID := range episode.MentionedEntityIDs {
			addEdge(episode.ID, e.canonicalEntityIDAtLocked(entID, filter, index))
		}
	}
	dists := map[string]int{center: 0}
	queue := []string{center}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		d := dists[cur]
		for _, next := range adj[cur] {
			if _, seen := dists[next]; !seen {
				dists[next] = d + 1
				queue = append(queue, next)
			}
		}
	}
	return dists
}

func (e *engine) hitDistanceFromCenterLocked(hit SearchHit, center string, dists map[string]int, filter TemporalFilter, index *temporalIndex) float64 {
	best := math.Inf(1)
	consider := func(id string) {
		if id == "" {
			return
		}
		canon := e.canonicalEntityIDAtLocked(id, filter, index)
		if canon == center {
			if 0.1 < best {
				best = 0.1
			}
			return
		}
		if d, ok := dists[canon]; ok && float64(d) < best {
			best = float64(d)
		}
	}
	switch hit.HitType {
	case "entity":
		consider(hit.RecordID)
	case "episode":
		consider(hit.RecordID)
	case "fact":
		if fact, ok := e.facts[hit.RecordID]; ok {
			if ver := e.factVersionAt(fact, filter, index); ver != nil {
				consider(ver.SubjectID)
				consider(ver.ObjectID)
				for _, epID := range ver.SupportingEpisodeIDs {
					consider(epID)
				}
			}
		}
	}
	return best
}

func (e *engine) hitMentionCountLocked(hit SearchHit, spaceID string, scope ScopeFilter, filter TemporalFilter, index *temporalIndex) int {
	switch hit.HitType {
	case "fact":
		if fact, ok := e.facts[hit.RecordID]; ok {
			if ver := e.factVersionAt(fact, filter, index); ver != nil {
				return len(ver.SupportingEpisodeIDs)
			}
		}
		return 0
	case "entity":
		canon := e.canonicalEntityIDAtLocked(hit.RecordID, filter, index)
		episodes := map[string]struct{}{}
		for _, fact := range e.facts {
			ver := e.factVersionAt(fact, filter, index)
			if ver == nil || ver.SpaceID != spaceID || !e.matchesScopeForFact(*ver, scope, filter, index) {
				continue
			}
			if e.canonicalEntityIDAtLocked(ver.SubjectID, filter, index) == canon ||
				e.canonicalEntityIDAtLocked(ver.ObjectID, filter, index) == canon {
				for _, epID := range ver.SupportingEpisodeIDs {
					episodes[epID] = struct{}{}
				}
			}
		}
		for _, episode := range e.episodes {
			if episode.SpaceID != spaceID || !e.episodeVisibleAt(episode, filter) || !matchesScopeForEpisode(episode, scope, e.sources) {
				continue
			}
			for _, entID := range episode.MentionedEntityIDs {
				if e.canonicalEntityIDAtLocked(entID, filter, index) == canon {
					episodes[episode.ID] = struct{}{}
					break
				}
			}
		}
		return len(episodes)
	case "episode":
		return 1
	default:
		return 0
	}
}

func (e *engine) precomputeEntityMentionCountsLocked(spaceID string, scope ScopeFilter, filter TemporalFilter, index *temporalIndex) map[string]int {
	episodesByEntity := make(map[string]map[string]struct{})
	add := func(entID, epID string) {
		if entID == "" || epID == "" {
			return
		}
		if episodesByEntity[entID] == nil {
			episodesByEntity[entID] = make(map[string]struct{})
		}
		episodesByEntity[entID][epID] = struct{}{}
	}
	for _, fact := range e.facts {
		ver := e.factVersionAt(fact, filter, index)
		if ver == nil || ver.SpaceID != spaceID || !e.matchesScopeForFact(*ver, scope, filter, index) {
			continue
		}
		subj := e.canonicalEntityIDAtLocked(ver.SubjectID, filter, index)
		obj := e.canonicalEntityIDAtLocked(ver.ObjectID, filter, index)
		for _, epID := range ver.SupportingEpisodeIDs {
			add(subj, epID)
			add(obj, epID)
		}
	}
	for _, episode := range e.episodes {
		if episode.SpaceID != spaceID || !e.episodeVisibleAt(episode, filter) || !matchesScopeForEpisode(episode, scope, e.sources) {
			continue
		}
		for _, entID := range episode.MentionedEntityIDs {
			add(e.canonicalEntityIDAtLocked(entID, filter, index), episode.ID)
		}
	}
	counts := make(map[string]int, len(episodesByEntity))
	for entID, eps := range episodesByEntity {
		counts[entID] = len(eps)
	}
	return counts
}

// applySinglePassMMR applies Graphiti's single-pass non-iterative MMR over a
// bounded top-K window (at most 200 hits) so broad queries cannot trigger O(H^2)
// blowups under the engine read lock:
// mmr(i) = lambda * rel_norm(i) + (lambda - 1) * max_{j != i} sim(i, j).
func applySinglePassMMR(hits []SearchHit, lambda float64) {
	if len(hits) == 0 {
		return
	}
	const maxMMRWindow = 200
	window := hits
	if len(window) > maxMMRWindow {
		window = hits[:maxMMRWindow]
	}
	if len(window) == 1 {
		if window[0].Score > 0 {
			window[0].Score = lambda
		}
		window[0].Reasons = append(window[0].Reasons, "rerank_mmr")
		return
	}
	var maxRel float64
	for _, h := range window {
		if h.Score > maxRel {
			maxRel = h.Score
		}
	}
	normTexts := make([]string, len(window))
	vecs := make([]map[string]float64, len(window))
	norms := make([]float64, len(window))
	for i, h := range window {
		normTexts[i] = strings.Join(strings.Fields(strings.ToLower(h.MatchedText)), " ")
		v := charNgramVector(normTexts[i], 3)
		vecs[i] = v
		var sum float64
		for _, c := range v {
			sum += c * c
		}
		norms[i] = math.Sqrt(sum)
	}
	for i := range window {
		rel := window[i].Score
		if maxRel > 0 {
			rel /= maxRel
		}
		maxSim := 0.0
		for j := range window {
			if i == j {
				continue
			}
			var sim float64
			if norms[i] > 0 && norms[j] > 0 {
				var dot float64
				for gram, c := range vecs[i] {
					dot += c * vecs[j][gram]
				}
				sim = dot / (norms[i] * norms[j])
			} else if normTexts[i] == normTexts[j] {
				sim = 1.0
			}
			if sim > maxSim {
				maxSim = sim
			}
		}
		window[i].Score = lambda*rel + (lambda-1.0)*maxSim
		window[i].Reasons = append(window[i].Reasons, "rerank_mmr")
	}
	sort.SliceStable(window, func(i, j int) bool {
		if window[i].Score == window[j].Score {
			return window[i].RecordID < window[j].RecordID
		}
		return window[i].Score > window[j].Score
	})
}
