package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mrchypark/yeoul/pkg/retrieval"
	"github.com/mrchypark/yeoul/pkg/yeoul"
)

const mcpProtocolVersion = "2024-11-05"

var errUnknownMCPTool = errors.New("unknown MCP tool")

type mcpOptions struct {
	ReadOnly bool
	SpaceID  string
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpToolSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
	writeTool   bool
}

func (c cli) runMCP(ctx context.Context, args []string) error {
	usage := strings.TrimSpace(`
Usage:
  yeoul mcp --db PATH [--read-only] [--create] [--space ID]
`)
	fs := newFlagSet("mcp")
	var dbPath, spaceID string
	var readOnly, create bool
	fs.StringVar(&dbPath, "db", "", "database path")
	fs.BoolVar(&readOnly, "read-only", false, "expose only read-only MCP tools and open database read-only")
	fs.BoolVar(&create, "create", false, "create database if missing")
	fs.StringVar(&spaceID, "space", "", "default space id for MCP tool calls")
	handled, err := parseFlagSet(fs, usage, args, c.stdout)
	if err != nil {
		return err
	}
	if handled {
		return nil
	}
	if fs.NArg() != 0 || strings.TrimSpace(dbPath) == "" {
		return &usageError{message: usage}
	}
	if readOnly && create {
		return &usageError{message: "--read-only and --create cannot be combined\n\n" + usage}
	}

	var eng yeoul.Engine
	if readOnly {
		eng, err = openReadEngine(ctx, dbPath)
	} else {
		eng, err = yeoul.Open(ctx, yeoul.Config{
			DatabasePath:    dbPath,
			CreateIfMissing: create,
		})
	}
	if err != nil {
		return err
	}
	defer func() { _ = eng.Close(ctx) }()

	return serveMCP(ctx, eng, mcpOptions{ReadOnly: readOnly, SpaceID: strings.TrimSpace(spaceID)}, os.Stdin, c.stdout)
}

func stringArraySchema() map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
}

