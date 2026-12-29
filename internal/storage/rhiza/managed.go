//go:build linux || darwin

package rhiza

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"

	engine "github.com/mrchypark/rhiza"
	"github.com/mrchypark/rhiza/pkg/managedruntime"
	"github.com/mrchypark/rhiza/pkg/managedsql"
	"github.com/mrchypark/rhiza/pkg/network"
	"github.com/mrchypark/rhiza/pkg/operator"
)

const (
	managedGraphProtocol = "rhiza-managed-request-graph-append-only/v1"
)

type managedSQLHost interface {
	GraphExecute(context.Context, engine.GraphCommand) (engine.GraphExecuteResponse, error)
	GraphQuery(context.Context, engine.GraphQueryRequest) (engine.GraphResult, error)
	RecoverRequest(context.Context, engine.RequestStatusRequest) (managedsql.RecoveryResult, error)
	Ready(context.Context) error
	WatchTip() (<-chan uint64, func(), error)
	Close() error
}

type managedRuntime interface {
	Host() *managedsql.Host
	Close() error
}

type managedBackend struct {
	host      managedSQLHost
	runtime   managedRuntime
	closeOnce sync.Once
	closeErr  error
}

// ReadManagedProfile validates the operator-managed Rhiza profile and returns
// the application-facing settings needed by yeould.
func ReadManagedProfile() (ManagedProfile, error) {
	file, err := os.Open(operator.V1Alpha2ManagedRuntimeProfilePath)
	if err != nil {
		return ManagedProfile{}, errors.New("managed Rhiza profile unavailable")
	}
	profile, decodeErr := decodeManagedProfile(file)
	closeErr := file.Close()
	if err := errors.Join(decodeErr, closeErr); err != nil {
		return ManagedProfile{}, err
	}
	return profile, nil
}

func decodeManagedProfile(r io.Reader) (ManagedProfile, error) {
	profile, err := operator.DecodeV1Alpha2RuntimeProfile(r)
	if err != nil {
		return ManagedProfile{}, errors.New("invalid managed Rhiza profile")
	}
	if profile.ApplicationProtocol != managedGraphProtocol || profile.EvidenceFormat != managedGraphProtocol {
		return ManagedProfile{}, errors.New("managed Rhiza profile requires the graph append-only protocol")
	}
	if strings.TrimSpace(profile.Storage.AdminToken) == "" {
		return ManagedProfile{}, errors.New("managed Rhiza profile admin token required")
	}
	indexes := profile.Storage.LocalGraphNodePropertyIndexes
	if !slices.Equal(indexes, yeoulManagedGraphNodePropertyIndexes()) &&
		!slices.Equal(indexes, yeoulLocalGraphNodePropertyIndexes()) {
		return ManagedProfile{}, errors.New("managed Rhiza profile requires YeoulRecord.key (or YeoulRecord.key and YeoulRecord.kind) property index profile")
	}
	guarded := profile.HasGuardProfile()
	if guarded && profile.Policy.FailureGraceSeconds < 60 {
		return ManagedProfile{}, errors.New("managed Rhiza guard profile requires failureGraceSeconds >= 60")
	}
	return ManagedProfile{AdminToken: profile.Storage.AdminToken, Guarded: guarded}, nil
}

func (b *managedBackend) WithGuardProbe(next http.Handler) http.Handler {
	if b == nil || b.runtime == nil || b.runtime.Host() == nil {
		return managedruntime.GuardProbeHandler(next, func(context.Context, string, string) (network.RecoveryProbe, error) {
			return network.RecoveryProbe{}, errors.New("managed guard probe unavailable")
		})
	}
	return managedruntime.GuardProbeHandler(next, b.runtime.Host().GuardProbe)
}

// OpenManaged opens the operator-managed Rhiza runtime. Bootstrap, identity,
// profile validation, membership, replacement, and shutdown remain owned by
// managedruntime.
func OpenManaged(ctx context.Context) (Backend, error) {
	rt, err := managedruntime.OpenFromEnvironment(ctx)
	if err != nil {
		return nil, err
	}
	if rt == nil || rt.Host() == nil {
		var closeErr error
		if rt != nil {
			closeErr = rt.Close()
		}
		return nil, errors.Join(errors.New("managed Rhiza runtime host unavailable"), closeErr)
	}
	return &managedBackend{host: rt.Host(), runtime: rt}, nil
}

