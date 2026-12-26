//go:build linux || darwin

package rhiza

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	engine "github.com/mrchypark/rhiza"
)

const (
	pageSize        = 64
	recordBatchSize = 16
)

const recordsByKeysQuery = `MATCH (r:YeoulRecord) WHERE r.key IN $keys RETURN r.key, r.kind, r.id, r.payload, r.search_text, r.deleted`

type DB struct{ db *engine.DB }

func Supported() bool { return true }

// yeoulLocalGraphNodePropertyIndexes returns the immutable index profile for
// Local Rhiza stores. Keeping only YeoulRecord.key preserves ConfigDigest
// compatibility with existing local stores and backup archives while enabling
// NodeIndexSeek for exact-key lookups and batched r.key IN $keys replay.
func yeoulLocalGraphNodePropertyIndexes() []engine.GraphNodePropertyIndex {
	return []engine.GraphNodePropertyIndex{
		{Label: "YeoulRecord", Property: "key"},
	}
}

// yeoulManagedGraphNodePropertyIndexes returns the recommended index profile
// for new Managed HA clusters, adding YeoulRecord.kind for r.kind IN $kinds
// probing in ListRecords and Search (latticedb-go v0.19.0+).
func yeoulManagedGraphNodePropertyIndexes() []engine.GraphNodePropertyIndex {
	return []engine.GraphNodePropertyIndex{
		{Label: "YeoulRecord", Property: "key"},
		{Label: "YeoulRecord", Property: "kind"},
	}
}

func Open(dataDir string, backups ...*ObjectStoreConfig) (*DB, error) {
	if len(backups) > 1 {
		return nil, fmt.Errorf("Rhiza accepts at most one object-store configuration")
	}
	var backup *ObjectStoreConfig
	if len(backups) == 1 {
		backup = backups[0]
	}
	config := engine.Config{
		Local:                         true,
		NodeID:                        "yeoul-local",
		DataDir:                       dataDir,
		LocalGraphNodePropertyIndexes: yeoulLocalGraphNodePropertyIndexes(),
	}
	if backup != nil {
		config.ObjStoreProvider = backup.Provider
		config.ObjStoreEndpoint = backup.Endpoint
		config.ObjStoreBucket = backup.Bucket
		config.ObjStorePrefix = backup.Prefix
		config.ObjStoreRegion = backup.Region
		config.ObjStoreInsecure = backup.Insecure
		config.ObjStoreAccessKey = backup.AccessKey
		config.ObjStoreSecretKey = backup.SecretKey
		config.ObjStoreSessionToken = backup.SessionToken
		config.ObjStoreServiceAccount = backup.ServiceAccount
		config.ObjStoreAzureStorageAccount = backup.AzureStorageAccount
		config.ObjStoreAzureStorageAccountKey = backup.AzureStorageAccountKey
		config.ObjStoreAzureConnectionString = backup.AzureConnectionString
		switch backup.Durability {
		case "", "before-ack":
			config.ObjStoreDurability = engine.ObjectStoreDurabilityBeforeAck
		case "async":
			config.ObjStoreDurability = engine.ObjectStoreDurabilityAsync
		default:
			return nil, fmt.Errorf("unsupported Rhiza object-store durability %q", backup.Durability)
		}
		if backup.CheckpointRetainCount > 0 {
			config.CheckpointRetainCount = backup.CheckpointRetainCount
		}
		if backup.GCGracePeriodSeconds > 0 {
			config.ObjStoreGCGracePeriod = time.Duration(backup.GCGracePeriodSeconds) * time.Second
		}
	}
	db, err := engine.Open(context.Background(), config)
	if err != nil {
		return nil, err
	}
	return &DB{db: db}, nil
}

func (db *DB) Close() error { return db.db.Close() }

func (db *DB) Apply(ctx context.Context, requestID string, records []Record) error {
	rows := make([]any, len(records))
	keys := make([]any, len(records))
	for i, record := range records {
		keys[i] = record.Key
		rows[i] = map[string]any{
			"key": record.Key, "kind": record.Kind, "id": record.ID,
			"payload": record.Payload, "search_text": record.SearchText, "deleted": record.Deleted,
		}
	}
	command := engine.GraphCommand{
		RequestID: requestID,
		Cypher: `UNWIND $rows AS row
MERGE (r:YeoulRecord {key: row.key})
SET r.kind = row.kind, r.id = row.id, r.payload = row.payload, r.search_text = row.search_text, r.deleted = row.deleted`,
		Args:   map[string]any{"rows": rows},
		Events: []engine.GraphStreamEvent{{Stream: "yeoul.catalog.v1", Kind: "records.changed", Payload: map[string]any{"keys": keys}}},
	}
	if err := CheckCommandSize(command); err != nil {
		return err
	}
	response, err := db.db.GraphExecute(ctx, command)
	if err == nil {
		if response.Status != engine.MutationCommitted {
			return fmt.Errorf("Rhiza graph mutation status %q", response.Status)
		}
		return nil
	}
	if !errors.Is(err, engine.ErrCommitUnknown) {
		return err
	}
	status, statusErr := db.db.RequestStatus(ctx, engine.RequestStatusRequest{Kind: engine.RequestKindGraph, RequestID: requestID})
	if statusErr == nil {
		switch status.State {
		case engine.RequestStateCommitted:
			return nil
		case engine.RequestStateRejected:
			return fmt.Errorf("Rhiza graph mutation was rejected: %s", status.Receipt.ErrorCode)
		}
	}
	response, retryErr := db.db.GraphExecute(ctx, command)
	if retryErr == nil {
		if response.Status == engine.MutationCommitted {
			return nil
		}
		return fmt.Errorf("Rhiza graph mutation retry status %q", response.Status)
	}
	return errors.Join(ErrCommitUnknown, engine.ErrCommitUnknown, err, statusErr, retryErr)
}

