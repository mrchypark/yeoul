package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	rhizastore "github.com/mrchypark/yeoul/internal/storage/rhiza"
	"github.com/mrchypark/yeoul/pkg/httpapi"
	"github.com/mrchypark/yeoul/pkg/yeoul"
)

type managedBackend interface {
	Ready(context.Context) error
	Close() error
}

type managedOpeners struct {
	readProfile func() (rhizastore.ManagedProfile, error)
	openBackend func(context.Context) (rhizastore.Backend, error)
	openEngine  func(context.Context, rhizastore.Backend) (yeoul.Engine, error)
	listen      func(string, string) (net.Listener, error)
}

func defaultManagedOpeners() managedOpeners {
	return managedOpeners{
		readProfile: rhizastore.ReadManagedProfile,
		openBackend: rhizastore.OpenManaged,
		openEngine:  yeoul.OpenManaged,
		listen:      net.Listen,
	}
}

func runManaged(ctx context.Context, opts options) error {
	return runManagedWith(ctx, opts, defaultManagedOpeners())
}

func runManagedWith(ctx context.Context, opts options, openers managedOpeners) error {
	profile, err := openers.readProfile()
	if err != nil {
		return fmt.Errorf("read managed Rhiza profile: %w", err)
	}
	token := os.Getenv("YEOUL_HTTP_TOKEN")
	if token != "" && profile.Guarded {
		if strings.TrimSpace(token) != token || httpapi.TokensEqual(token, profile.AdminToken) {
			return errors.New("YEOUL_HTTP_TOKEN in guarded mode must be trimmed and distinct from Storage.admin_token")
		}
	}
	backend, err := openers.openBackend(ctx)
	if err != nil {
		return fmt.Errorf("open managed Rhiza runtime: %w", err)
	}
	if backend == nil {
		return errors.New("open managed Rhiza runtime: backend unavailable")
	}
	engine, err := openers.openEngine(ctx, backend)
	if err != nil {
		return errors.Join(fmt.Errorf("open managed Yeoul engine: %w", err), backend.Close())
	}

	runtime := newManagedRuntime(backend, token, engine, managedListenPort(opts.listen))
	runtime.guarded = profile.Guarded
	if err := runtime.activate(); err != nil {
		return errors.Join(err, runtime.close())
	}
	apiListener, err := openers.listen("tcp", opts.listen)
	if err != nil {
		return errors.Join(fmt.Errorf("listen: %w", err), runtime.close())
	}
	healthListener, err := openers.listen("tcp", opts.healthListen)
	if err != nil {
		return errors.Join(fmt.Errorf("listen health: %w", err), apiListener.Close(), runtime.close())
	}
	return serveManaged(ctx, runtime, apiListener, healthListener)
}

func managedListenPort(address string) string {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return ""
	}
	return port
}

type managedRuntime struct {
	backend    managedBackend
	token      string
	engine     yeoul.Engine
	newHandler func(yeoul.Engine) http.Handler
	guarded    bool

	mu          sync.RWMutex
	active      bool
	stopping    bool
	handler     http.Handler
	guardHealth http.Handler

	closeOnce sync.Once
	closeErr  error
}

func newManagedRuntime(backend managedBackend, token string, engine yeoul.Engine, listenPort string) *managedRuntime {
	r := &managedRuntime{
		backend: backend,
		token:   token,
		engine:  engine,
	}
	r.newHandler = func(engine yeoul.Engine) http.Handler {
		cfg := httpapi.Config{
			BearerToken: token,
			RequireAuth: token != "",
			ListenPort:  listenPort,
			ReadyCheck:  backend.Ready,
		}
		if watcher, ok := backend.(interface {
			WatchTip() (<-chan uint64, func(), error)
		}); ok {
			cfg.WatchTip = watcher.WatchTip
		}
		return httpapi.NewHandler(engine, cfg)
	}
	return r
}

func (r *managedRuntime) activate() error {
	if r == nil || r.backend == nil || r.engine == nil || r.newHandler == nil {
		return errors.New("managed engine unavailable")
	}
	handler := r.newHandler(r.engine)
	if handler == nil {
		return errors.New("managed HTTP handler unavailable")
	}
	var guardHealth http.Handler
	if guard, ok := r.backend.(interface {
		WithGuardProbe(http.Handler) http.Handler
	}); ok {
		handler = guard.WithGuardProbe(handler)
		if r.guarded {
			guardHealth = guard.WithGuardProbe(http.HandlerFunc(writeHealthNotFound))
		}
	} else if r.guarded {
		return errors.New("managed guard probe unavailable")
	}
	r.mu.Lock()
	r.handler = handler
	r.guardHealth = guardHealth
	r.active = true
	r.stopping = false
	r.mu.Unlock()
	return nil
}

func (r *managedRuntime) markStopping() {
	r.mu.Lock()
	r.stopping = true
	r.mu.Unlock()
}

func (r *managedRuntime) ready(ctx context.Context) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	ready := r.active && !r.stopping && r.engine != nil
	backend := r.backend
	r.mu.RUnlock()
	return ready && backend != nil && backend.Ready(ctx) == nil
}

