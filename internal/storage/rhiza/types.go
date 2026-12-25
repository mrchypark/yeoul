package rhiza

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Backend is the record-level storage surface used by the managed HA engine.
type Backend interface {
	GetRecord(ctx context.Context, kind, id string) (Record, bool, error)
	GetRecords(ctx context.Context, keys []RecordKey) ([]Record, error)
	ListRecords(ctx context.Context, kinds []string) ([]Record, error)
	WriteRecords(ctx context.Context, requestID string, writes []RecordWrite) error
	Search(ctx context.Context, query string) ([]Record, error)
	Ready(ctx context.Context) error
	Close() error
}

// RecordKey identifies one typed record in Rhiza.
type RecordKey struct {
	Kind string
	ID   string
}

// RecordWrite describes one record mutation with optional per-record optimistic
// concurrency control. ExpectedVersion == nil performs an unconditional upsert;
// &0 requires the record not to exist (or be deleted); &v requires version == v.
type RecordWrite struct {
	Record          Record
	ExpectedVersion *uint64
}

// ManagedProfile is the application-visible portion of the operator-managed
// Rhiza runtime profile. AdminToken must never be logged or persisted.
type ManagedProfile struct {
	AdminToken string
	Guarded    bool
}

type Record struct {
	Key        string
	Kind       string
	ID         string
	Payload    string
	SearchText string
	Deleted    bool
	Version    uint64
}

type ObjectStoreConfig struct {
	Provider, Endpoint, Bucket, Prefix, Region  string
	Insecure                                    bool
	AccessKey, SecretKey, SessionToken          string
	ServiceAccount                              string
	AzureStorageAccount, AzureStorageAccountKey string
	AzureConnectionString                       string
	Durability                                  string
	CheckpointRetainCount                       int
	GCGracePeriodSeconds                        int
}

type MutationTooLargeError struct{ EncodedBytes, Limit int }

func (e *MutationTooLargeError) Error() string {
	return fmt.Sprintf("Rhiza graph delta is %d bytes; limit is %d", e.EncodedBytes, e.Limit)
}

var ErrUnsupported = errors.New("Rhiza is unsupported on this platform")
var ErrCommitUnknown = errors.New("Rhiza graph mutation commit outcome is unknown")
var ErrCASConflict = errors.New("Rhiza state CAS conflict")

const (
	MaxGraphCommandBytes = 96 << 10
)

// EncodeRecordKey returns the canonical Rhiza node key for (kind, id).
func EncodeRecordKey(kind, id string) string {
	return kind + ":" + base64.RawURLEncoding.EncodeToString([]byte(id))
}

// CheckCommandSize validates that a marshaled GraphCommand fits within MaxGraphCommandBytes.
func CheckCommandSize(command any) error {
	encoded, err := json.Marshal(command)
	if err != nil {
		return err
	}
	if len(encoded) > MaxGraphCommandBytes {
		return &MutationTooLargeError{EncodedBytes: len(encoded), Limit: MaxGraphCommandBytes}
	}
	return nil
}

// WriteCommandBytes estimates the exact serialized GraphCommand byte size for writes.
func WriteCommandBytes(requestID string, writes []RecordWrite) (int, error) {
	if len(writes) == 0 {
		return 0, nil
	}
	cypher, args := buildWriteCypherAndArgs(requestID, writes)
	encoded, err := json.Marshal(map[string]any{
		"request_id": requestID,
		"cypher":     cypher,
		"args":       args,
	})
	if err != nil {
		return 0, err
	}
	return len(encoded), nil
}