func mcpToolSpecs(readOnly bool) []mcpToolSpec {
	readAnnot := map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false}
	writeAnnot := map[string]any{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": false}
	all := []mcpToolSpec{
		{
			Name:        "yeoul_briefing",
			Description: "Deterministically assemble standing context (mental models, key corroborated facts, observations, unpromoted episodes) for a space/scope.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"meta": map[string]any{"type": "object"}, "scope": map[string]any{"type": "object"}, "max_mental_models": map[string]any{"type": "integer"}, "max_facts": map[string]any{"type": "integer"}, "max_observations": map[string]any{"type": "integer"}, "max_episodes": map[string]any{"type": "integer"}}},
			Annotations: readAnnot,
		},
		{
			Name:        "yeoul_search",
			Description: "Search Yeoul memory using hybrid, keyword, semantic, or fulltext mode with optional RRF/NodeDistance/EpisodeMentions/MMR reranking and signal boosts.",
			InputSchema: map[string]any{"type": "object", "required": []string{"query_text"}, "properties": map[string]any{"query_text": map[string]any{"type": "string"}, "mode": map[string]any{"type": "string"}, "types": stringArraySchema(), "anchor_ids": stringArraySchema(), "predicates": stringArraySchema(), "scope": map[string]any{"type": "object"}, "temporal": map[string]any{"type": "object"}, "ranking": map[string]any{"type": "object"}, "page": map[string]any{"type": "object"}}},
			Annotations: readAnnot,
		},
		{
			Name:        "yeoul_context",
			Description: "Search Yeoul memory and pack results into a token-budgeted context bundle.",
			InputSchema: map[string]any{"type": "object", "required": []string{"query_text"}, "properties": map[string]any{"query_text": map[string]any{"type": "string"}, "max_tokens": map[string]any{"type": "integer"}, "max_blocks": map[string]any{"type": "integer"}, "max_text_runes": map[string]any{"type": "integer"}, "scope": map[string]any{"type": "object"}, "ranking": map[string]any{"type": "object"}}},
			Annotations: readAnnot,
		},
		{
			Name:        "yeoul_lookup_facts",
			Description: "Look up structured facts by subject_ids, predicates, object_ids, scope, and bitemporal filters.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"subject_ids": stringArraySchema(), "predicates": stringArraySchema(), "object_ids": stringArraySchema(), "object_text": map[string]any{"type": "string"}, "scope": map[string]any{"type": "object"}, "temporal": map[string]any{"type": "object"}}},
			Annotations: readAnnot,
		},
		{
			Name:        "yeoul_timeline",
			Description: "Inspect chronological episodes and fact lifecycle transitions (created, superseded, retracted).",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"anchor_ids": stringArraySchema(), "event_types": stringArraySchema(), "scope": map[string]any{"type": "object"}, "temporal": map[string]any{"type": "object"}, "descending": map[string]any{"type": "boolean"}}},
			Annotations: readAnnot,
		},
		{
			Name:        "yeoul_provenance",
			Description: "Trace supporting episodes, sources, and supersession chains for a fact, entity, or episode.",
			InputSchema: map[string]any{"type": "object", "required": []string{"kind", "id"}, "properties": map[string]any{"kind": map[string]any{"type": "string"}, "id": map[string]any{"type": "string"}, "max_depth": map[string]any{"type": "integer"}, "temporal": map[string]any{"type": "object"}}},
			Annotations: readAnnot,
		},
		{
			Name:        "yeoul_neighborhood",
			Description: "Traverse local graph neighborhood (entities, facts, episodes, MENTIONS, ASSERTS) around anchor IDs.",
			InputSchema: map[string]any{"type": "object", "required": []string{"anchor_ids"}, "properties": map[string]any{"anchor_ids": stringArraySchema(), "max_hops": map[string]any{"type": "integer"}, "max_nodes": map[string]any{"type": "integer"}, "scope": map[string]any{"type": "object"}}},
			Annotations: readAnnot,
		},
		{
			Name:        "yeoul_reflect_worklist",
			Description: "Deterministically list stale derived facts (whose based_on grounding facts were superseded/retracted), unpromoted episodes, and potential same-slot conflicts.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"scope": map[string]any{"type": "object"}, "since": map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer"}}},
			Annotations: readAnnot,
		},
		{
			Name:        "yeoul_resolve_entity",
			Description: "Resolve an entity by (type, canonical_name/stable_key, namespace) with optional entropy-gated fuzzy matching and hub-damped co-occurrence scoring.",
			InputSchema: map[string]any{"type": "object", "required": []string{"type"}, "properties": map[string]any{"type": map[string]any{"type": "string"}, "canonical_name": map[string]any{"type": "string"}, "stable_key": map[string]any{"type": "string"}, "namespace": map[string]any{"type": "string"}, "include_fuzzy": map[string]any{"type": "boolean"}, "fuzzy_threshold": map[string]any{"type": "number"}, "cooccurring_entity_ids": stringArraySchema()}},
			Annotations: readAnnot,
		},
		{
			Name:        "yeoul_ingest_episode",
			Description: "Ingest an immutable source episode (with optional mentioned_entity_ids and tags).",
			InputSchema: map[string]any{"type": "object", "required": []string{"kind", "content"}, "properties": map[string]any{"kind": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}, "group_id": map[string]any{"type": "string"}, "mentioned_entity_ids": stringArraySchema(), "tags": stringArraySchema(), "metadata": map[string]any{"type": "object"}}},
			Annotations: writeAnnot,
			writeTool:   true,
		},
		{
			Name:        "yeoul_upsert_entity",
			Description: "Create or update a canonical entity.",
			InputSchema: map[string]any{"type": "object", "required": []string{"type", "canonical_name"}, "properties": map[string]any{"type": map[string]any{"type": "string"}, "canonical_name": map[string]any{"type": "string"}, "namespace": map[string]any{"type": "string"}, "stable_key": map[string]any{"type": "string"}, "aliases": stringArraySchema(), "tags": stringArraySchema()}},
			Annotations: writeAnnot,
			writeTool:   true,
		},
		{
			Name:        "yeoul_assert_fact",
			Description: "Assert a durable fact backed by at least one supporting episode.",
			InputSchema: map[string]any{"type": "object", "required": []string{"predicate", "subject_id", "supporting_episode_ids"}, "properties": map[string]any{"predicate": map[string]any{"type": "string"}, "subject_id": map[string]any{"type": "string"}, "object_id": map[string]any{"type": "string"}, "value_text": map[string]any{"type": "string"}, "confidence": map[string]any{"type": "number"}, "supporting_episode_ids": stringArraySchema(), "tags": stringArraySchema(), "metadata": map[string]any{"type": "object"}}},
			Annotations: writeAnnot,
			writeTool:   true,
		},
		{
			Name:        "yeoul_supersede_fact",
			Description: "Non-destructively supersede an active fact with a replacement fact and explicit reason.",
			InputSchema: map[string]any{"type": "object", "required": []string{"fact_id", "reason", "fact"}, "properties": map[string]any{"fact_id": map[string]any{"type": "string"}, "reason": map[string]any{"type": "string"}, "fact": map[string]any{"type": "object"}}},
			Annotations: writeAnnot,
			writeTool:   true,
		},
		{
			Name:        "yeoul_retract_fact",
			Description: "Non-destructively retract an active fact with an explicit reason.",
			InputSchema: map[string]any{"type": "object", "required": []string{"fact_id", "reason"}, "properties": map[string]any{"fact_id": map[string]any{"type": "string"}, "reason": map[string]any{"type": "string"}}},
			Annotations: writeAnnot,
			writeTool:   true,
		},
	}
	if !readOnly {
		return all
	}
	out := make([]mcpToolSpec, 0, len(all))
	for _, spec := range all {
		if !spec.writeTool {
			out = append(out, spec)
		}
	}
	return out
}

