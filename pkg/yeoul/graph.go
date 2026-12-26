package yeoul

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxFactCandidateEntityIDs = 8

var factCandidateExpansionObserver func()

func (e *engine) LookupFacts(ctx context.Context, req FactLookupRequest) (*FactLookupResponse, error) {
	if err := ctx.Err(); err != nil {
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
	spaceID := normalizeSpaceID(req.Meta.SpaceID)
	index := newTemporalIndex(e)
	// A fact stored against a merged duplicate still names the duplicate, so
	// both the requested anchors and the fact endpoint are compared in
	// canonical form. Nothing is rewritten: this is a read-time view.
	subjectAnchors := e.canonicalEntityIDsAtLocked(req.SubjectIDs, req.Temporal, index)
	objectAnchors := e.canonicalEntityIDsAtLocked(req.ObjectIDs, req.Temporal, index)
	candidates, useCandidates, err := e.lookupFactCandidates(ctx, req, subjectAnchors, objectAnchors, index)
	if err != nil {
		return nil, err
	}

	facts := make([]Fact, 0)
	visit := func(fact Fact) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		factRecord := e.factVersionAt(fact, req.Temporal, index)
		if factRecord == nil || factRecord.SpaceID != spaceID || !e.matchesScopeForFact(*factRecord, req.Scope, req.Temporal, index) {
			return nil
		}
		if len(subjectAnchors) > 0 && !slices.Contains(subjectAnchors, e.canonicalEntityIDAtLocked(factRecord.SubjectID, req.Temporal, index)) {
			return nil
		}
		if len(req.Predicates) > 0 && !slices.Contains(req.Predicates, factRecord.Predicate) {
			return nil
		}
		if len(objectAnchors) > 0 && !slices.Contains(objectAnchors, e.canonicalEntityIDAtLocked(factRecord.ObjectID, req.Temporal, index)) {
			return nil
		}
		if req.ObjectText != "" && !strings.Contains(strings.ToLower(factRecord.ValueText), strings.ToLower(req.ObjectText)) {
			return nil
		}
		facts = append(facts, *factRecord)
		return nil
	}
	if useCandidates {
		for factID := range candidates {
			fact, ok := e.facts[factID]
			if !ok {
				continue
			}
			if err := visit(fact); err != nil {
				return nil, err
			}
		}
	} else {
		for _, fact := range e.facts {
			if err := visit(fact); err != nil {
				return nil, err
			}
		}
	}

	sort.SliceStable(facts, func(i, j int) bool {
		if facts[i].ObservedAt.Equal(facts[j].ObservedAt) {
			return facts[i].ID < facts[j].ID
		}
		return facts[i].ObservedAt.After(facts[j].ObservedAt)
	})
	factPage, nextCursor, err := paginate(facts, offset, req.Page.Limit)
	if err != nil {
		return nil, err
	}

	resp := &FactLookupResponse{
		Meta:  newQueryMeta(req.Meta.SpaceID, e.now()),
		Facts: factPage,
	}
	resp.Meta.NextCursor = nextCursor
	resp.Included = e.assembleIncludes(req.Include, req.Scope, req.Temporal, factLookupHits(factPage), spaceID, index)
	return resp, nil
}

func (e *engine) lookupFactCandidates(ctx context.Context, req FactLookupRequest, subjectAnchors, objectAnchors []string, index *temporalIndex) (map[string]struct{}, bool, error) {
	// Persisted endpoint edges describe the current fact payload. Historical
	// reads must scan because a revision can move an endpoint without changing
	// the persisted edge for the Fact node.
	if req.Temporal.AsOf != nil || (len(subjectAnchors) == 0 && len(objectAnchors) == 0) {
		return nil, false, nil
	}
	if len(req.SubjectIDs)+len(req.ObjectIDs) > maxFactCandidateEntityIDs {
		return nil, false, nil
	}
	store, ok := e.store.(factCandidateStore)
	if !ok {
		return nil, false, nil
	}
	if readiness, ok := e.store.(factCandidateReadiness); ok && !readiness.FactCandidateReady() {
		return nil, false, nil
	}
	entityIDs := func(anchors []string) ([]string, bool, error) {
		if len(anchors) == 0 {
			return nil, true, nil
		}
		wanted := make(map[string]struct{}, len(anchors))
		for _, anchor := range anchors {
			wanted[anchor] = struct{}{}
		}
		ids := make([]string, 0, len(wanted))
		if factCandidateExpansionObserver != nil {
			factCandidateExpansionObserver()
		}
		for id := range e.entities {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			if _, ok := wanted[e.canonicalEntityIDAtLocked(id, req.Temporal, index)]; ok {
				ids = append(ids, id)
			}
		}
		for _, anchor := range anchors {
			if _, ok := e.entities[anchor]; !ok {
				return nil, false, nil
			}
		}
		return ids, len(ids) > 0, nil
	}
	subjectIDs, subjectOK, err := entityIDs(subjectAnchors)
	if err != nil {
		return nil, false, err
	}
	objectIDs, objectOK, err := entityIDs(objectAnchors)
	if err != nil {
		return nil, false, err
	}
	if (len(subjectAnchors) > 0 && !subjectOK) || (len(objectAnchors) > 0 && !objectOK) {
		return nil, false, nil
	}
	if len(subjectIDs)+len(objectIDs) > maxFactCandidateEntityIDs {
		return nil, false, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	ids, err := store.FactCandidates(ctx, subjectIDs, objectIDs)
	if errors.Is(err, errFactCandidateUnavailable) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	candidates := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		candidates[id] = struct{}{}
	}
	return candidates, true, nil
}

