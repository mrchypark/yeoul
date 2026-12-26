package yeoul

import (
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"
)

const (
	defaultFuzzyResolveThreshold = 0.75
	minFuzzyTrigramFloor         = 0.30
	minFuzzyShannonEntropyBits   = 1.5
	minFuzzyCJKEntropyBits       = 1.0
)

func (e *engine) resolveFuzzyEntitiesLocked(spaceID string, req EntityResolveRequest, exactIDs map[string]struct{}) []FuzzyEntityMatch {
	query := strings.TrimSpace(req.CanonicalName)
	if query == "" || !hasHighEntropy(query) {
		return nil
	}
	threshold := req.FuzzyThreshold
	if threshold == 0 {
		threshold = defaultFuzzyResolveThreshold
	}

	var index *temporalIndex
	var degrees map[string]int
	var neighbors map[string]map[string]struct{}
	var cleanCooccurring []string
	if len(req.CooccurringEntityIDs) > 0 {
		index = newTemporalIndex(e)
		seenCo := make(map[string]struct{}, len(req.CooccurringEntityIDs))
		for _, raw := range req.CooccurringEntityIDs {
			id := strings.TrimSpace(raw)
			if id == "" {
				continue
			}
			canon := e.canonicalEntityIDAtLocked(id, TemporalFilter{}, index)
			if _, ok := seenCo[canon]; ok {
				continue
			}
			seenCo[canon] = struct{}{}
			cleanCooccurring = append(cleanCooccurring, canon)
		}
		if len(cleanCooccurring) > 0 {
			degrees, neighbors = e.entityCooccurrenceGraphLocked(spaceID, index, seenCo)
		}
	}

	foldType := strings.ToLower(strings.TrimSpace(req.Type))
	reqNS := strings.TrimSpace(req.Namespace)
	matches := make([]FuzzyEntityMatch, 0)
	for _, entity := range e.entities {
		if entity.SpaceID != spaceID || (entityMarkedDuplicate(entity) && !req.IncludeMarkedDuplicates) {
			continue
		}
		if _, already := exactIDs[entity.ID]; already {
			continue
		}
		if strings.ToLower(strings.TrimSpace(entity.Type)) != foldType {
			continue
		}
		entNS := strings.TrimSpace(entity.Namespace)
		if reqNS != "" && entNS != "" && !strings.EqualFold(reqNS, entNS) {
			continue
		}
		bestText := 0.0
		candidates := append([]string{entity.CanonicalName}, entity.Aliases...)
		for _, cand := range candidates {
			cand = strings.TrimSpace(cand)
			if cand == "" || !hasHighEntropy(cand) {
				continue
			}
			if !tokensAndNumbersCompatible(query, cand) {
				continue
			}
			sim := fuzzyNgramJaccard(query, cand)
			if sim < minFuzzyTrigramFloor {
				continue
			}
			if sim > bestText {
				bestText = sim
			}
		}
		if bestText == 0 {
			continue
		}
		score := bestText
		if len(cleanCooccurring) > 0 {
			canonEntID := e.canonicalEntityIDAtLocked(entity.ID, TemporalFilter{}, index)
			filteredCo := make([]string, 0, len(cleanCooccurring))
			for _, id := range cleanCooccurring {
				if id != canonEntID {
					filteredCo = append(filteredCo, id)
				}
			}
			if len(filteredCo) > 0 {
				coScore := hubDampedCooccurrenceScore(canonEntID, filteredCo, degrees, neighbors)
				score = 0.7*bestText + 0.3*coScore
			}
		}
		if score >= threshold {
			matches = append(matches, FuzzyEntityMatch{
				Entity: *cloneEntity(entity),
				Score:  score,
			})
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		return matches[i].Entity.ID < matches[j].Entity.ID
	})
	return matches
}

func containsCJKRune(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Hangul, r) || unicode.Is(unicode.Han, r) ||
			unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) {
			return true
		}
	}
	return false
}

// hasHighEntropy implements Graphiti's Shannon entropy gate with CJK support:
// Latin single-token strings < 6 runes or with entropy < 1.5 bits are rejected
// (blocking "Bob"/"Rob", "V1"/"V2"), while CJK names (>= 2 runes, >= 1.0 bit)
// pass since each CJK rune carries high information density.
func hasHighEntropy(s string) bool {
	norm := normalizeFuzzyName(s)
	runes := []rune(norm)
	if len(runes) == 0 {
		return false
	}
	isCJK := containsCJKRune(norm)
	if isCJK {
		if len(runes) < 2 {
			return false
		}
	} else {
		tokens := strings.Fields(norm)
		if len(runes) < 6 && len(tokens) < 2 {
			return false
		}
	}
	freq := make(map[rune]int, len(runes))
	for _, r := range runes {
		freq[r]++
	}
	total := float64(len(runes))
	var entropy float64
	for _, c := range freq {
		p := float64(c) / total
		entropy -= p * math.Log2(p)
	}
	minBits := minFuzzyShannonEntropyBits
	if isCJK {
		minBits = minFuzzyCJKEntropyBits
	}
	return entropy >= minBits
}

