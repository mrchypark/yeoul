//go:build linux || darwin

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/yeoul/pkg/yeoul"
)

type closeEngine struct {
	yeoul.Engine
	closeCount atomic.Int32
	closed     chan struct{}
	healthyErr error
}

func newCloseEngine() *closeEngine {
	return &closeEngine{closed: make(chan struct{})}
}

func (e *closeEngine) Healthy() error {
	return e.healthyErr
}

func (e *closeEngine) Close(context.Context) error {
	if e.closeCount.Add(1) == 1 {
		close(e.closed)
	}
	return nil
}

func TestManagedRuntimeServesLocallyWithoutLeaderElection(t *testing.T) {
	backend := &fakeBackend{}
	engine := newCloseEngine()
	runtime := newManagedRuntime(backend, "private-admin", func(context.Context) (yeoul.Engine, error) {
		return engine, nil
	})
	runtime.newHandler = func(yeoul.Engine) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
	}

	// Before start, /readyz and API requests fail closed with 503.
	readyReq := httptest.NewRequest(http.MethodGet, "http://pod-a:8080/readyz", nil)
	readyReq.Header.Set("Authorization", "Bearer private-admin")
	readyRec := httptest.NewRecorder()
	runtime.ServeHTTP(readyRec, readyReq)
	if readyRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("pre-start /readyz status = %d, want 503", readyRec.Code)
	}

	if err := runtime.startUntilReady(context.Background()); err != nil {
		t.Fatal(err)
	}

	readyRec = httptest.NewRecorder()
	runtime.ServeHTTP(readyRec, readyReq)
	if readyRec.Code != http.StatusNoContent {
		t.Fatalf("active /readyz status = %d, want 204", readyRec.Code)
	}

	apiReq := httptest.NewRequest(http.MethodGet, "http://pod-a:8080/v1/schema", nil)
	apiRec := httptest.NewRecorder()
	runtime.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusOK {
		t.Fatalf("active API status = %d, want 200", apiRec.Code)
	}

	runtime.stop()
	select {
	case <-engine.closed:
	case <-time.After(time.Second):
		t.Fatal("engine did not close on stop")
	}
	if engine.closeCount.Load() != 1 {
		t.Fatalf("engine close count = %d, want 1", engine.closeCount.Load())
	}
}