func (e *engine) Neighborhood(ctx context.Context, req NeighborhoodRequest) (*NeighborhoodResponse, error) {
	_ = ctx
	if len(req.AnchorIDs) == 0 {
		return nil, errorf(ErrInputInvalid, "anchor_ids is required", map[string]any{"field": "anchor_ids"}, nil)
	}
	if err := validateScopeTags(req.Scope); err != nil {
		return nil, err
	}

	e.mu.RLock()
	defer e.mu.RUnlock()
	if err := e.poisonedErrorLocked(); err != nil {
		return nil, err
	}
	spaceID := normalizeSpaceID(req.Meta.SpaceID)
	index := newTemporalIndex(e)
	anchorIDs := e.canonicalEntityIDsAtLocked(req.AnchorIDs, req.Temporal, index)

	nodeMap := make(map[string]GraphNode)
	edgeMap := make(map[string]GraphEdge)
	adjacency := make(map[string][]GraphEdge)

	addNode := func(node GraphNode) {
		nodeMap[node.ID] = node
	}
	// Edges are only materialized between nodes that survived filtering. Support
	// and reference edges can point at excluded, invisible, or other-space
	// records, and keeping those edges would let traversal reach phantom nodes.
	addEdge := func(edge GraphEdge) {
		if _, ok := nodeMap[edge.FromID]; !ok {
			return
		}
		if _, ok := nodeMap[edge.ToID]; !ok {
			return
		}
		edgeMap[edge.ID] = edge
		adjacency[edge.FromID] = append(adjacency[edge.FromID], edge)
		adjacency[edge.ToID] = append(adjacency[edge.ToID], edge)
	}

	for _, entity := range e.entities {
		entityRecord := e.entityVersionAt(entity, req.Temporal, index)
		if entityRecord == nil || entityRecord.SpaceID != spaceID || !matchesScopeTags(entityRecord.Tags, req.Scope) {
			continue
		}
		addNode(GraphNode{ID: entityRecord.ID, Type: "Entity", Label: entityRecord.CanonicalName})
	}
	for _, source := range e.sources {
		if source.SpaceID != spaceID || !e.sourceVisibleAt(source, req.Temporal) {
			continue
		}
		addNode(GraphNode{ID: source.ID, Type: "Source", Label: source.Kind})
	}
	for _, episode := range e.episodes {
		if episode.SpaceID != spaceID || !matchesScopeForEpisode(episode, req.Scope, e.sources) || !e.episodeVisibleAt(episode, req.Temporal) {
			continue
		}
		addNode(GraphNode{ID: episode.ID, Type: "Episode", Label: episode.Kind})
		if episode.SourceID != "" {
			addEdge(GraphEdge{ID: compositeID("edge", "FROM_SOURCE", episode.ID, episode.SourceID), Type: "FROM_SOURCE", FromID: episode.ID, ToID: episode.SourceID})
		}
		for _, entityID := range episode.MentionedEntityIDs {
			targetID := e.canonicalEntityIDAtLocked(entityID, req.Temporal, index)
			addEdge(GraphEdge{ID: compositeID("edge", "MENTIONS", episode.ID, targetID), Type: "MENTIONS", FromID: episode.ID, ToID: targetID})
		}
	}
	for _, fact := range e.facts {
		factRecord := e.factVersionAt(fact, req.Temporal, index)
		if factRecord == nil || factRecord.SpaceID != spaceID || !e.matchesScopeForFact(*factRecord, req.Scope, req.Temporal, index) {
			continue
		}
		addNode(GraphNode{ID: factRecord.ID, Type: "Fact", Label: factRecord.Predicate})
		// The edge targets the canonical entity so a fact attached to a merged
		// duplicate still connects to the entity that absorbed it.
		subjectID := e.canonicalEntityIDAtLocked(factRecord.SubjectID, req.Temporal, index)
		addEdge(GraphEdge{ID: compositeID("edge", "SUBJECT", factRecord.ID, subjectID), Type: "SUBJECT", FromID: factRecord.ID, ToID: subjectID})
		if factRecord.ObjectID != "" {
			objectID := e.canonicalEntityIDAtLocked(factRecord.ObjectID, req.Temporal, index)
			addEdge(GraphEdge{ID: compositeID("edge", "OBJECT", factRecord.ID, objectID), Type: "OBJECT", FromID: factRecord.ID, ToID: objectID})
		}
		for _, episodeID := range factRecord.SupportingEpisodeIDs {
			if _, ok := e.episodes[episodeID]; ok {
				addEdge(GraphEdge{ID: compositeID("edge", "ASSERTS", episodeID, factRecord.ID), Type: "ASSERTS", FromID: episodeID, ToID: factRecord.ID})
			}
		}
	}

	maxHops := req.MaxHops
	if maxHops <= 0 {
		maxHops = 1
	}

	dist := make(map[string]int)
	queue := make([]string, 0, len(req.AnchorIDs))
	for _, anchorID := range anchorIDs {
		if _, ok := nodeMap[anchorID]; !ok {
			continue
		}
		dist[anchorID] = 0
		queue = append(queue, anchorID)
	}
	reachableNodes := make(map[string]struct{})
	reachableEdges := make(map[string]struct{})
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		reachableNodes[current] = struct{}{}
		if dist[current] >= maxHops {
			continue
		}
		for _, edge := range adjacency[current] {
			if len(req.EdgeTypes) > 0 && !slices.Contains(req.EdgeTypes, edge.Type) {
				continue
			}
			reachableEdges[edge.ID] = struct{}{}
			nextID := edge.FromID
			if nextID == current {
				nextID = edge.ToID
			}
			if _, ok := nodeMap[nextID]; !ok {
				continue
			}
			if _, seen := dist[nextID]; seen {
				continue
			}
			dist[nextID] = dist[current] + 1
			queue = append(queue, nextID)
		}
	}

	type reachableCandidate struct {
		node GraphNode
		dist int
	}
	candidates := make([]reachableCandidate, 0, len(reachableNodes))
	for id := range reachableNodes {
		node, ok := nodeMap[id]
		if !ok {
			continue
		}
		if len(req.NodeTypes) > 0 && !slices.Contains(req.NodeTypes, node.Type) {
			continue
		}
		candidates = append(candidates, reachableCandidate{node: node, dist: dist[id]})
	}
	// Anchors and near nodes are selected first so that max_nodes cannot drop the
	// anchor a caller started from.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].dist == candidates[j].dist {
			return candidates[i].node.ID < candidates[j].node.ID
		}
		return candidates[i].dist < candidates[j].dist
	})
	truncated := false
	if req.MaxNodes > 0 && len(candidates) > req.MaxNodes {
		candidates = candidates[:req.MaxNodes]
		truncated = true
	}

	nodes := make([]GraphNode, 0, len(candidates))
	keptNodes := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		nodes = append(nodes, candidate.node)
		keptNodes[candidate.node.ID] = struct{}{}
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })

	edges := make([]GraphEdge, 0, len(reachableEdges))
	for id := range reachableEdges {
		edge, ok := edgeMap[id]
		if !ok {
			continue
		}
		if _, ok := keptNodes[edge.FromID]; !ok {
			continue
		}
		if _, ok := keptNodes[edge.ToID]; !ok {
			continue
		}
		edges = append(edges, edge)
	}
	sort.Slice(edges, func(i, j int) bool { return edges[i].ID < edges[j].ID })

	return &NeighborhoodResponse{
		Meta:      newQueryMeta(req.Meta.SpaceID, e.now()),
		Nodes:     nodes,
		Edges:     edges,
		Truncated: truncated,
	}, nil
}

