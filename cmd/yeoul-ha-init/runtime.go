//go:build linux || darwin

package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mrchypark/yeoul/pkg/httpapi"
	"github.com/mrchypark/yeoul/pkg/yeoul"
)

type backendCloser interface {
	Ready(context.Context) error
	Close() error
}

type engineOpener func(context.Context) (yeoul.Engine, error)

type managedRuntime struct {
	backend    backendCloser
	token      string
	openEngine engineOpener
	newHandler func(yeoul.Engine) http.Handler

	mu       sync.RWMutex
	active   bool
	stopping bool
	engine   yeoul.Engine
	handler  http.Handler
}

func newManagedRuntime(backend backendCloser, token string, openEngine engineOpener) *managedRuntime {
	return &managedRuntime{
		backend:    backend,
		token:      token,
		openEngine: openEngine,
		newHandler: func(engine yeoul.Engine) http.Handler {
			return httpapi.NewHandler(engine, httpapi.Config{BearerToken: token, RequireAuth: true, ListenPort: listenPort})
		},
	}
}

func (r *managedRuntime) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path == "/readyz" {
		r.serveReady(w, req)
		return
	}

	r.mu.RLock()
	active := r.active
	handler := r.handler
	r.mu.RUnlock()
	if !active || handler == nil {
		http.Error(w, "managed engine unavailable", http.StatusServiceUnavailable)
		return
	}
	handler.ServeHTTP(w, req)
}

type engineHealth interface {
	Healthy() error
}

func (r *managedRuntime) serveReady(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet || !bearerAuthorized(req, r.token) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	r.mu.RLock()
	active := r.active
	stopping := r.stopping
	eng := r.engine
	r.mu.RUnlock()
	if !active || stopping || r.backend == nil || r.backend.Ready(req.Context()) != nil {
		http.Error(w, "storage not ready", http.StatusServiceUnavailable)
		return
	}
	if hc, ok := eng.(engineHealth); ok && hc.Healthy() != nil {
		http.Error(w, "engine poisoned", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func bearerAuthorized(req *http.Request, token string) bool {
	if token == "" {
		return false
	}
	parts := strings.SplitN(req.Header.Get("Authorization"), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return false
	}
	provided := strings.TrimLeft(parts[1], " ")
	providedHash := sha256.Sum256([]byte(provided))
	tokenHash := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(providedHash[:], tokenHash[:]) == 1
}

// startUntilReady keeps the process alive while a replacement Pod catches up
// as a learner and is admitted to the Rhiza quorum, then opens yeoul.Engine.
func (r *managedRuntime) startUntilReady(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.backend == nil || r.backend.Ready(ctx) == nil {
			engine, err := r.openEngine(ctx)
			if err == nil {
				if ctx.Err() != nil {
					return errors.Join(ctx.Err(), engine.Close(context.Background()))
				}
				r.mu.Lock()
				r.engine = engine
				r.handler = r.newHandler(engine)
				r.active = true
				r.mu.Unlock()
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (r *managedRuntime) markStopping() {
	r.mu.Lock()
	r.stopping = true
	r.mu.Unlock()
}

func (r *managedRuntime) stop() {
	r.mu.Lock()
	r.active = false
	r.stopping = true
	r.handler = nil
	engine := r.engine
	r.engine = nil
	r.mu.Unlock()
	if engine == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = engine.Close(closeCtx)
}

var gracefulDrainDelay = 5 * time.Second

func serveManaged(ctx context.Context, listen string, runtime *managedRuntime) error {
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	server := &http.Server{
		Handler:           runtime,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	serveResult := make(chan error, 1)
	go func() { serveResult <- server.Serve(listener) }()

	startCtx, cancelStart := context.WithCancel(ctx)
	startDone := make(chan struct{})
	go func() {
		defer close(startDone)
		_ = runtime.startUntilReady(startCtx)
	}()
	defer func() {
		cancelStart()
		<-startDone
		runtime.stop()
	}()

	var resultErr error
	serveDone := false
	select {
	case serveErr := <-serveResult:
		serveDone = true
		if !errors.Is(serveErr, http.ErrServerClosed) {
			resultErr = fmt.Errorf("serve HTTP: %w", serveErr)
		}
	case <-ctx.Done():
		runtime.markStopping()
		if gracefulDrainDelay > 0 {
			timer := time.NewTimer(gracefulDrainDelay)
			<-timer.C
		}
	}

	cancelStart()
	<-startDone
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	shutdownErr := server.Shutdown(shutdownCtx)
	cancelShutdown()
	if shutdownErr != nil {
		_ = server.Close()
		resultErr = errors.Join(resultErr, fmt.Errorf("shutdown HTTP: %w", shutdownErr))
	}
	if !serveDone {
		select {
		case serveErr := <-serveResult:
			if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				resultErr = errors.Join(resultErr, fmt.Errorf("serve HTTP: %w", serveErr))
			}
		case <-time.After(10 * time.Second):
			resultErr = errors.Join(resultErr, errors.New("HTTP server did not stop"))
		}
	}
	return resultErr
}
