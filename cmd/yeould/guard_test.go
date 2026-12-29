//go:build linux || darwin

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mrchypark/rhiza/pkg/managedruntime"
	"github.com/mrchypark/rhiza/pkg/managedsql"
	"github.com/mrchypark/rhiza/pkg/network"
	rhizastore "github.com/mrchypark/yeoul/internal/storage/rhiza"
)

type guardBackend struct{ testManagedBackend }

func (*guardBackend) WithGuardProbe(next http.Handler) http.Handler {
	return managedruntime.GuardProbeHandler(next, func(_ context.Context, auth, nonce string) (network.RecoveryProbe, error) {
		if auth != "Bearer operator" || nonce != strings.Repeat("a", 64) {
			return network.RecoveryProbe{}, managedsql.ErrGuardProbeForbidden
		}
		return network.RecoveryProbe{}, nil
	})
}

func TestGuardedManagedRuntime(t *testing.T) {
	for _, token := range []string{"operator", " operator "} {
		t.Setenv("YEOUL_HTTP_TOKEN", token)
		err := runManagedWith(context.Background(), options{}, managedOpeners{
			readProfile: func() (rhizastore.ManagedProfile, error) {
				return rhizastore.ManagedProfile{AdminToken: "operator", Guarded: true}, nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "distinct") {
			t.Fatalf("expected client credential rejection for %q: %v", token, err)
		}
	}
	t.Setenv("YEOUL_HTTP_TOKEN", "")
	err := runManagedWith(context.Background(), options{}, managedOpeners{
		readProfile: func() (rhizastore.ManagedProfile, error) {
			return rhizastore.ManagedProfile{AdminToken: "operator", Guarded: true}, nil
		},
		openBackend: func(context.Context) (rhizastore.Backend, error) {
			return nil, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "backend unavailable") {
		t.Fatalf("expected empty YEOUL_HTTP_TOKEN to proceed past auth check: %v", err)
	}
	r := newManagedRuntime(&guardBackend{}, "client", &testManagedEngine{}, "8080")
	r.guarded = true
	if err := r.activate(); err != nil {
		t.Fatal(err)
	}
	defer r.close()
	probe := "/recovery/probe?nonce=" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		path, token string
		status      int
	}{
		{probe, "operator", 200}, {probe, "client", 403}, {probe, "", 403},
		{probe + "&extra=1", "operator", 403}, {"/readyz", "client", 204},
		{"/readyz", "operator", 401}, {"/health/ready", "", 204},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%s: got %d, want %d", tc.path, w.Code, tc.status)
		}
	}

	unauth := newManagedRuntime(&guardBackend{}, "", &testManagedEngine{}, "8080")
	unauth.guarded = true
	if err := unauth.activate(); err != nil {
		t.Fatal(err)
	}
	defer unauth.close()
	for _, tc := range []struct {
		path, token string
		status      int
	}{
		{probe, "operator", 200}, {probe, "", 403}, {"/readyz", "", 204}, {"/health/ready", "", 204},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		unauth.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("unauth %s: got %d, want %d", tc.path, w.Code, tc.status)
		}
	}

	// Unguarded managed clusters (for example planned NoPVC blue-green
	// rollouts with automaticRecovery: "OFF" and no guard profile fields)
	// must still serve /recovery/probe so operator cutover readiness checks
	// do not receive 404.
	unguarded := newManagedRuntime(&guardBackend{}, "client", &testManagedEngine{}, "8080")
	if err := unguarded.activate(); err != nil {
		t.Fatal(err)
	}
	defer unguarded.close()
	for _, tc := range []struct {
		path, token string
		status      int
	}{
		{probe, "operator", 200}, {probe, "client", 403}, {probe, "", 403},
		{"/readyz", "client", 204}, {"/readyz", "operator", 401},
		{"/health/ready", "", 401}, {"/health/ready", "client", 404},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		unguarded.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("unguarded %s: got %d, want %d", tc.path, w.Code, tc.status)
		}
	}
}

func TestGuardedManagedRuntimeHealthListenerProbe(t *testing.T) {
	probe := "/recovery/probe?nonce=" + strings.Repeat("a", 64)
	r := newManagedRuntime(&guardBackend{}, "client", &testManagedEngine{}, "8080")
	r.guarded = true
	if err := r.activate(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, token string
		status            int
	}{
		{"readyz", "/readyz", "", http.StatusNoContent},
		{"probe valid", probe, "operator", http.StatusOK},
		{"probe missing auth", probe, "", http.StatusForbidden},
		{"probe client token", probe, "client", http.StatusForbidden},
		{"probe bad nonce", "/recovery/probe?nonce=" + strings.Repeat("b", 64), "operator", http.StatusForbidden},
		{"non-canonical recovery path", "/recovery/other", "operator", http.StatusNotFound},
		{"api path on health listener", "/v1/facts", "client", http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		r.ServeHealthHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("%s (%s): got %d, want %d", tc.name, tc.path, w.Code, tc.status)
		}
	}

	r.markStopping()
	req := httptest.NewRequest(http.MethodGet, probe, nil)
	req.Header.Set("Authorization", "Bearer operator")
	w := httptest.NewRecorder()
	r.ServeHealthHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("stopping probe: got %d, want %d", w.Code, http.StatusServiceUnavailable)
	}

	if err := r.close(); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, probe, nil)
	req.Header.Set("Authorization", "Bearer operator")
	w = httptest.NewRecorder()
	r.ServeHealthHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("closed probe: got %d, want %d", w.Code, http.StatusServiceUnavailable)
	}

	unguarded := newManagedRuntime(&guardBackend{}, "client", &testManagedEngine{}, "8080")
	if err := unguarded.activate(); err != nil {
		t.Fatal(err)
	}
	defer unguarded.close()
	req = httptest.NewRequest(http.MethodGet, probe, nil)
	req.Header.Set("Authorization", "Bearer operator")
	w = httptest.NewRecorder()
	unguarded.ServeHealthHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("unguarded probe: got %d, want %d", w.Code, http.StatusNotFound)
	}
}