func (b *managedBackend) GetRecord(ctx context.Context, kind, id string) (Record, bool, error) {
	if kind == "" || id == "" {
		return Record{}, false, nil
	}
	key := EncodeRecordKey(kind, id)
	result, err := b.host.GraphQuery(ctx, engine.GraphQueryRequest{
		Cypher:      `MATCH (r:YeoulRecord {key: $key}) WHERE coalesce(r.deleted, false) = false RETURN r.key, r.kind, r.id, r.payload, r.search_text, r.deleted, coalesce(r.version, 0)`,
		Args:        map[string]any{"key": key},
		Consistency: engine.ConsistencyLinearizable,
	})
	if err != nil {
		return Record{}, false, err
	}
	if result.Error != "" {
		return Record{}, false, fmt.Errorf("Rhiza managed record query failed: %s", result.Error)
	}
	if len(result.Rows) == 0 {
		return Record{}, false, nil
	}
	rec, err := ParseRecordRow(result.Rows[0])
	if err != nil {
		return Record{}, false, err
	}
	return rec, true, nil
}

func (b *managedBackend) GetRecords(ctx context.Context, keys []RecordKey) ([]Record, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	encodedKeys := make([]any, 0, len(keys))
	for _, k := range keys {
		if k.Kind == "" || k.ID == "" {
			continue
		}
		encodedKeys = append(encodedKeys, EncodeRecordKey(k.Kind, k.ID))
	}
	if len(encodedKeys) == 0 {
		return nil, nil
	}
	result, err := b.host.GraphQuery(ctx, engine.GraphQueryRequest{
		Cypher:      `MATCH (r:YeoulRecord) WHERE r.key IN $keys AND coalesce(r.deleted, false) = false RETURN r.key, r.kind, r.id, r.payload, r.search_text, r.deleted, coalesce(r.version, 0)`,
		Args:        map[string]any{"keys": encodedKeys},
		Consistency: engine.ConsistencyLinearizable,
	})
	if err != nil {
		return nil, err
	}
	if result.Error != "" {
		return nil, fmt.Errorf("Rhiza managed records batch query failed: %s", result.Error)
	}
	records := make([]Record, 0, len(result.Rows))
	for _, row := range result.Rows {
		rec, err := ParseRecordRow(row)
		if err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	return records, nil
}

func (b *managedBackend) ListRecords(ctx context.Context, kinds []string) ([]Record, error) {
	cypher := `MATCH (r:YeoulRecord) WHERE coalesce(r.deleted, false) = false RETURN r.key, r.kind, r.id, r.payload, r.search_text, r.deleted, coalesce(r.version, 0) ORDER BY r.key`
	args := map[string]any{}
	if len(kinds) > 0 {
		kindArgs := make([]any, len(kinds))
		for i, k := range kinds {
			kindArgs[i] = k
		}
		cypher = `MATCH (r:YeoulRecord) WHERE r.kind IN $kinds AND coalesce(r.deleted, false) = false RETURN r.key, r.kind, r.id, r.payload, r.search_text, r.deleted, coalesce(r.version, 0) ORDER BY r.key`
		args["kinds"] = kindArgs
	}
	result, err := b.host.GraphQuery(ctx, engine.GraphQueryRequest{
		Cypher:      cypher,
		Args:        args,
		Consistency: engine.ConsistencyLinearizable,
	})
	if err != nil {
		return nil, err
	}
	if result.Error != "" {
		return nil, fmt.Errorf("Rhiza managed list query failed: %s", result.Error)
	}
	records := make([]Record, 0, len(result.Rows))
	for _, row := range result.Rows {
		rec, err := ParseRecordRow(row)
		if err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	return records, nil
}

func (b *managedBackend) WriteRecords(ctx context.Context, requestID string, writes []RecordWrite) error {
	if requestID == "" {
		return errors.New("Rhiza request ID is required")
	}
	if len(writes) == 0 {
		return nil
	}

	var createKeys []RecordKey
	hasConditional := false
	hasCondUpdate := false
	for _, w := range writes {
		if w.ExpectedVersion != nil {
			hasConditional = true
			if *w.ExpectedVersion == 0 {
				createKeys = append(createKeys, RecordKey{Kind: w.Record.Kind, ID: w.Record.ID})
			} else {
				hasCondUpdate = true
			}
		}
	}
	if len(createKeys) > 0 && (hasCondUpdate || len(createKeys) > 1) {
		existing, err := b.GetRecords(ctx, createKeys)
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			return fmt.Errorf("%w: record already exists", ErrCASConflict)
		}
	}

	cypher, args := buildWriteCypherAndArgs(requestID, writes)
	command := engine.GraphCommand{
		RequestID: requestID,
		Cypher:    cypher,
		Args:      args,
	}
	if err := CheckCommandSize(command); err != nil {
		return err
	}
	if err := b.executeGraph(ctx, command); err != nil {
		return err
	}
	if !hasConditional {
		return nil
	}
	committed, err := b.readCommit(ctx, requestID)
	if err != nil {
		return err
	}
	if !committed {
		return fmt.Errorf("%w: record version conflict", ErrCASConflict)
	}
	return nil
}

func (b *managedBackend) Search(ctx context.Context, query string) ([]Record, error) {
	result, err := b.host.GraphQuery(ctx, engine.GraphQueryRequest{
		Cypher: `MATCH (r:YeoulRecord) WHERE coalesce(r.deleted, false) = false AND r.kind IN $kinds AND r.search_text @@ $query RETURN r.kind, r.id`,
		Args:   map[string]any{"kinds": []any{"Fact", "Episode", "Entity"}, "query": query}, Consistency: engine.ConsistencyLinearizable,
	})
	if err != nil {
		return nil, err
	}
	if result.Error != "" {
		return nil, fmt.Errorf("Rhiza managed search query failed: %s", result.Error)
	}
	return ParseSearchRows(result.Rows)
}

func (b *managedBackend) Ready(ctx context.Context) error { return b.host.Ready(ctx) }

// WatchTip subscribes to zero-consensus local apply wakeups from the managed Rhiza host.
func (b *managedBackend) WatchTip() (<-chan uint64, func(), error) {
	if b == nil || b.host == nil {
		return nil, nil, errors.New("managed Rhiza backend unavailable")
	}
	return b.host.WatchTip()
}

func (b *managedBackend) Close() error {
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		if b.runtime != nil {
			b.closeErr = b.runtime.Close()
		} else if b.host != nil {
			b.closeErr = b.host.Close()
		}
	})
	return b.closeErr
}