func (r *managedRuntime) close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.active = false
		r.stopping = true
		r.handler = nil
		r.guardHealth = nil
		engine := r.engine
		r.engine = nil
		r.mu.Unlock()

		var errs []error
		if engine != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			errs = append(errs, engine.Close(closeCtx))
			cancel()
		}
		if r.backend != nil {
			errs = append(errs, r.backend.Close())
		}
		r.closeErr = errors.Join(errs...)
	})
	return r.closeErr
}

// ServeHTTP serves the authenticated API and its authenticated readiness
// endpoint. The unauthenticated health listener uses ServeHealthHTTP instead.
func (r *managedRuntime) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if r.guarded && req.URL.Path == "/health/ready" {
		r.serveHealthReady(w, req)
		return
	}
	if req.URL.Path == "/readyz" {
		r.serveAPIReady(w, req)
		return
	}
	r.mu.RLock()
	active := r.active
	stopping := r.stopping
	handler := r.handler
	r.mu.RUnlock()
	if !active || stopping || handler == nil {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "managed engine unavailable", http.StatusServiceUnavailable)
		return
	}
	handler.ServeHTTP(w, req)
}

func (r *managedRuntime) serveAPIReady(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.token != "" && !httpapi.VerifyBearerToken(req, r.token) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !r.ready(req.Context()) {
		http.Error(w, "storage not ready", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ServeHealthHTTP is the kubelet probe surface. It exposes no response body,
// error detail, or application data and requires no authentication. When
// guarded recovery is active, it also serves the authenticated /recovery/probe
// endpoint required by the operator.
func (r *managedRuntime) ServeHealthHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path == "/readyz" {
		r.serveHealthReady(w, req)
		return
	}
	if r.guarded && req.URL.Path == "/recovery/probe" {
		r.mu.RLock()
		active := r.active
		stopping := r.stopping
		guardHealth := r.guardHealth
		r.mu.RUnlock()
		if !active || stopping || guardHealth == nil {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		guardHealth.ServeHTTP(w, req)
		return
	}
	writeHealthNotFound(w, req)
}

func writeHealthNotFound(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusNotFound)
}

func (r *managedRuntime) serveHealthReady(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !r.ready(req.Context()) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var gracefulDrainDelay = 5 * time.Second

type managedServeOutcome struct {
	name string
	err  error
}

func serveManaged(ctx context.Context, runtime *managedRuntime, apiListener, healthListener net.Listener) error {
	apiServer := newHTTPServer(runtime, apiListener.Addr().String())
	healthServer := newHTTPServer(http.HandlerFunc(runtime.ServeHealthHTTP), healthListener.Addr().String())
	outcomes := make(chan managedServeOutcome, 2)
	go func() {
		outcomes <- managedServeOutcome{name: "HTTP", err: apiServer.Serve(apiListener)}
	}()
	go func() {
		outcomes <- managedServeOutcome{name: "health HTTP", err: healthServer.Serve(healthListener)}
	}()

	completed := 0
	var serveErr error
	takeOutcome := func(outcome managedServeOutcome) {
		completed++
		if outcome.err != nil && !errors.Is(outcome.err, http.ErrServerClosed) {
			serveErr = errors.Join(serveErr, fmt.Errorf("serve %s: %w", outcome.name, outcome.err))
		}
	}

	select {
	case outcome := <-outcomes:
		takeOutcome(outcome)
		runtime.markStopping()
	case <-ctx.Done():
		runtime.markStopping()
		if gracefulDrainDelay > 0 {
			timer := time.NewTimer(gracefulDrainDelay)
			select {
			case outcome := <-outcomes:
				takeOutcome(outcome)
			case <-timer.C:
			}
			timer.Stop()
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	shutdownErrs := make(chan error, 2)
	var shutdownWG sync.WaitGroup
	for _, item := range []struct {
		name   string
		server *http.Server
	}{{"HTTP", apiServer}, {"health HTTP", healthServer}} {
		shutdownWG.Add(1)
		go func(name string, server *http.Server) {
			defer shutdownWG.Done()
			if err := server.Shutdown(shutdownCtx); err != nil {
				_ = server.Close()
				shutdownErrs <- fmt.Errorf("shutdown %s: %w", name, err)
			}
		}(item.name, item.server)
	}
	shutdownWG.Wait()
	close(shutdownErrs)
	var shutdownErr error
	for err := range shutdownErrs {
		shutdownErr = errors.Join(shutdownErr, err)
	}

	if completed < 2 {
		drainTimer := time.NewTimer(2 * time.Second)
		defer drainTimer.Stop()
		for completed < 2 {
			select {
			case outcome := <-outcomes:
				takeOutcome(outcome)
			case <-drainTimer.C:
				shutdownErr = errors.Join(shutdownErr, errors.New("HTTP servers did not stop"))
				completed = 2
			}
		}
	}
	return errors.Join(serveErr, shutdownErr, runtime.close())
}
