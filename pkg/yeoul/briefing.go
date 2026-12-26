package yeoul

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"
)

const (
	defaultBriefingMentalModels = 10
	defaultBriefingFacts        = 20
	defaultBriefingObservations = 10
	defaultBriefingEpisodes     = 10
	defaultWorklistLimit        = 50
)

type BriefingRequest struct {
	Meta            QueryMeta      `json:"meta,omitempty"`
	Scope           ScopeFilter    `json:"scope,omitempty"`
	Temporal        TemporalFilter `json:"temporal,omitempty"`
	MaxMentalModels int            `json:"max_mental_models,omitempty"`
	MaxFacts        int            `json:"max_facts,omitempty"`
	MaxObservations int            `json:"max_observations,omitempty"`
	MaxEpisodes     int            `json:"max_episodes,omitempty"`
}

type BriefingResponse struct {
	Meta               QueryResponseMeta `json:"meta"`
	MentalModels       []Fact            `json:"mental_models,omitempty"`
	MentalModelEntities []Entity         `json:"mental_model_entities,omitempty"`
	KeyFacts           []Fact            `json:"key_facts,omitempty"`
	Observations       []Fact            `json:"observations,omitempty"`
	UnpromotedEpisodes []Episode         `json:"unpromoted_episodes,omitempty"`
}

type ReflectWorklistRequest struct {
	Meta     QueryMeta      `json:"meta,omitempty"`
	Scope    ScopeFilter    `json:"scope,omitempty"`
	Temporal TemporalFilter `json:"temporal,omitempty"`
	// Since optionally filters UnpromotedEpisodes to those ingested/observed after Since.
	Since *time.Time `json:"since,omitempty"`
	Limit int        `json:"limit,omitempty"`
}

// StaleDerivation identifies an active MentalModel or Observation fact whose
// cited grounding facts (via metadata["based_on"]) have since been superseded
// or retracted.
type StaleDerivation struct {
	DerivedFact       Fact   `json:"derived_fact"`
	StaleGroundingID  string `json:"stale_grounding_id"`
	GroundingStatus   string `json:"grounding_status"`
	GroundingText     string `json:"grounding_text,omitempty"`
	ReplacementFactID string `json:"replacement_fact_id,omitempty"`
}

// FactConflictGroup identifies active facts sharing the same canonical
// (SubjectID, Predicate) pair so an external reflect cycle can inspect
// potential contradictions.
type FactConflictGroup struct {
	SubjectID string `json:"subject_id"`
	Predicate string `json:"predicate"`
	Facts     []Fact `json:"facts"`
}

type ReflectWorklistResponse struct {
	Meta               QueryResponseMeta   `json:"meta"`
	StaleDerivations   []StaleDerivation   `json:"stale_derivations,omitempty"`
	UnpromotedEpisodes []Episode           `json:"unpromoted_episodes,omitempty"`
	PotentialConflicts []FactConflictGroup `json:"potential_conflicts,omitempty"`
}

