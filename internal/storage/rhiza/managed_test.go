//go:build linux || darwin

package rhiza

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	engine "github.com/mrchypark/rhiza"
	"github.com/mrchypark/rhiza/pkg/managedsql"
	"github.com/mrchypark/rhiza/pkg/operator"
)

type fakeManagedSQLHost struct {
	mu            sync.Mutex
	commits       map[string]bool
	records       map[string]Record
	commands      []engine.GraphCommand
	queries       []engine.GraphQueryRequest
	unknownNext   bool
	onExecute     func(*fakeManagedSQLHost)
	recoverResult *managedsql.RecoveryResult
	recoverCalls  int
	recoverIDs    []string
	closeCalls    int
}

type fakeManagedRuntime struct {
	host       *managedsql.Host
	closeCalls int
	closeErr   error
}

func (r *fakeManagedRuntime) Host() *managedsql.Host { return r.host }

func (r *fakeManagedRuntime) Close() error {
	r.closeCalls++
	return r.closeErr
}

func TestManagedGraphProtocol(t *testing.T) {
	const want = "rhiza-managed-request-graph-append-only/v1"
	if managedGraphProtocol != want {
		t.Fatalf("managed graph protocol = %q, want %q", managedGraphProtocol, want)
	}
}

func (h *fakeManagedSQLHost) GraphExecute(_ context.Context, command engine.GraphCommand) (engine.GraphExecuteResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.commands = append(h.commands, command)
	if h.records == nil {
		h.records = make(map[string]Record)
	}
	if h.commits == nil {
		h.commits = make(map[string]bool)
	}

	reqID, _ := command.Args["request_id"].(string)
	ok := true

	// Check conditional creates (cc<i>_key).
	for i := 0; ; i++ {
		prefix := fmt.Sprintf("cc%d_", i)
		key, exists := command.Args[prefix+"key"].(string)
		if !exists {
			break
		}
		if cur, found := h.records[key]; found && !cur.Deleted {
			ok = false
			break
		}
	}
	// Check conditional updates (cu<i>_key).
	if ok {
		for i := 0; ; i++ {
			prefix := fmt.Sprintf("cu%d_", i)
			key, exists := command.Args[prefix+"key"].(string)
			if !exists {
				break
			}
			expected, _ := command.Args[prefix+"expected"].(uint64)
			cur, found := h.records[key]
			if !found || cur.Deleted || cur.Version != expected {
				ok = false
				break
			}
		}
	}

	if ok {
		for i := 0; ; i++ {
			prefix := fmt.Sprintf("cc%d_", i)
			key, exists := command.Args[prefix+"key"].(string)
			if !exists {
				break
			}
			h.records[key] = Record{
				Key:        key,
				Kind:       command.Args[prefix+"kind"].(string),
				ID:         command.Args[prefix+"id"].(string),
				Payload:    command.Args[prefix+"payload"].(string),
				SearchText: command.Args[prefix+"search"].(string),
				Deleted:    command.Args[prefix+"deleted"].(bool),
				Version:    1,
			}
		}
		for i := 0; ; i++ {
			prefix := fmt.Sprintf("cu%d_", i)
			key, exists := command.Args[prefix+"key"].(string)
			if !exists {
				break
			}
			nextVer, _ := command.Args[prefix+"next"].(uint64)
			h.records[key] = Record{
				Key:        key,
				Kind:       command.Args[prefix+"kind"].(string),
				ID:         command.Args[prefix+"id"].(string),
				Payload:    command.Args[prefix+"payload"].(string),
				SearchText: command.Args[prefix+"search"].(string),
				Deleted:    command.Args[prefix+"deleted"].(bool),
				Version:    nextVer,
			}
		}
		if rows, hasRows := command.Args["rows"].([]any); hasRows {
			for _, raw := range rows {
				row := raw.(map[string]any)
				key := row["key"].(string)
				cur := h.records[key]
				h.records[key] = Record{
					Key:        key,
					Kind:       row["kind"].(string),
					ID:         row["id"].(string),
					Payload:    row["payload"].(string),
					SearchText: row["search_text"].(string),
					Deleted:    row["deleted"].(bool),
					Version:    cur.Version + 1,
				}
			}
		}
		h.commits[reqID] = true
	}

	if h.onExecute != nil {
		h.onExecute(h)
	}
	if h.unknownNext {
		h.unknownNext = false
		return engine.GraphExecuteResponse{}, engine.ErrCommitUnknown
	}
	return engine.GraphExecuteResponse{MutationReceipt: engine.MutationReceipt{Status: engine.MutationCommitted}}, nil
}

