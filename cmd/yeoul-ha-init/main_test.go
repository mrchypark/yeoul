//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseServeOptions(t *testing.T) {
	options, err := parseServeOptions([]string{
		"--runtime-profile", "/profile.json",
		"--identity-file", "/identity.json",
		"--handoff-file", "/bootstrap.json",
		"--repair-handoff-file", "/repair.json",
		"--listen", "127.0.0.1:8080",
	})
	if err != nil {
		t.Fatal(err)
	}
	if options.ProfilePath != "/profile.json" || options.IdentityPath != "/identity.json" || options.BootstrapPath != "/bootstrap.json" || options.RepairPath != "/repair.json" {
		t.Fatalf("unexpected paths: %+v", options.managedPaths)
	}

	for _, args := range [][]string{
		{"--listen", "127.0.0.1:8081"},
		{"--listen", "localhost:8080"},
		{"unexpected"},
	} {
		if _, err := parseServeOptions(args); err == nil {
			t.Fatalf("expected parse failure for %v", args)
		}
	}
}

func TestRunRejectsUnknownCommand(t *testing.T) {
	err := run(context.Background(), []string{"unknown"})
	if err == nil || !strings.Contains(err.Error(), "serve-managed-sql") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCheckReadyUsesAdminToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" || r.Header.Get("Authorization") != "Bearer private-admin" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := server.Client()
	if err := checkReady(context.Background(), client, server.URL+"/readyz", "private-admin"); err != nil {
		t.Fatalf("ready request failed: %v", err)
	}
	if err := checkReady(context.Background(), client, server.URL+"/readyz", "wrong"); err == nil {
		t.Fatal("wrong token unexpectedly became ready")
	}
	if err := checkReady(context.Background(), client, server.URL+"/readyz", ""); err == nil {
		t.Fatal("empty token unexpectedly became ready")
	}
}

type fakeBackend struct {
	readyErr   error
	closeErr   error
	closeCalls int
}

func (b *fakeBackend) Ready(context.Context) error { return b.readyErr }
func (b *fakeBackend) Close() error {
	b.closeCalls++
	return b.closeErr
}

func TestFinishManagedServeJoinsBothErrorsAndClosesOnce(t *testing.T) {
	serveErr := errors.New("serve failed")
	closeErr := errors.New("close failed")
	backend := &fakeBackend{closeErr: closeErr}
	err := finishManagedServe(serveErr, backend)
	if !errors.Is(err, serveErr) || !errors.Is(err, closeErr) {
		t.Fatalf("joined error = %v", err)
	}
	if backend.closeCalls != 1 {
		t.Fatalf("backend close calls = %d", backend.closeCalls)
	}
}

func TestReadyEndpointRequiresTokenAndBackendReadiness(t *testing.T) {
	backend := &fakeBackend{readyErr: errors.New("not ready")}
	runtime := newManagedRuntime(backend, "private-admin", nil)
	runtime.active = true

	request := httptest.NewRequest(http.MethodGet, "http://pod-a:8080/readyz", nil)
	recorder := httptest.NewRecorder()
	runtime.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d", recorder.Code)
	}

	backend.readyErr = nil
	request = httptest.NewRequest(http.MethodGet, "http://pod-a:8080/readyz", nil)
	request.Header.Set("Authorization", "Bearer private-admin")
	recorder = httptest.NewRecorder()
	runtime.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent {
		t.Fatalf("ready status = %d", recorder.Code)
	}

	backend.readyErr = errors.New("not ready")
	request = httptest.NewRequest(http.MethodGet, "http://pod-a:8080/readyz", nil)
	request.Header.Set("Authorization", "Bearer private-admin")
	recorder = httptest.NewRecorder()
	runtime.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("unready status = %d", recorder.Code)
	}
}