// Briefing deterministically assembles standing context for a space/scope
// without relying on lexical overlap with a dummy query string.
func (e *engine) Briefing(ctx context.Context, req BriefingRequest) (*BriefingResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateScopeTags(req.Scope); err != nil {
		return nil, err
	}
	maxModels := positiveOrDefault(req.MaxMentalModels, defaultBriefingMentalModels)
	maxFacts := positiveOrDefault(req.MaxFacts, defaultBriefingFacts)
	maxObs := positiveOrDefault(req.MaxObservations, defaultBriefingObservations)
	maxEps := positiveOrDefault(req.MaxEpisodes, defaultBriefingEpisodes)

	e.mu.RLock()
	defer e.mu.RUnlock()
	if err := e.poisonedErrorLocked(); err != nil {
		return nil, err
	}
	spaceID := normalizeSpaceID(req.Meta.SpaceID)
	index := newTemporalIndex(e)

	modelEntityIDs := map[string]struct{}{}
	obsEntityIDs := map[string]struct{}{}
	modelEntities := make([]Entity, 0)
	for _, ent := range e.entities {
		ver := e.entityVersionAt(ent, req.Temporal, index)
		if ver == nil || ver.SpaceID != spaceID || entityMarkedDuplicate(*ver) {
			continue
		}
		if strings.EqualFold(ver.Type, "MentalModel") {
			modelEntityIDs[ver.ID] = struct{}{}
			if matchesScopeTags(ver.Tags, req.Scope) {
				modelEntities = append(modelEntities, *ver)
			}
		} else if strings.EqualFold(ver.Type, "Observation") {
			obsEntityIDs[ver.ID] = struct{}{}
		}
	}
	sort.SliceStable(modelEntities, func(i, j int) bool {
		if !modelEntities[i].UpdatedAt.Equal(modelEntities[j].UpdatedAt) {
			return modelEntities[i].UpdatedAt.After(modelEntities[j].UpdatedAt)
		}
		return modelEntities[i].ID < modelEntities[j].ID
	})
	if len(modelEntities) > maxModels {
		modelEntities = modelEntities[:maxModels]
	}

	promotedEpisodes := map[string]struct{}{}
	activeAsOf := TemporalFilter{AsOf: req.Temporal.AsOf}
	for _, fact := range e.facts {
		if ver := e.factVersionAt(fact, activeAsOf, index); ver != nil && ver.SpaceID == spaceID {
			for _, epID := range ver.SupportingEpisodeIDs {
				promotedEpisodes[epID] = struct{}{}
			}
		}
	}
	mentalModels := make([]Fact, 0)
	observations := make([]Fact, 0)
	keyFacts := make([]Fact, 0)

	for _, fact := range e.facts {
		ver := e.factVersionAt(fact, req.Temporal, index)
		if ver == nil || ver.SpaceID != spaceID || !e.matchesScopeForFact(*ver, req.Scope, req.Temporal, index) {
			continue
		}
		subjCanon := e.canonicalEntityIDAtLocked(ver.SubjectID, req.Temporal, index)
		_, subjIsModel := modelEntityIDs[subjCanon]
		_, subjIsObs := obsEntityIDs[subjCanon]
		switch {
		case subjIsModel || strings.EqualFold(ver.Predicate, "SYNTHESIZES"):
			mentalModels = append(mentalModels, *ver)
		case subjIsObs || strings.EqualFold(ver.Predicate, "OBSERVED"):
			observations = append(observations, *ver)
		default:
			keyFacts = append(keyFacts, *ver)
		}
	}

	sortBriefingFacts := func(list []Fact) {
		sort.SliceStable(list, func(i, j int) bool {
			if len(list[i].SupportingEpisodeIDs) != len(list[j].SupportingEpisodeIDs) {
				return len(list[i].SupportingEpisodeIDs) > len(list[j].SupportingEpisodeIDs)
			}
			if list[i].Confidence != list[j].Confidence {
				return list[i].Confidence > list[j].Confidence
			}
			ti := chooseTime(list[i].ObservedAt, list[i].UpdatedAt)
			tj := chooseTime(list[j].ObservedAt, list[j].UpdatedAt)
			if !ti.Equal(tj) {
				return ti.After(tj)
			}
			return list[i].ID < list[j].ID
		})
	}
	sortBriefingFacts(mentalModels)
	sortBriefingFacts(observations)
	sortBriefingFacts(keyFacts)

	if len(mentalModels) > maxModels {
		mentalModels = mentalModels[:maxModels]
	}
	if len(observations) > maxObs {
		observations = observations[:maxObs]
	}
	if len(keyFacts) > maxFacts {
		keyFacts = keyFacts[:maxFacts]
	}

	unpromoted := make([]Episode, 0)
	for _, ep := range e.episodes {
		if ep.SpaceID != spaceID || !e.episodeVisibleAt(ep, req.Temporal) || !matchesScopeForEpisode(ep, req.Scope, e.sources) {
			continue
		}
		if _, promoted := promotedEpisodes[ep.ID]; promoted {
			continue
		}
		unpromoted = append(unpromoted, *cloneEpisode(ep))
	}
	sort.SliceStable(unpromoted, func(i, j int) bool {
		ti := chooseTime(unpromoted[i].ObservedAt, unpromoted[i].IngestedAt)
		tj := chooseTime(unpromoted[j].ObservedAt, unpromoted[j].IngestedAt)
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return unpromoted[i].ID < unpromoted[j].ID
	})
	if len(unpromoted) > maxEps {
		unpromoted = unpromoted[:maxEps]
	}

	return &BriefingResponse{
		Meta:                newQueryMeta(req.Meta.SpaceID, e.now()),
		MentalModels:        mentalModels,
		MentalModelEntities: modelEntities,
		KeyFacts:            keyFacts,
		Observations:        observations,
		UnpromotedEpisodes:  unpromoted,
	}, nil
}

