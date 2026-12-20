package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rhizastore "github.com/mrchypark/yeoul/internal/storage/rhiza"
	"github.com/mrchypark/yeoul/pkg/yeoul"
)

type testManagedBackend struct {
	rhizastore.Backend
	readyErr   error
	closeErr   error
	closeCalls atomic.Int32
	onClose    func()
}

func (b *testManagedBackend) Ready(context.Context) error { return b.readyErr }

func (b *testManagedBackend) Close() error {
	b.closeCalls.Add(1)
	if b.onClose != nil {
		b.onClose()
	}
	return b.closeErr
}

type testManagedEngine struct {
	yeoul.Engine
	mu         sync.Mutex
	closeCalls int
	onClose    func()
}

func (e *testManagedEngine) Close(context.Context) error {
	e.mu.Lock()
	e.closeCalls++
	run := e.closeCalls == 1 && e.onClose != nil
	e.mu.Unlock()
	if run {
		e.onClose()
	}
	return nil
}

func (e *testManagedEngine) closes() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closeCalls
}

func TestManagedRuntimeLifecycleAndReadiness(t *testing.T) {
	backend := &testManagedBackend{}
	engine := &testManagedEngine{}
	runtime := newManagedRuntime(backend, "private-admin", engine, "8080")
	runtime.newHandler = func(yeoul.Engine) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
	}

	apiReady := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://pod-a:8080/readyz", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		runtime.ServeHTTP(rec, req)
		return rec
	}
	healthReady := func(method string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://pod-a:8081/readyz", nil)
		rec := httptest.NewRecorder()
		runtime.ServeHealthHTTP(rec, req)
		return rec
	}

	if rec := apiReady("private-admin"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("inactive authenticated /readyz status = %d, want 503", rec.Code)
	}
	if rec := healthReady(http.MethodGet); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("inactive health /readyz status = %d, want 503", rec.Code)
	}
	if err := runtime.activate(); err != nil {
		t.Fatal(err)
	}
	if rec := apiReady(""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /readyz status = %d, want 401", rec.Code)
	}
	if rec := apiReady("wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-token /readyz status = %d, want 401", rec.Code)
	}
	if rec := apiReady("private-admin"); rec.Code != http.StatusNoContent {
		t.Fatalf("active authenticated /readyz status = %d, want 204", rec.Code)
	}
	if rec := healthReady(http.MethodGet); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("healthy health probe = status %d, body %q, cache %q", rec.Code, rec.Body.String(), rec.Header().Get("Cache-Control"))
	}
	if rec := healthReady(http.MethodHead); rec.Code != http.StatusNoContent {
		t.Fatalf("healthy HEAD health probe status = %d, want 204", rec.Code)
	}

	apiReq := httptest.NewRequest(http.MethodGet, "http://pod-a:8080/v1/schema", nil)
	apiRec := httptest.NewRecorder()
	runtime.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusOK {
		t.Fatalf("active API status = %d, want 200", apiRec.Code)
	}

	backend.readyErr = errors.New("secret backend detail")
	if rec := apiReady("private-admin"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unready authenticated /readyz status = %d, want 503", rec.Code)
	}
	if rec := healthReady(http.MethodGet); rec.Code != http.StatusServiceUnavailable || rec.Body.Len() != 0 || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("unready health probe leaked detail: status %d body %q", rec.Code, rec.Body.String())
	}

	backend.readyErr = nil
	runtime.markStopping()
	if rec := apiReady("private-admin"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("stopping authenticated /readyz status = %d, want 503", rec.Code)
	}
	if rec := healthReady(http.MethodGet); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("stopping health /readyz status = %d, want 503", rec.Code)
	}

	if err := runtime.close(); err != nil {
		t.Fatal(err)
	}
	if engine.closes() != 1 {
		t.Fatalf("engine close calls = %d, want 1", engine.closes())
	}
	if backend.closeCalls.Load() != 1 {
		t.Fatalf("backend close calls = %d, want 1", backend.closeCalls.Load())
	}
}

func TestManagedHealthProbeSurfaceOnly(t *testing.T) {
	backend := &testManagedBackend{}
	runtime := newManagedRuntime(backend, "private-admin", &testManagedEngine{}, "8080")
	if err := runtime.activate(); err != nil {
		t.Fatal(err)
	}
	defer runtime.close()

	for name, req := range map[string]*http.Request{
		"post readyz": httptest.NewRequest(http.MethodPost, "http://pod-a:8081/readyz", nil),
		"other path":  httptest.NewRequest(http.MethodGet, "http://pod-a:8081/v1/health", nil),
		"root":        httptest.NewRequest(http.MethodGet, "http://pod-a:8081/", nil),
	} {
		t.Run(name, func(t *testing.T) {
			wanted := http.StatusNotFound
			if strings.HasPrefix(req.URL.Path, "/readyz") {
				wanted = http.StatusMethodNotAllowed
			}
			rec := httptest.NewRecorder()
			runtime.ServeHealthHTTP(rec, req)
			if rec.Code != wanted {
				t.Fatalf("status = %d, want %d", rec.Code, wanted)
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("health endpoint wrote body %q", rec.Body.String())
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
			}
		})
	}
}