// timelineEntry pairs an event with the position it holds in its own record's
// history. A record's events are derived in causal order (a fact's creation,
// then the transitions its revision log recorded), so that position is what
// orders two of the record's events recorded at the same instant. The timestamp
// alone cannot order them: a coarse platform clock can stamp ordered transitions
// with one instant, and the event ID text is not a substitute, because
// "...:retracted" sorts before "...:superseded" although it was recorded later.
type timelineEntry struct {
	event TimelineEvent
	order int
}

// timelineEntryBefore is the timeline's total event order: timestamp first, then
// a deterministic tie-break for events that share one instant. Facts and
// episodes live in maps, so their append order is not stable across runs; the
// record ID groups a record's events, the per-record causal order sequences
// them, and the event ID is the final fallback. Every component is derived from
// the records rather than from map iteration, so the order does not depend on
// which fact a map scan happened to visit first.
func timelineEntryBefore(left, right timelineEntry, descending bool) bool {
	if !left.event.Timestamp.Equal(right.event.Timestamp) {
		if descending {
			return left.event.Timestamp.After(right.event.Timestamp)
		}
		return left.event.Timestamp.Before(right.event.Timestamp)
	}
	if left.event.RecordID != right.event.RecordID {
		return left.event.RecordID < right.event.RecordID
	}
	if left.order != right.order {
		return left.order < right.order
	}
	return left.event.EventID < right.event.EventID
}

