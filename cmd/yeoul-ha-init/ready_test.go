//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mrchypark/yeoul/pkg/yeoul"
)

type readyTestBackend struct {
	readyErr error
}

func (b *readyTestBackend) Ready(context.Context) error { return b.readyErr }
func (b *readyTestBackend) Close() error                { return nil }

func TestManagedRuntimeReadyzReflectsEngineHealth(t *testing.T) {
	eng := newCloseEngine()
	rt := newManagedRuntime(&readyTestBackend{}, "test-token", func(context.Context) (yeoul.Engine, error) {
		return eng, nil
	})
	rt.mu.Lock()
	rt.active = true
	rt.engine = eng
	rt.mu.Unlock()

	doReady := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		return rec
	}

	if rec := doReady(); rec.Code != http.StatusNoContent {
		t.Fatalf("healthy /readyz status = %d, want 204", rec.Code)
	}

	eng.healthyErr = errors.New("storage poisoned")
	rec := doReady()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("poisoned /readyz status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "engine poisoned") {
		t.Fatalf("poisoned /readyz body = %q, want engine poisoned", rec.Body.String())
	}

	eng.healthyErr = nil
	rt.markStopping()
	rec = doReady()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("stopping /readyz status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "storage not ready") {
		t.Fatalf("stopping /readyz body = %q, want storage not ready", rec.Body.String())
	}
}
