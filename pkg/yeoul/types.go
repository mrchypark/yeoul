package yeoul

import (
	"context"
	"time"
)

// EntityID returns the deterministic entity ID generated from entity identity
// fields. The readable slug keeps IDs recognizable; the fingerprint suffix
// keeps case, separator, and whitespace-distinct identities distinct.
func EntityID(namespace, entityType, canonical string) string {
	return readableIdentitySlug(namespace, entityType, canonical) + "~" + identityFingerprint(namespace, entityType, canonical)
}

type Engine interface {
	Close(ctx context.Context) error

	IngestEpisode(ctx context.Context, input EpisodeInput) (*EpisodeResult, error)
	IngestBatch(ctx context.Context, input BatchInput) (*BatchResult, error)
	UpsertEntity(ctx context.Context, input EntityInput) (*Entity, error)
	AssertFact(ctx context.Context, input FactInput) (*Fact, error)
	SupersedeFact(ctx context.Context, factID string, input FactInput, reason string) (*SupersedeFactResult, error)
	RetractFact(ctx context.Context, factID string, reason string) (*RetractFactResult, error)

	GetRecord(ctx context.Context, req GetRecordRequest) (*GetRecordResponse, error)
	Search(ctx context.Context, req SearchRequest) (*SearchResponse, error)
	LookupFacts(ctx context.Context, req FactLookupRequest) (*FactLookupResponse, error)
	Neighborhood(ctx context.Context, req NeighborhoodRequest) (*NeighborhoodResponse, error)
	Timeline(ctx context.Context, req TimelineRequest) (*TimelineResponse, error)
	Provenance(ctx context.Context, req ProvenanceRequest) (*ProvenanceResponse, error)
	ResolveEntity(ctx context.Context, req EntityResolveRequest) (*EntityResolveResponse, error)
	Briefing(ctx context.Context, req BriefingRequest) (*BriefingResponse, error)
	ReflectWorklist(ctx context.Context, req ReflectWorklistRequest) (*ReflectWorklistResponse, error)

	GetEpisode(ctx context.Context, id string) (*Episode, error)
	GetEntity(ctx context.Context, id string) (*Entity, error)
	GetFact(ctx context.Context, id string) (*Fact, error)
	GetSource(ctx context.Context, id string) (*Source, error)
}

// EntityResolveRequest looks an entity up by identity tuple instead of by ID.
// The ID itself is a hash of the exact tuple, so a caller that only knows the
// identity cannot compute the canonical ID when the stored namespace or type
// drifted (issue #139).
type EntityResolveRequest struct {
	SpaceID       string `json:"space_id,omitempty"`
	Namespace     string `json:"namespace,omitempty"`
	Type          string `json:"type"`
	CanonicalName string `json:"canonical_name,omitempty"`
	StableKey     string `json:"stable_key,omitempty"`

	// IncludeKeyDrift widens the identity rule for the upsert near-duplicate
	// guard: a stored entity that carries a stable key also matches a request
	// that carries none (and the reverse) when the display names overlap. It
	// stays off for ordinary identity resolution, where a stable key is a
	// stronger identity claim than a display name.
	IncludeKeyDrift bool `json:"include_key_drift,omitempty"`
	// IncludeMarkedDuplicates is reserved for mutation guards that must detect
	// an existing merge marker instead of treating it as absent.
	IncludeMarkedDuplicates bool `json:"include_marked_duplicates,omitempty"`
	// IncludeFuzzy enables entropy-gated, token/number-compatible trigram
	// fuzzy matching with optional hub-damped co-occurrence scoring.
	IncludeFuzzy bool `json:"include_fuzzy,omitempty"`
	// FuzzyThreshold sets the minimum similarity score in (0, 1] for
	// IncludeFuzzy (defaults to 0.75 when <= 0).
	FuzzyThreshold float64 `json:"fuzzy_threshold,omitempty"`
	// CooccurringEntityIDs optionally supplies known co-occurring entity IDs
	// for hub-damped (1/sqrt(degree)) co-occurrence scoring during fuzzy resolution.
	CooccurringEntityIDs []string `json:"cooccurring_entity_ids,omitempty"`
}