func (e *engine) Timeline(ctx context.Context, req TimelineRequest) (*TimelineResponse, error) {
	_ = ctx
	if err := validateScopeTags(req.Scope); err != nil {
		return nil, err
	}
	offset, err := decodeCursor(req.Page.Cursor)
	if err != nil {
		return nil, err
	}
	temporal := req.Temporal
	temporal.IncludeInactive = true
	e.mu.RLock()
	defer e.mu.RUnlock()
	if err := e.poisonedErrorLocked(); err != nil {
		return nil, err
	}
	spaceID := normalizeSpaceID(req.Meta.SpaceID)
	index := newTemporalIndex(e)
	anchorIDs := e.canonicalEntityIDsAtLocked(req.AnchorIDs, temporal, index)

	entries := make([]timelineEntry, 0)
	allowedEvents := req.EventTypes

	addIfAllowed := func(event TimelineEvent, order int) {
		if len(allowedEvents) > 0 && !slices.Contains(allowedEvents, event.EventType) {
			return
		}
		entries = append(entries, timelineEntry{event: event, order: order})
	}

	for _, episode := range e.episodes {
		mentioned := e.canonicalEntityIDsAtLocked(episode.MentionedEntityIDs, temporal, index)
		if episode.SpaceID != spaceID || !e.episodeVisibleAt(episode, temporal) || !matchesScopeForEpisode(episode, req.Scope, e.sources) || !matchesAnchors(anchorIDs, append([]string{episode.ID, episode.SourceID}, mentioned...)...) {
			continue
		}
		event := TimelineEvent{
			EventID:    "evt:" + episode.ID,
			EventType:  "episode",
			RecordType: "episode",
			RecordID:   episode.ID,
			Timestamp:  chooseTime(episode.ObservedAt, episode.IngestedAt),
			Summary:    summarize(episode.Content),
		}
		if !timelineEventVisible(event, temporal) {
			continue
		}
		addIfAllowed(event, 0)
	}
	// Index the append-only revision log once instead of rescanning it for every
	// fact, which would make timeline construction O(F x R).
	revisionsByFact := e.factRevisionsByFact()
	for _, fact := range e.facts {
		factRecord := e.factVersionAt(fact, temporal, index)
		if factRecord == nil || factRecord.SpaceID != spaceID || !e.matchesScopeForFact(*factRecord, req.Scope, temporal, index) || !matchesAnchors(anchorIDs, append([]string{e.canonicalEntityIDAtLocked(factRecord.SubjectID, temporal, index), e.canonicalEntityIDAtLocked(factRecord.ObjectID, temporal, index), factRecord.ID}, factRecord.SupportingEpisodeIDs...)...) {
			continue
		}
		createdEvent := TimelineEvent{
			EventID:    "evt:" + factRecord.ID + ":created",
			EventType:  "fact_created",
			RecordType: "fact",
			RecordID:   factRecord.ID,
			Timestamp:  chooseTime(factRecord.ObservedAt, factRecord.CreatedAt),
			Summary:    factRecord.Predicate,
		}
		recordOrder := 0
		if timelineEventVisible(createdEvent, temporal) {
			addIfAllowed(createdEvent, recordOrder)
			recordOrder++
		}
		for _, event := range e.factLifecycleEvents(*factRecord, revisionsByFact[factRecord.ID], temporal) {
			if !timelineEventVisible(event, temporal) {
				continue
			}
			addIfAllowed(event, recordOrder)
			recordOrder++
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		return timelineEntryBefore(entries[i], entries[j], req.Descending)
	})
	events := make([]TimelineEvent, 0, len(entries))
	for _, entry := range entries {
		events = append(events, entry.event)
	}

	eventPage, nextCursor, err := paginate(events, offset, req.Page.Limit)
	if err != nil {
		return nil, err
	}
	return &TimelineResponse{
		Meta: QueryResponseMeta{
			SpaceID:    firstNonEmpty(req.Meta.SpaceID, "default"),
			SnapshotAt: ptrTime(e.now()),
			NextCursor: nextCursor,
		},
		Events: eventPage,
	}, nil
}