// ReflectWorklist deterministically computes stale derivations, unpromoted
// episodes, and potential same-slot fact conflicts for an external reflect pass.
func (e *engine) ReflectWorklist(ctx context.Context, req ReflectWorklistRequest) (*ReflectWorklistResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateScopeTags(req.Scope); err != nil {
		return nil, err
	}
	limit := positiveOrDefault(req.Limit, defaultWorklistLimit)

	e.mu.RLock()
	defer e.mu.RUnlock()
	if err := e.poisonedErrorLocked(); err != nil {
		return nil, err
	}
	spaceID := normalizeSpaceID(req.Meta.SpaceID)
	index := newTemporalIndex(e)

	// Build a lookup of all facts (including superseded/retracted) at req.Temporal.AsOf
	// without Observed*/Valid* filters so active grounding facts outside a query
	// window are never misclassified as missing.
	allTemporal := TemporalFilter{AsOf: req.Temporal.AsOf, IncludeInactive: true}
	allFacts := make(map[string]Fact, len(e.facts))
	promotedEpisodes := map[string]struct{}{}
	for id, fact := range e.facts {
		if ver := e.factVersionAt(fact, allTemporal, index); ver != nil && ver.SpaceID == spaceID {
			allFacts[id] = *ver
			if ver.Status == factStatusActive {
				for _, epID := range ver.SupportingEpisodeIDs {
					promotedEpisodes[epID] = struct{}{}
				}
			}
		}
	}

	stale := make([]StaleDerivation, 0)
	type slotKey struct {
		subjectID string
		predicate string
	}
	slots := make(map[slotKey][]Fact)

	for _, fact := range e.facts {
		ver := e.factVersionAt(fact, req.Temporal, index)
		if ver == nil || ver.SpaceID != spaceID || !e.matchesScopeForFact(*ver, req.Scope, req.Temporal, index) {
			continue
		}
		if ver.Status != factStatusActive {
			continue
		}

		// 1. Check metadata["based_on"] grounding fact IDs for staleness on active derivations.
		for _, groundedID := range extractBasedOnFactIDs(ver.Metadata) {
			grounded, exists := allFacts[groundedID]
			if !exists {
				stale = append(stale, StaleDerivation{
					DerivedFact:      *ver,
					StaleGroundingID: groundedID,
					GroundingStatus:  "missing",
				})
				continue
			}
			if grounded.Status != factStatusActive {
				replacement, _ := grounded.Metadata["superseded_by"].(string)
				stale = append(stale, StaleDerivation{
					DerivedFact:       *ver,
					StaleGroundingID:  grounded.ID,
					GroundingStatus:   grounded.Status,
					GroundingText:     grounded.ValueText,
					ReplacementFactID: replacement,
				})
			}
		}

		// 2. Group active facts by canonical (SubjectID, Predicate) for conflict checks.
		key := slotKey{
			subjectID: e.canonicalEntityIDAtLocked(ver.SubjectID, req.Temporal, index),
			predicate: ver.Predicate,
		}
		slots[key] = append(slots[key], *ver)
	}

	sort.SliceStable(stale, func(i, j int) bool {
		if stale[i].DerivedFact.ID != stale[j].DerivedFact.ID {
			return stale[i].DerivedFact.ID < stale[j].DerivedFact.ID
		}
		return stale[i].StaleGroundingID < stale[j].StaleGroundingID
	})
	if len(stale) > limit {
		stale = stale[:limit]
	}

	conflicts := make([]FactConflictGroup, 0)
	for key, group := range slots {
		if len(group) < 2 {
			continue
		}
		sort.SliceStable(group, func(i, j int) bool {
			return group[i].ID < group[j].ID
		})
		conflicts = append(conflicts, FactConflictGroup{
			SubjectID: key.subjectID,
			Predicate: key.predicate,
			Facts:     group,
		})
	}
	sort.SliceStable(conflicts, func(i, j int) bool {
		if conflicts[i].SubjectID != conflicts[j].SubjectID {
			return conflicts[i].SubjectID < conflicts[j].SubjectID
		}
		return conflicts[i].Predicate < conflicts[j].Predicate
	})
	if len(conflicts) > limit {
		conflicts = conflicts[:limit]
	}

	unpromoted := make([]Episode, 0)
	for _, ep := range e.episodes {
		if ep.SpaceID != spaceID || !e.episodeVisibleAt(ep, req.Temporal) || !matchesScopeForEpisode(ep, req.Scope, e.sources) {
			continue
		}
		if _, promoted := promotedEpisodes[ep.ID]; promoted {
			continue
		}
		if req.Since != nil && !chooseTime(ep.ObservedAt, ep.IngestedAt).After(*req.Since) {
			continue
		}
		unpromoted = append(unpromoted, *cloneEpisode(ep))
	}
	sort.SliceStable(unpromoted, func(i, j int) bool {
		ti := chooseTime(unpromoted[i].ObservedAt, unpromoted[i].IngestedAt)
		tj := chooseTime(unpromoted[j].ObservedAt, unpromoted[j].IngestedAt)
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return unpromoted[i].ID < unpromoted[j].ID
	})
	if len(unpromoted) > limit {
		unpromoted = unpromoted[:limit]
	}

	return &ReflectWorklistResponse{
		Meta:               newQueryMeta(req.Meta.SpaceID, e.now()),
		StaleDerivations:   stale,
		UnpromotedEpisodes: unpromoted,
		PotentialConflicts: conflicts,
	}, nil
}

func extractBasedOnFactIDs(metadata map[string]any) []string {
	if len(metadata) == 0 {
		return nil
	}
	raw, ok := metadata["based_on"]
	if !ok || raw == nil {
		return nil
	}
	var out []string
	switch v := raw.(type) {
	case []string:
		out = append(out, v...)
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
	case string:
		out = append(out, v)
	}
	cleaned := dedupeStrings(out)
	slices.Sort(cleaned)
	return cleaned
}

func positiveOrDefault(v, fallback int) int {
	const maxQueryLimit = 500
	if v <= 0 {
		return fallback
	}
	if v > maxQueryLimit {
		return maxQueryLimit
	}
	return v
}