// FuzzyEntityMatch reports one fuzzy candidate entity and its similarity score.
type FuzzyEntityMatch struct {
	Entity Entity  `json:"entity"`
	Score  float64 `json:"score"`
}

// EntityResolveResponse reports every entity that matches an identity tuple.
// Matches is never reduced to a single winner: a caller that sees more than one
// match has an ambiguity to resolve, not a canonical entity to guess at.
type EntityResolveResponse struct {
	// Matches are all matching entities, ordered by ID.
	Matches []Entity `json:"matches"`
	// Drifted is the subset of Matches that only matched after tolerating
	// namespace/type or display-name drift.
	Drifted []Entity `json:"drifted,omitempty"`
	// FuzzyMatches are additional candidates discovered when IncludeFuzzy is
	// enabled, ordered by Score descending then ID ascending.
	FuzzyMatches []FuzzyEntityMatch `json:"fuzzy_matches,omitempty"`
}

// Snapshotter is implemented by engines that can expose a consistent database snapshot.
type Snapshotter interface {
	Snapshot(ctx context.Context) (*DatabaseSnapshot, error)
}

// Snapshot returns a full-fidelity snapshot without expanding the core Engine interface.
func Snapshot(ctx context.Context, eng Engine) (*DatabaseSnapshot, error) {
	snapshotter, ok := eng.(Snapshotter)
	if !ok {
		return nil, errorf(ErrNotSupported, "engine does not support database snapshots", nil, nil)
	}
	return snapshotter.Snapshot(ctx)
}

// DatabaseSnapshot is a consistent, full-fidelity copy of persisted Yeoul state.
type DatabaseSnapshot struct {
	Version             int                           `json:"version"`
	Sequence            uint64                        `json:"sequence"`
	Sources             map[string]Source             `json:"sources"`
	Episodes            map[string]Episode            `json:"episodes"`
	Entities            map[string]Entity             `json:"entities"`
	Facts               map[string]Fact               `json:"facts"`
	FactRevisions       map[string]FactRevision       `json:"fact_revisions,omitempty"`
	EntityRevisions     map[string]EntityRevision     `json:"entity_revisions,omitempty"`
	MigrationWatermarks map[string]MigrationWatermark `json:"migration_watermarks,omitempty"`
}

type SourceInput struct {
	ID          string         `json:"id,omitempty"`
	SpaceID     string         `json:"space_id,omitempty"`
	Kind        string         `json:"kind,omitempty"`
	URI         string         `json:"uri,omitempty"`
	ExternalRef string         `json:"external_ref,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

type EpisodeInput struct {
	ID                 string         `json:"id,omitempty"`
	SpaceID            string         `json:"space_id,omitempty"`
	Kind               string         `json:"kind"`
	Content            string         `json:"content"`
	SourceID           string         `json:"source_id,omitempty"`
	Source             SourceInput    `json:"source,omitempty"`
	GroupID            string         `json:"group_id,omitempty"`
	MentionedEntityIDs []string       `json:"mentioned_entity_ids,omitempty"`
	Tags               []string       `json:"tags,omitempty"`
	ObservedAt         time.Time      `json:"observed_at,omitempty"`
	Metadata           map[string]any `json:"metadata,omitempty"`
}

type EntityInput struct {
	ID            string         `json:"id,omitempty"`
	SpaceID       string         `json:"space_id,omitempty"`
	Namespace     string         `json:"namespace,omitempty"`
	Type          string         `json:"type"`
	CanonicalName string         `json:"canonical_name"`
	StableKey     string         `json:"stable_key,omitempty"`
	Aliases       []string       `json:"aliases,omitempty"`
	Tags          []string       `json:"tags,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
}

type FactInput struct {
	ID                   string         `json:"id,omitempty"`
	SpaceID              string         `json:"space_id,omitempty"`
	Predicate            string         `json:"predicate"`
	SubjectID            string         `json:"subject_id"`
	ObjectID             string         `json:"object_id,omitempty"`
	ValueText            string         `json:"value_text,omitempty"`
	Confidence           float64        `json:"confidence,omitempty"`
	Status               string         `json:"status,omitempty"`
	ValidFrom            time.Time      `json:"valid_from,omitempty"`
	ValidTo              time.Time      `json:"valid_to,omitempty"`
	ObservedAt           time.Time      `json:"observed_at,omitempty"`
	SupportingEpisodeIDs []string       `json:"supporting_episode_ids,omitempty"`
	Cardinality          string         `json:"cardinality,omitempty"`
	Tags                 []string       `json:"tags,omitempty"`
	Metadata             map[string]any `json:"metadata,omitempty"`
}