// factRevisionsByFact groups the append-only revision log by fact ID in a
// single pass. Timeline builds it once per invocation so lifecycle derivation
// stays O(F + R) instead of rescanning every revision once per fact.
func (e *engine) factRevisionsByFact() map[string][]FactRevision {
	index := make(map[string][]FactRevision, len(e.facts))
	for _, revision := range e.factRevisions {
		index[revision.FactID] = append(index[revision.FactID], revision)
	}
	return index
}

// factLifecycleEvents derives a fact's supersede and retract events from its
// append-only revisions. Deriving them from revisions instead of the fact's
// current status keeps earlier transitions visible: retracting a superseded
// fact must not erase the supersession from the timeline.
//
// revisions is the fact's slice from the per-invocation index built by
// factRevisionsByFact. It is Timeline-local scratch and is sorted in place.
func (e *engine) factLifecycleEvents(fact Fact, revisions []FactRevision, filter TemporalFilter) []TimelineEvent {
	if len(revisions) == 0 {
		// Facts loaded from state without revisions fall back to their current
		// status so legacy stores keep reporting lifecycle events.
		revisions = []FactRevision{newFactRevision("", fact, "", fact.UpdatedAt)}
	}
	sort.Slice(revisions, func(i, j int) bool {
		// Ascending order: i sorts before j exactly when j does not come after i.
		return revisionComesAfter(revisions[j].ID, revisions[j].TxTime, revisions[i].ID, revisions[i].TxTime)
	})

	events := make([]TimelineEvent, 0, 2)
	seen := make(map[string]struct{}, 2)
	emit := func(suffix, eventType, summary string, at time.Time) {
		if at.IsZero() {
			return
		}
		if _, ok := seen[suffix]; ok {
			return
		}
		seen[suffix] = struct{}{}
		events = append(events, TimelineEvent{
			EventID:    "evt:" + fact.ID + ":" + suffix,
			EventType:  eventType,
			RecordType: "fact",
			RecordID:   fact.ID,
			Timestamp:  at,
			Summary:    summary,
		})
	}

	for _, revision := range revisions {
		if !e.factVisibleAt(revision.toFact(), filter) {
			continue
		}
		switch revision.Status {
		case factStatusSuperseded:
			emit("superseded", "fact_superseded", revision.Predicate, revision.UpdatedAt)
		case factStatusRetracted:
			emit("retracted", "fact_retracted", revision.RetractionReason, chooseTime(revision.RetractedAt, revision.UpdatedAt))
		}
	}
	return events
}

