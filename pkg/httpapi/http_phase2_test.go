package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/mrchypark/yeoul/pkg/yeoul"
)

func TestHTTPBriefingReflectWorklistAndContextEndpoints(t *testing.T) {
	ctx := context.Background()
	eng, err := yeoul.Open(ctx, yeoul.Config{
		Driver:          yeoul.StorageDriverLattice,
		DatabasePath:    filepath.Join(t.TempDir(), "http-phase2.ltdb"),
		CreateIfMissing: true,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close(ctx) }()

	ep, err := eng.IngestEpisode(ctx, yeoul.EpisodeInput{Kind: "note", Content: "gateway timeout policy 30s"})
	if err != nil {
		t.Fatalf("IngestEpisode: %v", err)
	}
	subj, _ := eng.UpsertEntity(ctx, yeoul.EntityInput{Namespace: "svc", Type: "Service", CanonicalName: "Gateway"})
	_, err = eng.AssertFact(ctx, yeoul.FactInput{
		Predicate:            "TIMEOUT",
		SubjectID:            subj.ID,
		ValueText:            "gateway timeout policy 30s",
		SupportingEpisodeIDs: []string{ep.EpisodeID},
	})
	if err != nil {
		t.Fatalf("AssertFact: %v", err)
	}

	h := NewHandler(eng, Config{LoopbackOnly: true})
	post := func(path string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Host = "127.0.0.1:8080"
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range []struct {
		path string
		body string
	}{
		{"/v1/query/briefing", `{}`},
		{"/v1/query/reflect-worklist", `{}`},
		{"/v1/query/context", `{"query_text":"gateway timeout","max_tokens":100}`},
	} {
		rec := post(tc.path, tc.body)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s status = %d, body = %s", tc.path, rec.Code, rec.Body.String())
		}
		var env map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode %s response: %v", tc.path, err)
		}
		if env["data"] == nil {
			t.Fatalf("POST %s returned nil data: %s", tc.path, rec.Body.String())
		}
	}
}