func (h *fakeManagedSQLHost) GraphQuery(_ context.Context, request engine.GraphQueryRequest) (engine.GraphResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.queries = append(h.queries, request)
	if request.Consistency != engine.ConsistencyLinearizable {
		return engine.GraphResult{}, errors.New("managed query was not linearizable")
	}
	if strings.Contains(request.Cypher, "YeoulCommit") {
		reqID, _ := request.Args["request_id"].(string)
		if h.commits[reqID] {
			return engine.GraphResult{Rows: [][]any{{true}}}, nil
		}
		return engine.GraphResult{}, nil
	}
	if strings.Contains(request.Cypher, "r.search_text @@ $query") {
		var rows [][]any
		for _, rec := range h.records {
			if !rec.Deleted {
				rows = append(rows, []any{rec.Kind, rec.ID})
			}
		}
		return engine.GraphResult{Rows: rows}, nil
	}
	if key, ok := request.Args["key"].(string); ok {
		rec, found := h.records[key]
		if !found || rec.Deleted {
			return engine.GraphResult{}, nil
		}
		return engine.GraphResult{Rows: [][]any{{rec.Key, rec.Kind, rec.ID, rec.Payload, rec.SearchText, rec.Deleted, rec.Version}}}, nil
	}
	if keys, ok := request.Args["keys"].([]any); ok {
		var rows [][]any
		for _, raw := range keys {
			k := raw.(string)
			if rec, found := h.records[k]; found && !rec.Deleted {
				rows = append(rows, []any{rec.Key, rec.Kind, rec.ID, rec.Payload, rec.SearchText, rec.Deleted, rec.Version})
			}
		}
		return engine.GraphResult{Rows: rows}, nil
	}
	if strings.Contains(request.Cypher, "RETURN r.key") {
		var kindSet map[string]bool
		if kinds, ok := request.Args["kinds"].([]any); ok {
			kindSet = make(map[string]bool, len(kinds))
			for _, k := range kinds {
				kindSet[k.(string)] = true
			}
		}
		var rows [][]any
		for _, rec := range h.records {
			if rec.Deleted {
				continue
			}
			if kindSet != nil && !kindSet[rec.Kind] {
				continue
			}
			rows = append(rows, []any{rec.Key, rec.Kind, rec.ID, rec.Payload, rec.SearchText, rec.Deleted, rec.Version})
		}
		return engine.GraphResult{Rows: rows}, nil
	}
	return engine.GraphResult{}, nil
}

func (h *fakeManagedSQLHost) RecoverRequest(_ context.Context, request engine.RequestStatusRequest) (managedsql.RecoveryResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recoverCalls++
	h.recoverIDs = append(h.recoverIDs, request.RequestID)
	if h.recoverResult != nil {
		return *h.recoverResult, nil
	}
	response := engine.GraphExecuteResponse{MutationReceipt: engine.MutationReceipt{Status: engine.MutationCommitted}}
	return managedsql.RecoveryResult{Kind: engine.RequestKindGraph, RequestID: []byte(request.RequestID), Graph: &response}, nil
}

func (*fakeManagedSQLHost) Ready(context.Context) error { return nil }

func (*fakeManagedSQLHost) WatchTip() (<-chan uint64, func(), error) {
	ch := make(chan uint64)
	return ch, func() {}, nil
}

func (h *fakeManagedSQLHost) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closeCalls++
	return nil
}

