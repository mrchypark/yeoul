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
}