func (db *DB) Records(ctx context.Context) ([]Record, error) {
	// The catalog is canonical recovery metadata and must not be trimmed.
	// shortcut: startup replays all history; add verified snapshots if this becomes costly.
	keys := make(map[string]struct{})
	var after uint64
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result, err := db.db.GraphStreamRead(ctx, engine.GraphStreamReadRequest{
			Stream: "yeoul.catalog.v1", AfterSequence: after, Limit: pageSize, Consistency: engine.ConsistencyLocal,
		})
		if err != nil {
			return nil, err
		}
		for _, event := range result.Records {
			if event.Sequence != after+1 || event.Kind != "records.changed" {
				return nil, fmt.Errorf("Rhiza Yeoul catalog has a sequence gap or unknown event at %d", event.Sequence)
			}
			payload, ok := event.Payload.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("Rhiza Yeoul catalog event %d has invalid payload", event.Sequence)
			}
			eventKeys, ok := payload["keys"].([]any)
			if !ok {
				return nil, fmt.Errorf("Rhiza Yeoul catalog event %d has invalid keys", event.Sequence)
			}
			for _, value := range eventKeys {
				key, ok := value.(string)
				if !ok || key == "" {
					return nil, fmt.Errorf("Rhiza Yeoul catalog event %d has invalid key", event.Sequence)
				}
				keys[key] = struct{}{}
			}
			after = event.Sequence
		}
		// GraphStreamRead has no HasMore field. A short page is not a terminal
		// signal, so only an empty read ends replay.
		if len(result.Records) == 0 {
			break
		}
	}
	if after == 0 {
		result, err := db.db.GraphQuery(ctx, engine.GraphQueryRequest{
			Cypher: `MATCH (r:YeoulRecord {key: $key}) RETURN r.key LIMIT 1`,
			Args:   map[string]any{"key": "YeoulMeta:c3RhdGU"}, Consistency: engine.ConsistencyLocal,
		})
		if err != nil {
			return nil, err
		}
		if result.Error != "" {
			return nil, fmt.Errorf("Rhiza Yeoul metadata probe failed: %s", result.Error)
		}
		if len(result.Rows) != 0 {
			return nil, fmt.Errorf("Rhiza Yeoul catalog is empty but application metadata exists")
		}
	}
	sortedKeys := make([]string, 0, len(keys))
	for key := range keys {
		sortedKeys = append(sortedKeys, key)
	}
	slices.Sort(sortedKeys)

	records := make([]Record, 0, len(sortedKeys))
	batchLimit := recordBatchSize
	for start := 0; start < len(sortedKeys); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := min(start+batchLimit, len(sortedKeys))
		batch := sortedKeys[start:end]
		batchArgs := make([]any, len(batch))
		expected := make(map[string]struct{}, len(batch))
		for i, key := range batch {
			batchArgs[i] = key
			expected[key] = struct{}{}
		}
		result, err := db.db.GraphQuery(ctx, engine.GraphQueryRequest{
			Cypher: recordsByKeysQuery,
			Args:   map[string]any{"keys": batchArgs}, Consistency: engine.ConsistencyLocal,
		})
		if err != nil {
			if errors.Is(err, engine.ErrGraphResourceLimit) && len(batch) > 1 {
				batchLimit = max(1, len(batch)/2)
				continue
			}
			return nil, err
		}
		if result.Error != "" {
			return nil, fmt.Errorf("Rhiza Yeoul catalog batch query failed: %s", result.Error)
		}
		seen := make(map[string]struct{}, len(batch))
		for _, row := range result.Rows {
			rec, err := ParseRecordRow(row)
			if err != nil {
				return nil, fmt.Errorf("Rhiza YeoulRecord row has invalid properties: %w", err)
			}
			if _, ok := expected[rec.Key]; !ok {
				return nil, fmt.Errorf("Rhiza Yeoul catalog batch returned unexpected record %q", rec.Key)
			}
			if _, dup := seen[rec.Key]; dup {
				return nil, fmt.Errorf("Rhiza Yeoul catalog references duplicate record %q", rec.Key)
			}
			seen[rec.Key] = struct{}{}
			records = append(records, rec)
		}
		if len(seen) != len(batch) {
			for _, key := range batch {
				if _, ok := seen[key]; !ok {
					return nil, fmt.Errorf("Rhiza Yeoul catalog references missing record %q", key)
				}
			}
		}
		start = end
	}
	return records, nil
}

func (db *DB) Search(ctx context.Context, query string) ([]Record, error) {
	result, err := db.db.GraphQuery(ctx, engine.GraphQueryRequest{
		Cypher: `MATCH (r:YeoulRecord) WHERE r.deleted = false AND r.kind IN $kinds AND r.search_text @@ $query RETURN r.kind, r.id`,
		Args:   map[string]any{"kinds": []any{"Fact", "Episode", "Entity"}, "query": query}, Consistency: engine.ConsistencyLocal,
	})
	if err != nil {
		return nil, err
	}
	if result.Error != "" {
		return nil, fmt.Errorf("Rhiza local search query failed: %s", result.Error)
	}
	return ParseSearchRows(result.Rows)
}

// WatchTip subscribes to zero-consensus local apply wakeups from Rhiza.
func (db *DB) WatchTip() (<-chan uint64, func(), error) {
	return db.db.WatchTip()
}

// ObjectStoreStats returns Rhiza's local object-store backup statistics when enabled.
func (db *DB) ObjectStoreStats() (engine.ObjectStoreStats, bool) {
	return db.db.ObjectStoreStats()
}