func buildWriteCypherAndArgs(requestID string, writes []RecordWrite) (string, map[string]any) {
	var condCreates, condUpdates []RecordWrite
	var uncondRows []any
	for _, w := range writes {
		if w.Record.Key == "" {
			w.Record.Key = EncodeRecordKey(w.Record.Kind, w.Record.ID)
		}
		if w.ExpectedVersion == nil {
			uncondRows = append(uncondRows, map[string]any{
				"key": w.Record.Key, "kind": w.Record.Kind, "id": w.Record.ID,
				"payload": w.Record.Payload, "search_text": w.Record.SearchText, "deleted": w.Record.Deleted,
			})
			continue
		}
		if *w.ExpectedVersion == 0 {
			condCreates = append(condCreates, w)
		} else {
			condUpdates = append(condUpdates, w)
		}
	}

	args := map[string]any{"request_id": requestID}
	var clauses []string
	var carriedVars []string

	if len(condUpdates) > 0 {
		var whereClauses []string
		for i, w := range condUpdates {
			alias := fmt.Sprintf("eu%d", i)
			prefix := fmt.Sprintf("cu%d_", i)
			args[prefix+"key"] = w.Record.Key
			args[prefix+"kind"] = w.Record.Kind
			args[prefix+"id"] = w.Record.ID
			args[prefix+"payload"] = w.Record.Payload
			args[prefix+"search"] = w.Record.SearchText
			args[prefix+"deleted"] = w.Record.Deleted
			expected := *w.ExpectedVersion
			args[prefix+"expected"] = expected
			args[prefix+"next"] = expected + 1
			clauses = append(clauses, fmt.Sprintf(`MATCH (%s:YeoulRecord {key: $%skey})`, alias, prefix))
			whereClauses = append(whereClauses, fmt.Sprintf(`coalesce(%s.version, 0) = $%sexpected AND coalesce(%s.deleted, false) = false`, alias, prefix, alias))
			carriedVars = append(carriedVars, alias)
		}
		clauses = append(clauses, "WHERE "+strings.Join(whereClauses, " AND "))
		for i := range condUpdates {
			alias := fmt.Sprintf("eu%d", i)
			prefix := fmt.Sprintf("cu%d_", i)
			clauses = append(clauses, fmt.Sprintf(
				`SET %s.kind = $%skind, %s.id = $%sid, %s.payload = $%spayload, %s.search_text = $%ssearch, %s.deleted = $%sdeleted, %s.version = $%snext, %s.last_mutation = $request_id`,
				alias, prefix, alias, prefix, alias, prefix, alias, prefix, alias, prefix, alias, prefix, alias,
			))
		}
	}

	for i, w := range condCreates {
		alias := fmt.Sprintf("nc%d", i)
		prefix := fmt.Sprintf("cc%d_", i)
		args[prefix+"key"] = w.Record.Key
		args[prefix+"kind"] = w.Record.Kind
		args[prefix+"id"] = w.Record.ID
		args[prefix+"payload"] = w.Record.Payload
		args[prefix+"search"] = w.Record.SearchText
		args[prefix+"deleted"] = w.Record.Deleted
		if len(carriedVars) > 0 {
			clauses = append(clauses, "WITH "+strings.Join(carriedVars, ", "))
		}
		clauses = append(clauses, fmt.Sprintf(
			`MERGE (%s:YeoulRecord {key: $%skey})
ON CREATE SET %s.kind = $%skind, %s.id = $%sid, %s.payload = $%spayload, %s.search_text = $%ssearch, %s.deleted = $%sdeleted, %s.version = 1, %s.last_mutation = $request_id
ON MATCH SET %s.kind = CASE WHEN coalesce(%s.deleted, false) = true THEN $%skind ELSE %s.kind END, %s.id = CASE WHEN coalesce(%s.deleted, false) = true THEN $%sid ELSE %s.id END, %s.payload = CASE WHEN coalesce(%s.deleted, false) = true THEN $%spayload ELSE %s.payload END, %s.search_text = CASE WHEN coalesce(%s.deleted, false) = true THEN $%ssearch ELSE %s.search_text END, %s.version = CASE WHEN coalesce(%s.deleted, false) = true THEN coalesce(%s.version, 0) + 1 ELSE %s.version END, %s.last_mutation = CASE WHEN coalesce(%s.deleted, false) = true THEN $request_id ELSE %s.last_mutation END, %s.deleted = CASE WHEN coalesce(%s.deleted, false) = true THEN $%sdeleted ELSE %s.deleted END
WITH %s
WHERE %s.last_mutation = $request_id`,
			alias, prefix,
			alias, prefix, alias, prefix, alias, prefix, alias, prefix, alias, prefix, alias, alias,
			alias, alias, prefix, alias, alias, alias, prefix, alias, alias, alias, prefix, alias, alias, alias, prefix, alias, alias, alias, alias, alias, alias, alias, alias, alias, alias, prefix, alias,
			alias,
			alias,
		))
		carriedVars = []string{alias}
	}

	hasConditional := len(condCreates) > 0 || len(condUpdates) > 0
	if hasConditional {
		if len(condCreates) == 0 && len(carriedVars) > 0 {
			clauses = append(clauses, "WITH "+strings.Join(carriedVars, ", "))
		}
		clauses = append(clauses, `MERGE (cm:YeoulCommit {request_id: $request_id})
SET cm.committed = true`)
	}

	if len(uncondRows) > 0 {
		args["rows"] = uncondRows
		if hasConditional {
			clauses = append(clauses, "WITH cm")
		}
		clauses = append(clauses, `UNWIND $rows AS row
MERGE (r:YeoulRecord {key: row.key})
SET r.kind = row.kind, r.id = row.id, r.payload = row.payload, r.search_text = row.search_text, r.deleted = row.deleted, r.version = coalesce(r.version, 0) + 1`)
	}

	return strings.Join(clauses, "\n"), args
}