func (e *engine) Provenance(ctx context.Context, req ProvenanceRequest) (*ProvenanceResponse, error) {
	_ = ctx
	e.mu.RLock()
	defer e.mu.RUnlock()
	if err := e.poisonedErrorLocked(); err != nil {
		return nil, err
	}
	spaceID := normalizeSpaceID(req.Meta.SpaceID)
	index := newTemporalIndex(e)
	maxDepth := req.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 8
	}

	root := ProvenanceNode{ID: req.ID, Type: strings.Title(req.Kind), Label: req.ID}
	nodes := make([]ProvenanceNode, 0)
	edges := make([]ProvenanceEdge, 0)
	addNode := func(node ProvenanceNode, depth int) bool {
		if depth > maxDepth {
			return false
		}
		nodes = append(nodes, node)
		return true
	}
	addEdge := func(edge ProvenanceEdge, depth int) bool {
		if depth > maxDepth {
			return false
		}
		edges = append(edges, edge)
		return true
	}

	switch req.Kind {
	case "fact":
		fact, ok := e.facts[req.ID]
		factRecord := e.factVersionAt(fact, req.Temporal, index)
		if !ok || factRecord == nil || factRecord.SpaceID != spaceID {
			return nil, errorf(ErrFactNotFound, "fact not found", map[string]any{"fact_id": req.ID}, nil)
		}
		root.Label = factRecord.Predicate
		root.Meta = factProvenanceMeta(*factRecord)
		nodes = append(nodes, root)
		for _, episodeID := range factRecord.SupportingEpisodeIDs {
			episode, ok := e.episodes[episodeID]
			if !ok || episode.SpaceID != spaceID || !e.episodeVisibleAt(episode, req.Temporal) {
				continue
			}
			if !addNode(ProvenanceNode{ID: episode.ID, Type: "Episode", Label: episode.Kind}, 1) {
				continue
			}
			addEdge(ProvenanceEdge{ID: compositeID("prov", "ASSERTS", episode.ID, fact.ID), Type: "ASSERTS", FromID: episode.ID, ToID: fact.ID}, 1)
			if maxDepth < 2 {
				continue
			}
			if source, ok := e.sources[episode.SourceID]; ok {
				if source.SpaceID != spaceID || !e.sourceVisibleAt(source, req.Temporal) {
					continue
				}
				if addNode(ProvenanceNode{ID: source.ID, Type: "Source", Label: source.Kind}, 2) {
					addEdge(ProvenanceEdge{ID: compositeID("prov", "FROM_SOURCE", episode.ID, source.ID), Type: "FROM_SOURCE", FromID: episode.ID, ToID: source.ID}, 2)
				}
			}
		}
		if nextID, _ := factRecord.Metadata["superseded_by"].(string); nextID != "" && maxDepth >= 1 {
			if nextFact, ok := e.facts[nextID]; ok && nextFact.SpaceID == spaceID {
				nextRecord := e.factVersionAt(nextFact, req.Temporal, index)
				if nextRecord != nil && addNode(ProvenanceNode{ID: nextRecord.ID, Type: "Fact", Label: nextRecord.Predicate, Meta: factProvenanceMeta(*nextRecord)}, 1) {
					addEdge(ProvenanceEdge{ID: compositeID("prov", "SUPERSEDES", nextFact.ID, fact.ID), Type: "SUPERSEDES", FromID: nextFact.ID, ToID: fact.ID}, 1)
				}
			}
		}
		previousIDs := map[string]bool{}
		for _, previousID := range metadataStringIDs(factRecord.Metadata["supersedes"]) {
			previousIDs[previousID] = true
		}
		for _, candidate := range e.facts {
			if previousID, _ := candidate.Metadata["superseded_by"].(string); previousID == factRecord.ID {
				previousIDs[candidate.ID] = true
			}
		}
		if len(previousIDs) > 0 && maxDepth >= 1 {
			for previousID := range previousIDs {
				if previousFact, ok := e.facts[previousID]; ok && previousFact.SpaceID == spaceID {
					previousRecord := e.factVersionAt(previousFact, req.Temporal, index)
					if previousRecord != nil && addNode(ProvenanceNode{ID: previousRecord.ID, Type: "Fact", Label: previousRecord.Predicate, Meta: factProvenanceMeta(*previousRecord)}, 1) {
						addEdge(ProvenanceEdge{ID: compositeID("prov", "SUPERSEDES", fact.ID, previousFact.ID), Type: "SUPERSEDES", FromID: fact.ID, ToID: previousFact.ID}, 1)
					}
				}
			}
		}
	case "entity":
		entity, ok := e.entities[req.ID]
		entityRecord := e.entityVersionAt(entity, req.Temporal, index)
		if !ok || entityRecord == nil || entityRecord.SpaceID != spaceID {
			return nil, errorf(ErrEntityNotFound, "entity not found", map[string]any{"entity_id": req.ID}, nil)
		}
		root.Label = entityRecord.CanonicalName
		nodes = append(nodes, root)
		canonicalID := e.canonicalEntityIDAtLocked(entityRecord.ID, req.Temporal, index)
		for _, fact := range e.facts {
			factRecord := e.factVersionAt(fact, req.Temporal, index)
			if factRecord == nil || factRecord.SpaceID != spaceID {
				continue
			}
			// A fact attached to a merged duplicate counts as attached to the
			// canonical entity the anchor resolves to.
			subjectID := e.canonicalEntityIDAtLocked(factRecord.SubjectID, req.Temporal, index)
			objectID := e.canonicalEntityIDAtLocked(factRecord.ObjectID, req.Temporal, index)
			if subjectID != canonicalID && objectID != canonicalID {
				continue
			}
			if !addNode(ProvenanceNode{ID: factRecord.ID, Type: "Fact", Label: factRecord.Predicate}, 1) {
				continue
			}
			edgeType := "SUBJECT"
			if objectID == canonicalID {
				edgeType = "OBJECT"
			}
			addEdge(ProvenanceEdge{ID: compositeID("prov", edgeType, factRecord.ID, entityRecord.ID), Type: edgeType, FromID: factRecord.ID, ToID: entityRecord.ID}, 1)
			if maxDepth < 2 {
				continue
			}
			for _, episodeID := range factRecord.SupportingEpisodeIDs {
				episode, ok := e.episodes[episodeID]
				if !ok || episode.SpaceID != spaceID || !e.episodeVisibleAt(episode, req.Temporal) {
					continue
				}
				if addNode(ProvenanceNode{ID: episode.ID, Type: "Episode", Label: episode.Kind}, 2) {
					addEdge(ProvenanceEdge{ID: compositeID("prov", "ASSERTS", episode.ID, factRecord.ID), Type: "ASSERTS", FromID: episode.ID, ToID: factRecord.ID}, 2)
				}
			}
			if nextID, _ := factRecord.Metadata["superseded_by"].(string); nextID != "" && maxDepth >= 2 {
				nextFact, ok := e.facts[nextID]
				nextRecord := e.factVersionAt(nextFact, req.Temporal, index)
				if ok && nextRecord != nil && nextRecord.SpaceID == spaceID && addNode(ProvenanceNode{ID: nextRecord.ID, Type: "Fact", Label: nextRecord.Predicate, Meta: factProvenanceMeta(*nextRecord)}, 2) {
					addEdge(ProvenanceEdge{ID: compositeID("prov", "SUPERSEDES", nextFact.ID, fact.ID), Type: "SUPERSEDES", FromID: nextFact.ID, ToID: fact.ID}, 2)
				}
			}
		}
	case "episode":
		episode, ok := e.episodes[req.ID]
		if !ok || episode.SpaceID != spaceID || !e.episodeVisibleAt(episode, req.Temporal) {
			return nil, errorf(ErrQueryFailed, "episode not found", map[string]any{"episode_id": req.ID}, nil)
		}
		root.Label = episode.Kind
		nodes = append(nodes, root)
		if source, ok := e.sources[episode.SourceID]; ok {
			if source.SpaceID == spaceID && addNode(ProvenanceNode{ID: source.ID, Type: "Source", Label: source.Kind}, 1) {
				addEdge(ProvenanceEdge{ID: compositeID("prov", "FROM_SOURCE", episode.ID, source.ID), Type: "FROM_SOURCE", FromID: episode.ID, ToID: source.ID}, 1)
			}
		}
		if maxDepth >= 1 {
			for _, fact := range e.facts {
				factRecord := e.factVersionAt(fact, req.Temporal, index)
				if factRecord == nil || factRecord.SpaceID != spaceID || !slices.Contains(factRecord.SupportingEpisodeIDs, episode.ID) {
					continue
				}
				if addNode(ProvenanceNode{ID: factRecord.ID, Type: "Fact", Label: factRecord.Predicate}, 1) {
					addEdge(ProvenanceEdge{ID: compositeID("prov", "ASSERTS", episode.ID, factRecord.ID), Type: "ASSERTS", FromID: episode.ID, ToID: factRecord.ID}, 1)
				}
			}
		}
	default:
		return nil, errorf(ErrInputInvalid, "unsupported provenance kind", map[string]any{"kind": req.Kind}, nil)
	}

	return &ProvenanceResponse{
		Meta:  newQueryMeta(req.Meta.SpaceID, e.now()),
		Root:  root,
		Nodes: dedupeProvNodes(nodes),
		Edges: dedupeProvEdges(edges),
	}, nil
}