func uint64Ptr(v uint64) *uint64 { return &v }

func TestManagedBackendRecordLevelCASAndQueries(t *testing.T) {
	ctx := context.Background()
	host := &fakeManagedSQLHost{}
	backend := &managedBackend{host: host}

	if _, found, err := backend.GetRecord(ctx, "Entity", "test"); err != nil || found {
		t.Fatalf("initial GetRecord = found:%v err:%v; want false, nil", found, err)
	}

	rec := Record{Kind: "Entity", ID: "test", Payload: `{"id":"test"}`, SearchText: "test"}
	if err := backend.WriteRecords(ctx, "write-1", []RecordWrite{{Record: rec, ExpectedVersion: uint64Ptr(0)}}); err != nil {
		t.Fatalf("WriteRecords(create) = %v", err)
	}
	got, found, err := backend.GetRecord(ctx, "Entity", "test")
	if err != nil || !found || got.Version != 1 {
		t.Fatalf("GetRecord after create = %+v, found:%v, err:%v", got, found, err)
	}

	// Stale create conflicts.
	if err := backend.WriteRecords(ctx, "stale-create", []RecordWrite{{Record: rec, ExpectedVersion: uint64Ptr(0)}}); !errors.Is(err, ErrCASConflict) {
		t.Fatalf("stale create error = %v, want ErrCASConflict", err)
	}

	// Concurrent write to a different record succeeds without conflict.
	other := Record{Kind: "Entity", ID: "other", Payload: `{"id":"other"}`, SearchText: "other"}
	if err := backend.WriteRecords(ctx, "write-other", []RecordWrite{{Record: other, ExpectedVersion: uint64Ptr(0)}}); err != nil {
		t.Fatalf("WriteRecords(other) = %v", err)
	}

	// Conditional update on version 1 succeeds and bumps version to 2.
	rec.Payload = `{"id":"test","v":2}`
	if err := backend.WriteRecords(ctx, "write-2", []RecordWrite{{Record: rec, ExpectedVersion: uint64Ptr(1)}}); err != nil {
		t.Fatalf("WriteRecords(update) = %v", err)
	}
	got, found, err = backend.GetRecord(ctx, "Entity", "test")
	if err != nil || !found || got.Version != 2 || got.Payload != rec.Payload {
		t.Fatalf("GetRecord after update = %+v, found:%v, err:%v", got, found, err)
	}

	list, err := backend.ListRecords(ctx, []string{"Entity"})
	if err != nil || len(list) != 2 {
		t.Fatalf("ListRecords = %d, %v; want 2, nil", len(list), err)
	}
	if _, err := backend.Search(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	for _, query := range host.queries {
		if query.Consistency != engine.ConsistencyLinearizable {
			t.Fatalf("query consistency = %q, want linearizable", query.Consistency)
		}
	}
}

func TestManagedBackendWriteRecordsResolvesOverwrittenReadbackViaCommitRecord(t *testing.T) {
	ctx := context.Background()
	host := &fakeManagedSQLHost{}
	host.onExecute = func(h *fakeManagedSQLHost) {
		key := EncodeRecordKey("Entity", "test")
		if rec, ok := h.records[key]; ok && rec.Version == 1 {
			rec.Version = 2
			h.records[key] = rec
			h.commits["pod-b-write"] = true
		}
	}
	backend := &managedBackend{host: host}
	rec := Record{Kind: "Entity", ID: "test", Payload: `{"id":"test"}`}
	if err := backend.WriteRecords(ctx, "pod-a-write", []RecordWrite{{Record: rec, ExpectedVersion: uint64Ptr(0)}}); err != nil {
		t.Fatalf("WriteRecords = %v, want nil", err)
	}
}

func TestManagedBackendUnknownCommitRecoversOriginalRequestOnce(t *testing.T) {
	ctx := context.Background()
	host := &fakeManagedSQLHost{}
	backend := &managedBackend{host: host}

	host.unknownNext = true
	beforeCommands := len(host.commands)
	rec := Record{Kind: "Entity", ID: "test", Payload: `{"id":"test"}`}
	if err := backend.WriteRecords(ctx, "unknown-write", []RecordWrite{{Record: rec, ExpectedVersion: uint64Ptr(0)}}); err != nil {
		t.Fatalf("WriteRecords unknown-write = %v, want nil", err)
	}
	if host.recoverCalls != 1 || len(host.recoverIDs) != 1 || host.recoverIDs[0] != "unknown-write" {
		t.Fatalf("RecoverRequest calls/IDs = %d/%v, want 1/[unknown-write]", host.recoverCalls, host.recoverIDs)
	}
	if got := len(host.commands) - beforeCommands; got != 1 {
		t.Fatalf("graph execution attempts = %d, want no retry", got)
	}
}

func TestManagedBackendUnknownCommitRequiresMatchingCommittedGraph(t *testing.T) {
	committed := &engine.GraphExecuteResponse{MutationReceipt: engine.MutationReceipt{Status: engine.MutationCommitted}}
	rejected := &engine.GraphExecuteResponse{MutationReceipt: engine.MutationReceipt{Status: engine.MutationRejected}}
	tests := []struct {
		name   string
		result managedsql.RecoveryResult
	}{
		{name: "nil graph", result: managedsql.RecoveryResult{Kind: engine.RequestKindGraph, RequestID: []byte("unknown")}},
		{name: "wrong kind", result: managedsql.RecoveryResult{Kind: "sql", RequestID: []byte("unknown"), Graph: committed}},
		{name: "wrong request ID", result: managedsql.RecoveryResult{Kind: engine.RequestKindGraph, RequestID: []byte("other"), Graph: committed}},
		{name: "not committed", result: managedsql.RecoveryResult{Kind: engine.RequestKindGraph, RequestID: []byte("unknown"), Graph: rejected}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			host := &fakeManagedSQLHost{unknownNext: true, recoverResult: &test.result}
			backend := &managedBackend{host: host}
			err := backend.executeGraph(context.Background(), engine.GraphCommand{RequestID: "unknown"})
			if !errors.Is(err, ErrCommitUnknown) || !errors.Is(err, engine.ErrCommitUnknown) {
				t.Fatalf("executeGraph error = %v, want both commit-unknown errors", err)
			}
			if host.recoverCalls != 1 || len(host.recoverIDs) != 1 || host.recoverIDs[0] != "unknown" {
				t.Fatalf("recovery calls/IDs = %d/%v, want 1/[unknown]", host.recoverCalls, host.recoverIDs)
			}
		})
	}
}