func serveMCP(ctx context.Context, eng yeoul.Engine, opts mcpOptions, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req jsonRPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			if encErr := enc.Encode(jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &jsonRPCError{Code: -32700, Message: "parse error"},
			}); encErr != nil {
				return encErr
			}
			continue
		}
		// JSON-RPC 2.0: only omitted "id" is a notification (no response).
		if len(req.ID) == 0 {
			continue
		}
		resp := handleMCPRequest(ctx, eng, opts, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func handleMCPRequest(ctx context.Context, eng yeoul.Engine, opts mcpOptions, req jsonRPCRequest) jsonRPCResponse {
	resp := jsonRPCResponse{JSONRPC: "2.0", ID: req.ID}
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		resp.Error = &jsonRPCError{Code: -32600, Message: "invalid JSON-RPC 2.0 request"}
		return resp
	}
	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "yeoul", "version": "1"},
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": mcpToolSpecs(opts.ReadOnly)}
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
			resp.Error = &jsonRPCError{Code: -32602, Message: "invalid tools/call params"}
			return resp
		}
		result, err := dispatchMCPTool(ctx, eng, opts, params.Name, params.Arguments)
		if err != nil {
			if errors.Is(err, errUnknownMCPTool) {
				resp.Error = &jsonRPCError{Code: -32602, Message: err.Error()}
				return resp
			}
			resp.Result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
				"isError": true,
			}
			return resp
		}
		payload, err := json.Marshal(result)
		if err != nil {
			resp.Error = &jsonRPCError{Code: -32603, Message: fmt.Sprintf("marshal tool result: %v", err)}
			return resp
		}
		resp.Result = map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(payload)}},
		}
	default:
		resp.Error = &jsonRPCError{Code: -32601, Message: fmt.Sprintf("method %q not found", req.Method)}
	}
	return resp
}

func decodeMCPArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("unexpected trailing JSON in arguments")
	}
	return nil
}

func checkFactSpaceScope(ctx context.Context, eng yeoul.Engine, factID, spaceID string) error {
	if spaceID == "" {
		return nil
	}
	fact, err := eng.GetFact(ctx, factID)
	if err != nil {
		return err
	}
	factSpace := strings.TrimSpace(fact.SpaceID)
	if factSpace == "" {
		factSpace = "default"
	}
	if factSpace != spaceID {
		return fmt.Errorf("fact %q belongs to space %q, outside configured MCP space %q", factID, factSpace, spaceID)
	}
	return nil
}

func enforceSpaceScope(current, configured string) (string, error) {
	cur := strings.TrimSpace(current)
	if configured == "" {
		return cur, nil
	}
	if cur != "" && cur != configured {
		return "", fmt.Errorf("space_id %q is outside configured MCP space %q", cur, configured)
	}
	return configured, nil
}