// factLookupHits projects looked-up facts onto the hit shape used to assemble
// page-scoped includes.
func factLookupHits(facts []Fact) []SearchHit {
	hits := make([]SearchHit, 0, len(facts))
	for _, fact := range facts {
		hits = append(hits, SearchHit{HitType: "fact", RecordID: fact.ID})
	}
	return hits
}

// assembleIncludes builds the IncludedRecords for the returned page only. It
// selects the page first and assembles just the support reachable from that
// page, so a small page cannot leak the support of unreturned hits or repeat it
// on every page. Callers must not assemble includes for unreturned matches.
//
// Shaping is delegated to AssembleIncludedRecords so the core engine honors the
// canonical flag implications and dedupes shared support.
func (e *engine) assembleIncludes(include Include, scope ScopeFilter, temporal TemporalFilter, page []SearchHit, spaceID string, index *temporalIndex) IncludedRecords {
	resolve := func(kind, id string) (any, bool) {
		switch kind {
		case "fact":
			fact, ok := e.facts[id]
			if !ok {
				return nil, false
			}
			version := e.factVersionAt(fact, temporal, index)
			if version == nil || version.SpaceID != spaceID || !e.matchesScopeForFact(*version, scope, temporal, index) {
				return nil, false
			}
			return version, true
		case "episode":
			episode, ok := e.episodes[id]
			if !ok || episode.SpaceID != spaceID || !e.episodeVisibleAt(episode, temporal) || !matchesScopeForEpisode(episode, scope, e.sources) {
				return nil, false
			}
			return &episode, true
		case "entity":
			canonicalID := e.canonicalEntityIDAtLocked(id, temporal, index)
			entity, ok := e.entities[canonicalID]
			if !ok {
				return nil, false
			}
			version := e.entityVersionAt(entity, temporal, index)
			if version == nil || version.SpaceID != spaceID || entityMarkedDuplicate(*version) || !matchesEntityType(*version, scope.EntityTypes) || !matchesScopeTags(version.Tags, scope) {
				return nil, false
			}
			return version, true
		case "source":
			source, ok := e.sources[id]
			if !ok || source.SpaceID != spaceID || !e.sourceVisibleAt(source, temporal) {
				return nil, false
			}
			return &source, true
		default:
			return nil, false
		}
	}
	return AssembleIncludedRecords(include, page, resolve)
}