type Source struct {
	ID          string         `json:"id"`
	SpaceID     string         `json:"space_id,omitempty"`
	Kind        string         `json:"kind,omitempty"`
	URI         string         `json:"uri,omitempty"`
	ExternalRef string         `json:"external_ref,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
}

type Episode struct {
	ID                 string         `json:"id"`
	SpaceID            string         `json:"space_id,omitempty"`
	Kind               string         `json:"kind"`
	Content            string         `json:"content"`
	SourceID           string         `json:"source_id,omitempty"`
	GroupID            string         `json:"group_id,omitempty"`
	MentionedEntityIDs []string       `json:"mentioned_entity_ids,omitempty"`
	Tags               []string       `json:"tags,omitempty"`
	ObservedAt         time.Time      `json:"observed_at,omitempty"`
	IngestedAt         time.Time      `json:"ingested_at"`
	Metadata           map[string]any `json:"metadata,omitempty"`
}

type Entity struct {
	ID            string         `json:"id"`
	SpaceID       string         `json:"space_id,omitempty"`
	Namespace     string         `json:"namespace,omitempty"`
	Type          string         `json:"type"`
	CanonicalName string         `json:"canonical_name"`
	Aliases       []string       `json:"aliases,omitempty"`
	Tags          []string       `json:"tags,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
}

type Fact struct {
	ID                   string         `json:"id"`
	SpaceID              string         `json:"space_id,omitempty"`
	Predicate            string         `json:"predicate"`
	SubjectID            string         `json:"subject_id"`
	ObjectID             string         `json:"object_id,omitempty"`
	ValueText            string         `json:"value_text,omitempty"`
	Confidence           float64        `json:"confidence,omitempty"`
	Status               string         `json:"status"`
	ValidFrom            time.Time      `json:"valid_from,omitempty"`
	ValidTo              time.Time      `json:"valid_to,omitempty"`
	ObservedAt           time.Time      `json:"observed_at,omitempty"`
	CreatedAt            time.Time      `json:"created_at"`
	UpdatedAt            time.Time      `json:"updated_at"`
	RetractedAt          time.Time      `json:"retracted_at,omitempty"`
	RetractionReason     string         `json:"retraction_reason,omitempty"`
	SupportingEpisodeIDs []string       `json:"supporting_episode_ids,omitempty"`
	Tags                 []string       `json:"tags,omitempty"`
	Metadata             map[string]any `json:"metadata,omitempty"`
}

type MigrationWatermark struct {
	ID        string         `json:"id"`
	AppliedAt time.Time      `json:"applied_at"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

type FactRevision struct {
	ID                   string         `json:"id"`
	FactID               string         `json:"fact_id"`
	SpaceID              string         `json:"space_id,omitempty"`
	RevisionKind         string         `json:"revision_kind"`
	TxTime               time.Time      `json:"tx_time"`
	Predicate            string         `json:"predicate"`
	SubjectID            string         `json:"subject_id"`
	ObjectID             string         `json:"object_id,omitempty"`
	ValueText            string         `json:"value_text,omitempty"`
	Confidence           float64        `json:"confidence,omitempty"`
	Status               string         `json:"status"`
	ValidFrom            time.Time      `json:"valid_from,omitempty"`
	ValidTo              time.Time      `json:"valid_to,omitempty"`
	ObservedAt           time.Time      `json:"observed_at,omitempty"`
	CreatedAt            time.Time      `json:"created_at"`
	UpdatedAt            time.Time      `json:"updated_at"`
	RetractedAt          time.Time      `json:"retracted_at,omitempty"`
	RetractionReason     string         `json:"retraction_reason,omitempty"`
	SupportingEpisodeIDs []string       `json:"supporting_episode_ids,omitempty"`
	Tags                 []string       `json:"tags,omitempty"`
	Metadata             map[string]any `json:"metadata,omitempty"`
}

type EntityRevision struct {
	ID            string         `json:"id"`
	EntityID      string         `json:"entity_id"`
	SpaceID       string         `json:"space_id,omitempty"`
	RevisionKind  string         `json:"revision_kind"`
	TxTime        time.Time      `json:"tx_time"`
	Namespace     string         `json:"namespace,omitempty"`
	Type          string         `json:"type"`
	CanonicalName string         `json:"canonical_name"`
	Aliases       []string       `json:"aliases,omitempty"`
	Tags          []string       `json:"tags,omitempty"`
	Metadata      map[string]any `json:"metadata,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
}

