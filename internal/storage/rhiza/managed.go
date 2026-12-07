//go:build linux || darwin

package rhiza

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	engine "github.com/mrchypark/rhiza"
	"github.com/mrchypark/rhiza/pkg/managedbootstrap"
	"github.com/mrchypark/rhiza/pkg/managedsql"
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
	Close() error
}

type managedBackend struct {
	host      managedSQLHost
	cleanup   func() error
	cancel    context.CancelFunc
	loopDone  chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// OpenManaged opens the operator-managed Rhiza runtime and starts its replica
// replacement loop. Close owns both the host and the LoadConfig cleanup.
func OpenManaged(ctx context.Context, cfg ManagedConfig) (Backend, error) {
	profilePath := cfg.ProfilePath
	if profilePath == "" {
		profilePath = operator.V1Alpha2ManagedRuntimeProfilePath
	}
	identityPath := cfg.IdentityPath
	if identityPath == "" {
		identityPath = operator.V1Alpha2BootstrapIdentityPath
	}
	bootstrapPath := cfg.BootstrapPath
	if bootstrapPath == "" {
		bootstrapPath = operator.V1Alpha2BootstrapHandoffPath
	}
	repairPath := cfg.RepairPath
	if repairPath == "" {
		repairPath = managedbootstrap.RepairHandoffPath
	}

	file, err := os.Open(profilePath)
	if err != nil {
		return nil, errors.New("managed Rhiza profile unavailable")
	}
	profile, decodeErr := operator.DecodeV1Alpha2RuntimeProfile(file)
	closeErr := file.Close()
	if err := errors.Join(decodeErr, closeErr); err != nil {
		return nil, errors.New("invalid managed Rhiza profile")
	}
	if profile.ApplicationProtocol != managedGraphProtocol || profile.EvidenceFormat != managedGraphProtocol {
		return nil, errors.New("managed Rhiza profile requires the graph append-only protocol")
	}

	ref := operator.V1Alpha2ClusterRef{
		Name:      os.Getenv("RHIZA_CLUSTER_NAME"),
		Namespace: os.Getenv("POD_NAMESPACE"),
		UID:       os.Getenv("RHIZA_CLUSTER_UID"),
	}
	podName, podUID := os.Getenv("POD_NAME"), os.Getenv("POD_UID")
	if ref.Name == "" || ref.Namespace == "" || ref.UID == "" || podName == "" || podUID == "" {
		return nil, errors.New("managed Rhiza execution identity required")
	}
	kube, err := operator.NewInCluster(ref.Namespace)
	if err != nil {
		return nil, fmt.Errorf("managed Rhiza Kubernetes client unavailable: %w", err)
	}

	hostCfg, cleanup, err := managedbootstrap.LoadConfig(ctx, managedbootstrap.ConfigRequest{
		Kube: kube, Ref: ref, PodName: podName, PodUID: podUID,
		IdentityPath: identityPath, BootstrapPath: bootstrapPath, RepairPath: repairPath,
		Profile: profile,
	})
	if cleanup == nil {
		cleanup = func() error { return nil }
	}
	if err != nil {
		return nil, errors.Join(err, cleanup())
	}
	host, err := managedsql.Open(ctx, hostCfg)
	if err != nil {
		var hostCloseErr error
		if host != nil {
			hostCloseErr = host.Close()
		}
		return nil, errors.Join(err, hostCloseErr, cleanup())
	}

	loopCtx, cancel := context.WithCancel(ctx)
	backend := &managedBackend{host: host, cleanup: cleanup, cancel: cancel, loopDone: make(chan struct{})}
	go func() {
		defer close(backend.loopDone)
		runManagedReplacementLoop(loopCtx, host, hostCfg)
	}()
	return backend, nil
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

func (b *managedBackend) Close() error {
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		if b.cancel != nil {
			b.cancel()
		}
		if b.loopDone != nil {
			<-b.loopDone
		}
		var hostErr, cleanupErr error
		if b.host != nil {
			hostErr = b.host.Close()
		}
		if b.cleanup != nil {
			cleanupErr = b.cleanup()
		}
		b.closeErr = errors.Join(hostErr, cleanupErr)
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

func runManagedReplacementLoop(ctx context.Context, host *managedsql.Host, cfg managedsql.Config) {
	last := ""
	for {
		if ctx.Err() != nil {
			return
		}
		attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
		stage, err := reconcileManagedReplacement(attempt, host, cfg)
		cancel()
		outcome := stage + ":ok"
		if err != nil {
			outcome = fmt.Sprintf("%s:%T", stage, err)
		}
		if outcome != last && ctx.Err() == nil {
			log.Printf("managed Rhiza replacement %s", outcome)
			last = outcome
		}
		wait := 2*time.Second + time.Duration(rand.IntN(1000))*time.Millisecond
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func reconcileManagedReplacement(ctx context.Context, host *managedsql.Host, cfg managedsql.Config) (string, error) {
	stage, err := host.ReconcileExternalReplicas(ctx)
	if err != nil || (stage != "disabled" && stage != "idle" && stage != "ordinary-repair") {
		return stage, err
	}
	admission, err := operator.LoadV1Alpha2Admission(ctx, cfg.Store, cfg.Ref)
	if err != nil {
		return "authority", err
	}
	if repair, ok := admission.Repair(); ok && repair.State == "Closed" {
		plan, err := host.PlanVoterReplacement(ctx, operator.V1Alpha2RepairPodRequest{}, nil)
		if err != nil {
			return "closed-candidate-blocked", err
		}
		if plan == nil {
			return "idle", nil
		}
		stage := "closed-remove"
		if repair.PreparedHandoff != nil {
			stage = "closed-learner-add"
		}
		return stage, host.ReplaceVoter(ctx, *plan)
	}
	_, port, err := net.SplitHostPort(cfg.Runtime.PeerAddr)
	if err != nil {
		return "discovery", err
	}
	peerPort, err := strconv.Atoi(port)
	if err != nil {
		return "discovery", err
	}
	pods, err := operator.ObserveV1Alpha2ManagedPods(ctx, cfg.Store, cfg.Ref, peerPort)
	if err != nil {
		return "discovery", err
	}
	present := make([]engine.NodeID, 0, len(pods))
	for _, pod := range pods {
		present = append(present, pod.Member.NodeID)
	}
	for _, pod := range pods {
		if !pod.Candidate {
			continue
		}
		plan, err := host.PlanVoterReplacement(ctx, pod.Member, present)
		if err != nil {
			return "plan", err
		}
		if plan != nil {
			return "replace", host.ReplaceVoter(ctx, *plan)
		}
	}
	return "idle", nil
}

var _ Backend = (*managedBackend)(nil)