func TestManagedBackendPreservesMutationLimit(t *testing.T) {
	ctx := context.Background()
	host := &fakeManagedSQLHost{}
	backend := &managedBackend{host: host}
	beforeCommands := len(host.commands)
	err := backend.WriteRecords(ctx, "large-write", []RecordWrite{{
		Record: Record{Kind: "Entity", ID: "large", Payload: strings.Repeat("x", MaxGraphCommandBytes)},
	}})
	var tooLarge *MutationTooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("WriteRecords error = %v, want MutationTooLargeError", err)
	}
	if len(host.commands) != beforeCommands {
		t.Fatal("oversized managed mutation reached the host")
	}
}

func TestManagedBackendCloseDelegatesToRuntime(t *testing.T) {
	host := &fakeManagedSQLHost{}
	runtime := &fakeManagedRuntime{}
	backend := &managedBackend{host: host, runtime: runtime}
	if err := backend.Close(); err != nil {
		t.Fatal(err)
	}
	if err := backend.Close(); err != nil {
		t.Fatal(err)
	}
	if runtime.closeCalls != 1 {
		t.Fatalf("runtime close calls = %d, want 1", runtime.closeCalls)
	}
	if host.closeCalls != 0 {
		t.Fatalf("host close calls = %d, want 0", host.closeCalls)
	}
}