type EpisodeResult struct {
	EpisodeID string `json:"episode_id"`
	SourceID  string `json:"source_id,omitempty"`
	Created   bool   `json:"created"`
}

type BatchInput struct {
	Episodes        []EpisodeInput   `json:"episodes,omitempty"`
	Entities        []EntityInput    `json:"entities,omitempty"`
	Facts           []FactInput      `json:"facts,omitempty"`
	EntityRevisions []EntityRevision `json:"entity_revisions,omitempty"`
	FactRevisions   []FactRevision   `json:"fact_revisions,omitempty"`
}

type BatchResult struct {
	EpisodeIDs []string `json:"episode_ids,omitempty"`
	EntityIDs  []string `json:"entity_ids,omitempty"`
	FactIDs    []string `json:"fact_ids,omitempty"`
}

type SupersedeFactResult struct {
	OldFactID string `json:"old_fact_id"`
	NewFactID string `json:"new_fact_id"`
}

type RetractFactResult struct {
	FactID string `json:"fact_id"`
	Status string `json:"status"`
}

type QueryMeta struct {
	RequestID string            `json:"request_id,omitempty"`
	SpaceID   string            `json:"space_id,omitempty"`
	Tags      map[string]string `json:"tags,omitempty"`
}

// TagGroupFilter represents a recursive boolean AST over record tags.
// Each node must specify exactly one of Tag, Any, All, or Not.
type TagGroupFilter struct {
	Tag string           `json:"tag,omitempty"`
	Any []TagGroupFilter `json:"any,omitempty"`
	All []TagGroupFilter `json:"all,omitempty"`
	Not *TagGroupFilter  `json:"not,omitempty"`
}

type ScopeFilter struct {
	GroupIDs    []string        `json:"group_ids,omitempty"`
	SourceKinds []string        `json:"source_kinds,omitempty"`
	SourceIDs   []string        `json:"source_ids,omitempty"`
	EntityTypes []string        `json:"entity_types,omitempty"`
	FactStatus  []string        `json:"fact_status,omitempty"`
	Tags        []string        `json:"tags,omitempty"`
	TagsMatch   string          `json:"tags_match,omitempty"`
	TagGroup    *TagGroupFilter `json:"tag_group,omitempty"`
}

type TemporalFilter struct {
	AsOf            *time.Time `json:"as_of,omitempty"`
	ValidAt         *time.Time `json:"valid_at,omitempty"`
	ObservedFrom    *time.Time `json:"observed_from,omitempty"`
	ObservedTo      *time.Time `json:"observed_to,omitempty"`
	ValidFrom       *time.Time `json:"valid_from,omitempty"`
	ValidTo         *time.Time `json:"valid_to,omitempty"`
	IncludeInactive bool       `json:"include_inactive,omitempty"`
}