func dispatchMCPTool(ctx context.Context, eng yeoul.Engine, opts mcpOptions, name string, rawArgs json.RawMessage) (any, error) {
	switch name {
	case "yeoul_briefing":
		var req yeoul.BriefingRequest
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.Meta.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.Meta.SpaceID = space
		return eng.Briefing(ctx, req)
	case "yeoul_search":
		var req yeoul.SearchRequest
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.Meta.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.Meta.SpaceID = space
		return eng.Search(ctx, req)
	case "yeoul_context":
		var req struct {
			yeoul.SearchRequest
			MaxBlocks    int `json:"max_blocks,omitempty"`
			MaxTextRunes int `json:"max_text_runes,omitempty"`
			MaxTokens    int `json:"max_tokens,omitempty"`
		}
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		if req.MaxBlocks < 0 || req.MaxTextRunes < 0 || req.MaxTokens < 0 {
			return nil, fmt.Errorf("max_blocks, max_text_runes, and max_tokens must be >= 0")
		}
		space, err := enforceSpaceScope(req.Meta.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.Meta.SpaceID = space
		sr, err := eng.Search(ctx, req.SearchRequest)
		if err != nil {
			return nil, err
		}
		return retrieval.BuildContext(*sr, retrieval.ContextOptions{
			MaxBlocks:    req.MaxBlocks,
			MaxTextRunes: req.MaxTextRunes,
			MaxTokens:    req.MaxTokens,
		}), nil
	case "yeoul_lookup_facts":
		var req yeoul.FactLookupRequest
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.Meta.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.Meta.SpaceID = space
		return eng.LookupFacts(ctx, req)
	case "yeoul_timeline":
		var req yeoul.TimelineRequest
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.Meta.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.Meta.SpaceID = space
		return eng.Timeline(ctx, req)
	case "yeoul_provenance":
		var req yeoul.ProvenanceRequest
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.Meta.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.Meta.SpaceID = space
		return eng.Provenance(ctx, req)
	case "yeoul_neighborhood":
		var req yeoul.NeighborhoodRequest
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.Meta.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.Meta.SpaceID = space
		return eng.Neighborhood(ctx, req)
	case "yeoul_reflect_worklist":
		var req yeoul.ReflectWorklistRequest
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.Meta.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.Meta.SpaceID = space
		return eng.ReflectWorklist(ctx, req)
	case "yeoul_resolve_entity":
		var req yeoul.EntityResolveRequest
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.SpaceID = space
		return eng.ResolveEntity(ctx, req)
	case "yeoul_ingest_episode":
		if opts.ReadOnly {
			return nil, fmt.Errorf("write tool %q is disabled in --read-only mode", name)
		}
		var req yeoul.EpisodeInput
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.SpaceID = space
		return eng.IngestEpisode(ctx, req)
	case "yeoul_upsert_entity":
		if opts.ReadOnly {
			return nil, fmt.Errorf("write tool %q is disabled in --read-only mode", name)
		}
		var req yeoul.EntityInput
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.SpaceID = space
		return eng.UpsertEntity(ctx, req)
	case "yeoul_assert_fact":
		if opts.ReadOnly {
			return nil, fmt.Errorf("write tool %q is disabled in --read-only mode", name)
		}
		var req yeoul.FactInput
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.SpaceID = space
		return eng.AssertFact(ctx, req)
	case "yeoul_supersede_fact":
		if opts.ReadOnly {
			return nil, fmt.Errorf("write tool %q is disabled in --read-only mode", name)
		}
		var req struct {
			FactID string          `json:"fact_id"`
			Reason string          `json:"reason"`
			Fact   yeoul.FactInput `json:"fact"`
		}
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.FactID) == "" || strings.TrimSpace(req.Reason) == "" {
			return nil, fmt.Errorf("fact_id and reason are required")
		}
		if err := checkFactSpaceScope(ctx, eng, req.FactID, opts.SpaceID); err != nil {
			return nil, err
		}
		space, err := enforceSpaceScope(req.Fact.SpaceID, opts.SpaceID)
		if err != nil {
			return nil, err
		}
		req.Fact.SpaceID = space
		return eng.SupersedeFact(ctx, req.FactID, req.Fact, req.Reason)
	case "yeoul_retract_fact":
		if opts.ReadOnly {
			return nil, fmt.Errorf("write tool %q is disabled in --read-only mode", name)
		}
		var req struct {
			FactID string `json:"fact_id"`
			Reason string `json:"reason"`
		}
		if err := decodeMCPArgs(rawArgs, &req); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.FactID) == "" || strings.TrimSpace(req.Reason) == "" {
			return nil, fmt.Errorf("fact_id and reason are required")
		}
		if err := checkFactSpaceScope(ctx, eng, req.FactID, opts.SpaceID); err != nil {
			return nil, err
		}
		return eng.RetractFact(ctx, req.FactID, req.Reason)
	default:
		return nil, fmt.Errorf("%w %q", errUnknownMCPTool, name)
	}
}