func TestManagedBackendCloseWithHostOnlyIsSafe(t *testing.T) {
	host := &fakeManagedSQLHost{}
	backend := &managedBackend{host: host}
	if err := backend.Close(); err != nil {
		t.Fatal(err)
	}
	if err := backend.Close(); err != nil {
		t.Fatal(err)
	}
	if host.closeCalls != 1 {
		t.Fatalf("host close calls = %d, want 1", host.closeCalls)
	}
}

func TestDecodeManagedProfileValidatesProtocolAndToken(t *testing.T) {
	const valid = `{
  "ApplicationProtocol":"rhiza-managed-request-graph-append-only/v1",
  "InitImage":"ghcr.io/mrchypark/rhiza-operator:v0.55.0",
  "PeerPort":9000,
  "EvidenceFormat":"rhiza-managed-request-graph-append-only/v1",
  "ProfileSecretName":"yeoul-runtime",
  "Storage":{
    "admin_token":"private-admin",
    "objstore_provider":"s3",
    "objstore_endpoint":"127.0.0.1:4566",
    "objstore_bucket":"yeoul-test",
    "objstore_prefix":"yeoul-managed",
    "objstore_durability":"before-ack",
    "local_graph_node_property_indexes":[{"label":"YeoulRecord","property":"key"},{"label":"YeoulRecord","property":"kind"}]
  }
}`
	const indexProfile = `"local_graph_node_property_indexes":[{"label":"YeoulRecord","property":"key"},{"label":"YeoulRecord","property":"kind"}]`
	profile, err := decodeManagedProfile(bytes.NewBufferString(valid))
	if err != nil {
		t.Fatalf("decodeManagedProfile() = %v", err)
	}
	if profile.AdminToken != "private-admin" {
		t.Fatal("managed profile did not expose the admin token")
	}
	if profile.Guarded {
		t.Fatal("ordinary managed profile was marked Guarded")
	}

	wrongProtocol := strings.Replace(valid, "rhiza-managed-request-graph-append-only/v1", "rhiza-managed-request-sql/v1", 2)
	if _, err := decodeManagedProfile(bytes.NewBufferString(wrongProtocol)); err == nil {
		t.Fatal("graph protocol mismatch was accepted")
	}
	missingToken := strings.Replace(valid, `"admin_token":"private-admin"`, `"admin_token":""`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(missingToken)); err == nil {
		t.Fatal("missing admin token was accepted")
	}
	whitespaceToken := strings.Replace(valid, `"admin_token":"private-admin"`, `"admin_token":" \t"`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(whitespaceToken)); err == nil {
		t.Fatal("whitespace-only admin token was accepted")
	}
	missingIndexes := strings.Replace(valid, ",\n    "+indexProfile, "", 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(missingIndexes)); err == nil {
		t.Fatal("profile without the managed graph index was accepted")
	}
	emptyIndexes := strings.Replace(valid, indexProfile, `"local_graph_node_property_indexes":[]`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(emptyIndexes)); err == nil {
		t.Fatal("profile with an empty managed graph index was accepted")
	}
	wrongProperty := strings.Replace(valid, `"property":"key"`, `"property":"id"`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(wrongProperty)); err == nil {
		t.Fatal("profile with the wrong managed graph index property was accepted")
	}
	wrongLabel := strings.Replace(valid, `"label":"YeoulRecord"`, `"label":"YeoulMeta"`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(wrongLabel)); err == nil {
		t.Fatal("profile with the wrong managed graph index label was accepted")
	}
	extraIndex := strings.Replace(valid, indexProfile,
		`"local_graph_node_property_indexes":[{"label":"YeoulRecord","property":"key"},{"label":"YeoulRecord","property":"kind"},{"label":"YeoulRecord","property":"id"}]`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(extraIndex)); err == nil {
		t.Fatal("profile with an extra managed graph index was accepted")
	}
	legacyKeyOnly := strings.Replace(valid, indexProfile,
		`"local_graph_node_property_indexes":[{"label":"YeoulRecord","property":"key"}]`, 1)
	if _, err := decodeManagedProfile(bytes.NewBufferString(legacyKeyOnly)); err != nil {
		t.Fatalf("backward-compatible YeoulRecord.key-only profile was rejected: %v", err)
	}
}