type Page struct {
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

type Include struct {
	Provenance         bool `json:"provenance,omitempty"`
	SupportingFacts    bool `json:"supporting_facts,omitempty"`
	SupportingEpisodes bool `json:"supporting_episodes,omitempty"`
	RelatedEntities    bool `json:"related_entities,omitempty"`
	Snippets           bool `json:"snippets,omitempty"`
}

type QueryResponseMeta struct {
	RequestID   string     `json:"request_id,omitempty"`
	SpaceID     string     `json:"space_id,omitempty"`
	SnapshotAt  *time.Time `json:"snapshot_at,omitempty"`
	NextCursor  string     `json:"next_cursor,omitempty"`
	TotalApprox *int64     `json:"total_approx,omitempty"`
}

type GetRecordRequest struct {
	Meta     QueryMeta      `json:"meta,omitempty"`
	Kind     string         `json:"kind"`
	ID       string         `json:"id"`
	Temporal TemporalFilter `json:"temporal,omitempty"`
	Include  Include        `json:"include,omitempty"`
}

type GetRecordResponse struct {
	Meta   QueryResponseMeta `json:"meta"`
	Kind   string            `json:"kind"`
	Record any               `json:"record"`
}

type SearchMode string

const (
	SearchModeHybrid   SearchMode = "hybrid"
	SearchModeKeyword  SearchMode = "keyword"
	SearchModeSemantic SearchMode = "semantic"
	SearchModeFullText SearchMode = "fulltext"
)

type SearchRerankMode string

const (
	SearchRerankNone            SearchRerankMode = ""
	SearchRerankRRF             SearchRerankMode = "rrf"
	SearchRerankNodeDistance    SearchRerankMode = "node_distance"
	SearchRerankEpisodeMentions SearchRerankMode = "episode_mentions"
	SearchRerankMMR             SearchRerankMode = "mmr"
)

// SearchRanking configures optional deterministic ranking signals, bounded
// graph expansion controls, and post-retrieval reranking.
type SearchRanking struct {
	// RecencyWeight applies a conservative multiplicative recency boost in [0, 1]
	// using coarse calendar-period recency (aging from period end, capped at 0.5).
	RecencyWeight float64 `json:"recency_weight,omitempty"`
	// ConfidenceWeight applies a conservative multiplicative boost in [0, 1]
	// based on Fact.Confidence.
	ConfidenceWeight float64 `json:"confidence_weight,omitempty"`
	// ProofCountWeight applies a conservative multiplicative corroboration boost
	// in [0, 1] based on len(Fact.SupportingEpisodeIDs).
	ProofCountWeight float64 `json:"proof_count_weight,omitempty"`
	// GraphHops overrides default graph expansion depth (0 = default 2, 1..4).
	GraphHops int `json:"graph_hops,omitempty"`
	// MaxPerNodeFanout caps facts expanded per seed node to protect against hub
	// explosion (0 = unlimited).
	MaxPerNodeFanout int `json:"max_per_node_fanout,omitempty"`
	// Rerank selects an optional deterministic post-retrieval reranker.
	Rerank SearchRerankMode `json:"rerank,omitempty"`
	// CenterNodeID is the anchor entity ID used by SearchRerankNodeDistance.
	// When empty, falls back to the first entry in SearchRequest.AnchorIDs.
	CenterNodeID string `json:"center_node_id,omitempty"`
	// MMRLambda controls relevance vs diversity in [0, 1] for SearchRerankMMR
	// (0 defaults to 0.5).
	MMRLambda float64 `json:"mmr_lambda,omitempty"`
	// ArmBoosts optionally specifies rank-space RRF divisors (>= 1.0) per arm
	// ("lexical", "fts", "graph") using 1 / (k + rank/d).
	ArmBoosts map[string]float64 `json:"arm_boosts,omitempty"`
}

type SearchRequest struct {
	Meta       QueryMeta      `json:"meta,omitempty"`
	QueryText  string         `json:"query_text"`
	Mode       SearchMode     `json:"mode,omitempty"`
	Scope      ScopeFilter    `json:"scope,omitempty"`
	Temporal   TemporalFilter `json:"temporal,omitempty"`
	AnchorIDs  []string       `json:"anchor_ids,omitempty"`
	Predicates []string       `json:"predicates,omitempty"`
	Types      []string       `json:"types,omitempty"`
	MinScore   *float64       `json:"min_score,omitempty"`
	Ranking    *SearchRanking `json:"ranking,omitempty"`
	Include    Include        `json:"include,omitempty"`
	Page       Page           `json:"page,omitempty"`
}

type SearchHit struct {
	HitID       string   `json:"hit_id"`
	HitType     string   `json:"hit_type"`
	RecordID    string   `json:"record_id"`
	Score       float64  `json:"score"`
	MatchedText string   `json:"matched_text,omitempty"`
	Reasons     []string `json:"reasons,omitempty"`
}

type IncludedRecords struct {
	Episodes []Episode `json:"episodes,omitempty"`
	Entities []Entity  `json:"entities,omitempty"`
	Facts    []Fact    `json:"facts,omitempty"`
	Sources  []Source  `json:"sources,omitempty"`
}

type SearchResponse struct {
	Meta     QueryResponseMeta `json:"meta"`
	Hits     []SearchHit       `json:"hits"`
	Included IncludedRecords   `json:"included,omitempty"`
}

type FactLookupRequest struct {
	Meta       QueryMeta      `json:"meta,omitempty"`
	Scope      ScopeFilter    `json:"scope,omitempty"`
	Temporal   TemporalFilter `json:"temporal,omitempty"`
	SubjectIDs []string       `json:"subject_ids,omitempty"`
	Predicates []string       `json:"predicates,omitempty"`
	ObjectIDs  []string       `json:"object_ids,omitempty"`
	ObjectText string         `json:"object_text,omitempty"`
	Include    Include        `json:"include,omitempty"`
	Page       Page           `json:"page,omitempty"`
}

type FactLookupResponse struct {
	Meta     QueryResponseMeta `json:"meta"`
	Facts    []Fact            `json:"facts"`
	Included IncludedRecords   `json:"included,omitempty"`
}

type NeighborhoodRequest struct {
	Meta      QueryMeta      `json:"meta,omitempty"`
	Scope     ScopeFilter    `json:"scope,omitempty"`
	Temporal  TemporalFilter `json:"temporal,omitempty"`
	AnchorIDs []string       `json:"anchor_ids"`
	MaxHops   int            `json:"max_hops,omitempty"`
	EdgeTypes []string       `json:"edge_types,omitempty"`
	NodeTypes []string       `json:"node_types,omitempty"`
	MaxNodes  int            `json:"max_nodes,omitempty"`
	Include   Include        `json:"include,omitempty"`
}

type GraphNode struct {
	ID    string         `json:"id"`
	Type  string         `json:"type"`
	Label string         `json:"label,omitempty"`
	Meta  map[string]any `json:"meta,omitempty"`
}

type GraphEdge struct {
	ID     string         `json:"id"`
	Type   string         `json:"type"`
	FromID string         `json:"from_id"`
	ToID   string         `json:"to_id"`
	Meta   map[string]any `json:"meta,omitempty"`
}

type NeighborhoodResponse struct {
	Meta      QueryResponseMeta `json:"meta"`
	Nodes     []GraphNode       `json:"nodes"`
	Edges     []GraphEdge       `json:"edges"`
	Truncated bool              `json:"truncated,omitempty"`
}

type TimelineRequest struct {
	Meta       QueryMeta      `json:"meta,omitempty"`
	Scope      ScopeFilter    `json:"scope,omitempty"`
	AnchorIDs  []string       `json:"anchor_ids,omitempty"`
	EventTypes []string       `json:"event_types,omitempty"`
	Temporal   TemporalFilter `json:"temporal,omitempty"`
	Descending bool           `json:"descending,omitempty"`
	Page       Page           `json:"page,omitempty"`
}

type TimelineEvent struct {
	EventID    string         `json:"event_id"`
	EventType  string         `json:"event_type"`
	RecordType string         `json:"record_type"`
	RecordID   string         `json:"record_id"`
	Timestamp  time.Time      `json:"timestamp"`
	Summary    string         `json:"summary,omitempty"`
	Meta       map[string]any `json:"meta,omitempty"`
}

type TimelineResponse struct {
	Meta   QueryResponseMeta `json:"meta"`
	Events []TimelineEvent   `json:"events"`
}

type ProvenanceRequest struct {
	Meta     QueryMeta      `json:"meta,omitempty"`
	Kind     string         `json:"kind"`
	ID       string         `json:"id"`
	Temporal TemporalFilter `json:"temporal,omitempty"`
	MaxDepth int            `json:"max_depth,omitempty"`
}

type ProvenanceNode struct {
	ID    string         `json:"id"`
	Type  string         `json:"type"`
	Label string         `json:"label,omitempty"`
	Meta  map[string]any `json:"meta,omitempty"`
}

type ProvenanceEdge struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	FromID string `json:"from_id"`
	ToID   string `json:"to_id"`
}

type ProvenanceResponse struct {
	Meta  QueryResponseMeta `json:"meta"`
	Root  ProvenanceNode    `json:"root"`
	Nodes []ProvenanceNode  `json:"nodes"`
	Edges []ProvenanceEdge  `json:"edges"`
}