func (b *managedBackend) executeGraph(ctx context.Context, command engine.GraphCommand) error {
	response, err := b.host.GraphExecute(ctx, command)
	if err == nil {
		if response.Status != engine.MutationCommitted {
			return fmt.Errorf("Rhiza managed graph mutation status %q (%+v)", response.Status, response.MutationReceipt)
		}
		return nil
	}
	if !errors.Is(err, engine.ErrCommitUnknown) {
		return err
	}
	recovered, recoverErr := b.host.RecoverRequest(ctx, engine.RequestStatusRequest{
		Kind: engine.RequestKindGraph, RequestID: command.RequestID,
	})
	if recoverErr != nil {
		return errors.Join(ErrCommitUnknown, engine.ErrCommitUnknown, err, recoverErr)
	}
	var recoveredStatus engine.MutationStatus
	if recovered.Graph != nil {
		recoveredStatus = recovered.Graph.Status
	}
	if recovered.Kind != engine.RequestKindGraph || string(recovered.RequestID) != command.RequestID || recovered.Graph == nil || recoveredStatus != engine.MutationCommitted {
		return errors.Join(ErrCommitUnknown, engine.ErrCommitUnknown, err,
			fmt.Errorf("recovered graph does not confirm committed request %q (kind %q, request ID %q, graph status %q)", command.RequestID, recovered.Kind, recovered.RequestID, recoveredStatus))
	}
	return nil
}

func (b *managedBackend) readCommit(ctx context.Context, requestID string) (bool, error) {
	result, err := b.host.GraphQuery(ctx, engine.GraphQueryRequest{
		Cypher: `MATCH (c:YeoulCommit {request_id: $request_id}) RETURN c.committed`,
		Args:   map[string]any{"request_id": requestID}, Consistency: engine.ConsistencyLinearizable,
	})
	if err != nil {
		return false, err
	}
	if result.Error != "" {
		return false, fmt.Errorf("Rhiza managed commit query failed: %s", result.Error)
	}
	return len(result.Rows) > 0, nil
}

var _ Backend = (*managedBackend)(nil)