func managedGuardedProfileJSON() string {
	return fmt.Sprintf(`{
  "ApplicationProtocol":"rhiza-managed-request-graph-append-only/v1",
  "InitImage":"ghcr.io/mrchypark/rhiza-operator@sha256:%s",
  "PeerPort":9000,
  "EvidenceFormat":"rhiza-managed-request-graph-append-only/v1",
  "ProfileSecretName":"yeoul-runtime",
  "WriterImage":"ghcr.io/mrchypark/yeoul@sha256:%s",
  "Service":"yeoul",
  "Policy":{"failureGraceSeconds":60,"cooldownSeconds":60,"maxRecoveriesPerDay":1},
  "Storage":{
    "admin_token":"private-admin",
    "objstore_provider":"s3",
    "objstore_endpoint":"127.0.0.1:4566",
    "objstore_bucket":"yeoul-test",
    "objstore_prefix":"yeoul-managed",
    "objstore_durability":"before-ack",
    "local_graph_node_property_indexes":[{"label":"YeoulRecord","property":"key"},{"label":"YeoulRecord","property":"kind"}]
  }
}`, strings.Repeat("1", 64), strings.Repeat("2", 64))
}

func TestDecodeManagedProfileGuarded(t *testing.T) {
	const indexProfile = `"local_graph_node_property_indexes":[{"label":"YeoulRecord","property":"key"},{"label":"YeoulRecord","property":"kind"}]`
	valid := managedGuardedProfileJSON()
	profile, err := decodeManagedProfile(bytes.NewBufferString(valid))
	if err != nil {
		t.Fatalf("decodeManagedProfile(Guarded) = %v", err)
	}
	if !profile.Guarded {
		t.Fatal("guarded profile was not marked Guarded")
	}

	invalid := map[string]string{
		"mismatched durability": strings.Replace(valid, `"objstore_durability":"before-ack"`, `"objstore_durability":"async"`, 1),
		"low failure grace seconds": strings.Replace(valid, `"failureGraceSeconds":60`, `"failureGraceSeconds":12`, 1),
		"unpinned writer image": strings.Replace(valid,
			"ghcr.io/mrchypark/yeoul@sha256:"+strings.Repeat("2", 64),
			"ghcr.io/mrchypark/yeoul:latest", 1),
		"missing managed graph index": strings.Replace(valid, ",\n    "+indexProfile, "", 1),
	}
	for name, raw := range invalid {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeManagedProfile(bytes.NewBufferString(raw)); err == nil {
				t.Fatal("invalid guarded profile was accepted")
			}
		})
	}
}

func TestManagedGraphIndexIsBoundToGuardAssignment(t *testing.T) {
	profile, err := operator.DecodeV1Alpha2RuntimeProfile(strings.NewReader(managedGuardedProfileJSON()))
	if err != nil {
		t.Fatalf("decode Rhiza guarded profile: %v", err)
	}
	ref := operator.V1Alpha2ClusterRef{Name: "source", Namespace: "ns", UID: "uid"}
	withIndexes, _, err := operator.BuildV1Alpha2RuntimePlan(ref, "logical", "deployment", profile, nil)
	if err != nil {
		t.Fatalf("build indexed guarded runtime plan: %v", err)
	}
	profile.Storage.LocalGraphNodePropertyIndexes = nil
	withoutIndexes, _, err := operator.BuildV1Alpha2RuntimePlan(ref, "logical", "deployment", profile, nil)
	if err != nil {
		t.Fatalf("build unindexed guarded runtime plan: %v", err)
	}
	if withIndexes.AssignmentID == withoutIndexes.AssignmentID || withIndexes.PhysicalBinding == withoutIndexes.PhysicalBinding {
		t.Fatal("guarded runtime plan did not bind the managed graph index profile")
	}
}