// dedupeIncluded collapses duplicate included records and deep-copies every
// record it emits. The clone is what keeps engine-owned metadata maps from
// escaping the engine lock: callers receive fresh copies, so mutating a
// response can never mutate stored state without revisions or persistence.
func dedupeIncluded(in IncludedRecords) IncludedRecords {
	return IncludedRecords{
		Episodes: dedupeEpisodes(in.Episodes),
		Entities: dedupeEntities(in.Entities),
		Facts:    dedupeFacts(in.Facts),
		Sources:  dedupeSources(in.Sources),
	}
}

func dedupeEpisodes(items []Episode) []Episode {
	seen := make(map[string]Episode)
	for _, item := range items {
		seen[item.ID] = *cloneEpisode(item)
	}
	out := make([]Episode, 0, len(seen))
	for _, item := range seen {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func dedupeEntities(items []Entity) []Entity {
	seen := make(map[string]Entity)
	for _, item := range items {
		seen[item.ID] = *cloneEntity(item)
	}
	out := make([]Entity, 0, len(seen))
	for _, item := range seen {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func dedupeFacts(items []Fact) []Fact {
	seen := make(map[string]Fact)
	for _, item := range items {
		seen[item.ID] = *cloneFact(item)
	}
	out := make([]Fact, 0, len(seen))
	for _, item := range seen {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func dedupeSources(items []Source) []Source {
	seen := make(map[string]Source)
	for _, item := range items {
		seen[item.ID] = *cloneSource(item)
	}
	out := make([]Source, 0, len(seen))
	for _, item := range seen {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func dedupeProvNodes(items []ProvenanceNode) []ProvenanceNode {
	seen := make(map[string]ProvenanceNode)
	for _, item := range items {
		seen[item.ID] = item
	}
	out := make([]ProvenanceNode, 0, len(seen))
	for _, item := range seen {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func dedupeProvEdges(items []ProvenanceEdge) []ProvenanceEdge {
	seen := make(map[string]ProvenanceEdge)
	for _, item := range items {
		seen[item.ID] = item
	}
	out := make([]ProvenanceEdge, 0, len(seen))
	for _, item := range seen {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func newQueryMeta(spaceID string, now time.Time) QueryResponseMeta {
	return QueryResponseMeta{
		SpaceID:    firstNonEmpty(spaceID, "default"),
		SnapshotAt: &now,
	}
}

func pageLimit(limit, total int) int {
	if limit <= 0 || limit > total {
		return total
	}
	return limit
}

func paginate[T any](items []T, offset, limit int) ([]T, string, error) {
	if offset < 0 {
		return nil, "", errorf(ErrQueryFailed, "cursor offset is invalid", nil, nil)
	}
	if offset > len(items) {
		return []T{}, "", nil
	}
	pageSize := pageLimit(limit, len(items)-offset)
	if pageSize < 0 {
		pageSize = 0
	}
	end := offset + pageSize
	page := items[offset:end]
	if end >= len(items) {
		return page, "", nil
	}
	return page, encodeCursor(end), nil
}

func decodeCursor(cursor string) (int, error) {
	if strings.TrimSpace(cursor) == "" {
		return 0, nil
	}
	if !strings.HasPrefix(cursor, "offset:") {
		return 0, errorf(ErrInputInvalid, "page cursor is invalid", nil, nil)
	}
	offset, err := strconv.Atoi(strings.TrimPrefix(cursor, "offset:"))
	if err != nil || offset < 0 {
		return 0, errorf(ErrInputInvalid, "page cursor is invalid", nil, nil)
	}
	return offset, nil
}

func encodeCursor(offset int) string {
	return fmt.Sprintf("offset:%d", offset)
}