func TestManagedRuntimeCloseClosesEngineBeforeRhizaRuntime(t *testing.T) {
	var mu sync.Mutex
	var order []string
	backend := &testManagedBackend{onClose: func() {
		mu.Lock()
		order = append(order, "rhiza")
		mu.Unlock()
	}}
	engine := &testManagedEngine{onClose: func() {
		mu.Lock()
		order = append(order, "engine")
		mu.Unlock()
	}}
	runtime := newManagedRuntime(backend, "private-admin", engine, "8080")
	if err := runtime.activate(); err != nil {
		t.Fatal(err)
	}
	if err := runtime.close(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	if len(got) != 2 || got[0] != "engine" || got[1] != "rhiza" {
		t.Fatalf("close order = %v, want [engine rhiza]", got)
	}
}

func TestManagedRuntimeDrainRejectsNewRequestsAndFinishesInflight(t *testing.T) {
	backend := &testManagedBackend{}
	engine := &testManagedEngine{}
	runtime := newManagedRuntime(backend, "private-admin", engine, "8080")
	started := make(chan struct{})
	release := make(chan struct{})
	runtime.newHandler = func(yeoul.Engine) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			w.WriteHeader(http.StatusOK)
		})
	}
	if err := runtime.activate(); err != nil {
		t.Fatal(err)
	}
	defer runtime.close()

	inflight := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "http://pod-a:8080/v1/schema", nil)
		rec := httptest.NewRecorder()
		runtime.ServeHTTP(rec, req)
		inflight <- rec.Code
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not start")
	}

	runtime.markStopping()
	newReq := httptest.NewRequest(http.MethodGet, "http://pod-a:8080/v1/schema", nil)
	newRec := httptest.NewRecorder()
	runtime.ServeHTTP(newRec, newReq)
	if newRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("new request during drain status = %d, want 503", newRec.Code)
	}

	close(release)
	select {
	case code := <-inflight:
		if code != http.StatusOK {
			t.Fatalf("in-flight request status = %d, want 200", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not finish")
	}
}

func TestRunManagedUsesProfileTokenAndMarksUnreadyOnCancel(t *testing.T) {
	oldDelay := gracefulDrainDelay
	gracefulDrainDelay = 250 * time.Millisecond
	t.Cleanup(func() { gracefulDrainDelay = oldDelay })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine, err := yeoul.Open(ctx, yeoul.Config{InMemory: true})
	if err != nil {
		t.Fatal(err)
	}
	backend := &testManagedBackend{}
	apiListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = engine.Close(context.Background())
		t.Fatal(err)
	}
	healthListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = apiListener.Close()
		_ = engine.Close(context.Background())
		t.Fatal(err)
	}
	apiAddress := apiListener.Addr().String()
	healthAddress := healthListener.Addr().String()
	remaining := []net.Listener{apiListener, healthListener}
	openers := managedOpeners{
		readProfile: func() (rhizastore.ManagedProfile, error) {
			return rhizastore.ManagedProfile{AdminToken: "profile-admin"}, nil
		},
		openBackend: func(context.Context) (rhizastore.Backend, error) {
			return backend, nil
		},
		openEngine: func(context.Context, rhizastore.Backend) (yeoul.Engine, error) {
			return engine, nil
		},
		listen: func(string, string) (net.Listener, error) {
			if len(remaining) == 0 {
				return nil, errors.New("unexpected listener request")
			}
			listener := remaining[0]
			remaining = remaining[1:]
			return listener, nil
		},
	}

	finished := make(chan error, 1)
	go func() {
		finished <- runManagedWith(ctx, options{
			managed:      true,
			listen:       apiAddress,
			healthListen: healthAddress,
		}, openers)
	}()

	transport := &http.Transport{DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: time.Second, Transport: transport}
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, requestErr := client.Get("http://" + healthAddress + "/readyz")
		if requestErr == nil {
			_ = response.Body.Close()
			if response.StatusCode != http.StatusNoContent {
				cancel()
				t.Fatalf("initial health status = %d, want 204", response.StatusCode)
			}
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("managed health listener did not become ready: %v", requestErr)
		}
		time.Sleep(10 * time.Millisecond)
	}

	request, _ := http.NewRequest(http.MethodGet, "http://"+apiAddress+"/v1/health", nil)
	response, err := client.Do(request)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		cancel()
		t.Fatalf("unauthenticated API status = %d, want 401", response.StatusCode)
	}

	request, _ = http.NewRequest(http.MethodGet, "http://"+apiAddress+"/v1/health", nil)
	request.Header.Set("Authorization", "Bearer profile-admin")
	response, err = client.Do(request)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("profile-token API status = %d, want 200", response.StatusCode)
	}

	cancel()
	unreadyDeadline := time.Now().Add(150 * time.Millisecond)
	for {
		response, requestErr := client.Get("http://" + healthAddress + "/readyz")
		if requestErr == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusServiceUnavailable {
				break
			}
		}
		if time.Now().After(unreadyDeadline) {
			t.Fatal("health listener did not become unready immediately after cancellation")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("runManagedWith returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("managed server did not finish graceful shutdown")
	}
	if backend.closeCalls.Load() != 1 {
		t.Fatalf("backend close calls = %d, want 1", backend.closeCalls.Load())
	}
	for _, address := range []string{apiAddress, healthAddress} {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			t.Fatalf("listener %s was not released: %v", address, err)
		}
		_ = listener.Close()
	}
}