func normalizeFuzzyName(s string) string {
	var b strings.Builder
	prevSpace := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '\'' {
			b.WriteRune(r)
			prevSpace = false
		} else if !prevSpace {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// tokensAndNumbersCompatible enforces Hindsight's word-by-word and numeric
// compatibility gates:
//   - Extracts all contiguous digit runs (including embedded numbers like
//     "PostgreSQL15" vs "PostgreSQL16" or "v100" vs "v101"). Disjoint number
//     sets are rejected; subset sets ("Boeing 737 MAX" vs "Boeing 737 MAX 8")
//     are allowed.
//   - For multi-word names, every token of the shorter name must prefix-match
//     or achieve >= 0.6 character-overlap similarity against some token of the
//     longer name (rejecting "John Smith" vs "Jane Smith").
func tokensAndNumbersCompatible(a, b string) bool {
	normA := normalizeFuzzyName(a)
	normB := normalizeFuzzyName(b)
	tokA := strings.Fields(normA)
	tokB := strings.Fields(normB)
	if len(tokA) == 0 || len(tokB) == 0 {
		return false
	}
	numA := extractDigitRuns(normA)
	numB := extractDigitRuns(normB)
	if len(numA) > 0 && len(numB) > 0 {
		if !isStringSubset(numA, numB) && !isStringSubset(numB, numA) {
			return false
		}
	}
	shorter, longer := tokA, tokB
	if len(tokA) > len(tokB) {
		shorter, longer = tokB, tokA
	}
	if len(shorter) >= 2 {
		for _, st := range shorter {
			matched := false
			for _, lt := range longer {
				if st == lt || strings.HasPrefix(lt, st) || strings.HasPrefix(st, lt) || tokenSimilarity(st, lt) >= 0.6 {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		}
	}
	return true
}

func extractDigitRuns(s string) []string {
	var nums []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			num := cur.String()
			if !slices.Contains(nums, num) {
				nums = append(nums, num)
			}
			cur.Reset()
		}
	}
	for _, r := range s {
		if unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return nums
}

func isStringSubset(sub, super []string) bool {
	for _, s := range sub {
		if !slices.Contains(super, s) {
			return false
		}
	}
	return true
}

func tokenSimilarity(a, b string) float64 {
	if a == b {
		return 1.0
	}
	ra, rb := []rune(a), []rune(b)
	if len(ra) < 2 || len(rb) < 2 {
		return 0
	}
	bgA := make(map[string]int, len(ra)-1)
	for i := 0; i < len(ra)-1; i++ {
		bgA[string(ra[i:i+2])]++
	}
	var overlap int
	for i := 0; i < len(rb)-1; i++ {
		g := string(rb[i : i+2])
		if bgA[g] > 0 {
			overlap++
			bgA[g]--
		}
	}
	return 2.0 * float64(overlap) / float64((len(ra)-1)+(len(rb)-1))
}

func fuzzyNgramJaccard(a, b string) float64 {
	na := normalizeFuzzyName(a)
	nb := normalizeFuzzyName(b)
	n := 3
	if len([]rune(na)) < 3 || len([]rune(nb)) < 3 || (containsCJKRune(na) && len([]rune(na)) <= 4) || (containsCJKRune(nb) && len([]rune(nb)) <= 4) {
		n = 2
	}
	va := charNgramVector(na, n)
	vb := charNgramVector(nb, n)
	if len(va) == 0 || len(vb) == 0 {
		return 0
	}
	var inter, union int
	for g := range va {
		if _, ok := vb[g]; ok {
			inter++
		}
		union++
	}
	for g := range vb {
		if _, ok := va[g]; !ok {
			union++
		}
	}
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// entityCooccurrenceGraphLocked builds only the edges incident to targetSet,
// avoiding O(episodes * M^2) clique blowup on episodes with many mentions.
func (e *engine) entityCooccurrenceGraphLocked(spaceID string, index *temporalIndex, targetSet map[string]struct{}) (map[string]int, map[string]map[string]struct{}) {
	neighbors := make(map[string]map[string]struct{})
	add := func(a, b string) {
		if a == "" || b == "" {
			return
		}
		ca := e.canonicalEntityIDAtLocked(a, TemporalFilter{}, index)
		cb := e.canonicalEntityIDAtLocked(b, TemporalFilter{}, index)
		if ca == "" || cb == "" || ca == cb {
			return
		}
		_, aIn := targetSet[ca]
		_, bIn := targetSet[cb]
		if !aIn && !bIn {
			return
		}
		if neighbors[ca] == nil {
			neighbors[ca] = make(map[string]struct{})
		}
		if neighbors[cb] == nil {
			neighbors[cb] = make(map[string]struct{})
		}
		neighbors[ca][cb] = struct{}{}
		neighbors[cb][ca] = struct{}{}
	}
	for _, fact := range e.facts {
		if fact.SpaceID != spaceID || fact.Status != factStatusActive {
			continue
		}
		add(fact.SubjectID, fact.ObjectID)
	}
	for _, ep := range e.episodes {
		if ep.SpaceID != spaceID || len(ep.MentionedEntityIDs) < 2 {
			continue
		}
		var targetsInEp []string
		for _, raw := range ep.MentionedEntityIDs {
			canon := e.canonicalEntityIDAtLocked(raw, TemporalFilter{}, index)
			if _, ok := targetSet[canon]; ok {
				targetsInEp = append(targetsInEp, canon)
			}
		}
		if len(targetsInEp) == 0 {
			continue
		}
		for _, t := range targetsInEp {
			for _, other := range ep.MentionedEntityIDs {
				add(t, other)
			}
		}
	}
	degrees := make(map[string]int, len(neighbors))
	for id, set := range neighbors {
		degrees[id] = len(set)
	}
	return degrees, neighbors
}

func hubDampedCooccurrenceScore(candidateID string, queryCooccurring []string, degrees map[string]int, neighbors map[string]map[string]struct{}) float64 {
	candSet := neighbors[candidateID]
	if len(candSet) == 0 || len(queryCooccurring) == 0 {
		return 0
	}
	var sum float64
	for _, coID := range queryCooccurring {
		if _, shared := candSet[coID]; shared {
			deg := degrees[coID]
			if deg < 1 {
				deg = 1
			}
			sum += 1.0 / math.Sqrt(float64(deg))
		}
	}
	score := sum / float64(len(queryCooccurring))
	if score > 1 {
		return 1
	}
	return score
}