// ParseRecordRow decodes a 6-column or 7-column YeoulRecord query row.
func ParseRecordRow(row []any) (Record, error) {
	if len(row) != 6 && len(row) != 7 {
		return Record{}, fmt.Errorf("Rhiza YeoulRecord row has %d columns", len(row))
	}
	key, keyOK := row[0].(string)
	kind, kindOK := row[1].(string)
	id, idOK := row[2].(string)
	payload, payloadOK := row[3].(string)
	searchText, searchOK := row[4].(string)
	deleted, deletedOK := row[5].(bool)
	if !keyOK || !kindOK || !idOK || !payloadOK || !searchOK || !deletedOK || key == "" {
		return Record{}, errors.New("Rhiza YeoulRecord row has invalid properties")
	}
	var version uint64
	if len(row) == 7 {
		v, err := parseUint64Value(row[6])
		if err != nil {
			return Record{}, err
		}
		version = v
	}
	return Record{
		Key:        key,
		Kind:       kind,
		ID:         id,
		Payload:    payload,
		SearchText: searchText,
		Deleted:    deleted,
		Version:    version,
	}, nil
}

// ParseSearchRows decodes (kind, id) rows from a YeoulRecord full-text search.
func ParseSearchRows(rows [][]any) ([]Record, error) {
	out := make([]Record, 0, len(rows))
	for _, row := range rows {
		if len(row) != 2 {
			return nil, fmt.Errorf("Rhiza search row has %d columns", len(row))
		}
		kind, kindOK := row[0].(string)
		id, idOK := row[1].(string)
		if !kindOK || !idOK {
			return nil, errors.New("Rhiza search row has invalid properties")
		}
		out = append(out, Record{Kind: kind, ID: id})
	}
	return out, nil
}

func parseUint64Value(value any) (uint64, error) {
	switch value := value.(type) {
	case uint64:
		return value, nil
	case uint32:
		return uint64(value), nil
	case int64:
		if value >= 0 {
			return uint64(value), nil
		}
	case int32:
		if value >= 0 {
			return uint64(value), nil
		}
	case int:
		if value >= 0 {
			return uint64(value), nil
		}
	case float64:
		if value >= 0 && value == float64(uint64(value)) {
			return uint64(value), nil
		}
	case json.Number:
		return strconv.ParseUint(string(value), 10, 64)
	}
	return 0, fmt.Errorf("unsupported uint64 value %T", value)
}
