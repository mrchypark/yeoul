//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mrchypark/rhiza/pkg/managedbootstrap"
	"github.com/mrchypark/rhiza/pkg/operator"
)

const listenPort = "8080"

type managedPaths struct {
	ProfilePath   string
	IdentityPath  string
	BootstrapPath string
	RepairPath    string
}

type serveOptions struct {
	managedPaths
	listen string
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("expected serve-managed-sql or check-ready command")
	}
	switch args[0] {
	case "serve-managed-sql":
		return runServe(ctx, args[1:])
	case "check-ready":
		return runCheckReady(ctx, args[1:])
	default:
		return errors.New("expected serve-managed-sql or check-ready command")
	}
}

func runServe(ctx context.Context, args []string) error {
	options, err := parseServeOptions(args)
	if err != nil {
		return err
	}
	profile, err := readProfile(options.ProfilePath)
	if err != nil {
		return err
	}
	token := profile.Storage.AdminToken
	if token == "" {
		return errors.New("managed profile admin token is required")
	}
	backend, openEngine, err := openManagedBackend(ctx, options.managedPaths)
	if err != nil {
		return fmt.Errorf("open managed backend: %w", err)
	}

	runtime := newManagedRuntime(backend, token, openEngine)
	serveErr := serveManaged(ctx, options.listen, runtime)
	return finishManagedServe(serveErr, backend)
}

func finishManagedServe(serveErr error, backend backendCloser) error {
	return errors.Join(serveErr, backend.Close())
}

func parseServeOptions(args []string) (serveOptions, error) {
	var options serveOptions
	flags := flag.NewFlagSet("serve-managed-sql", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&options.ProfilePath, "runtime-profile", operator.V1Alpha2ManagedRuntimeProfilePath, "")
	flags.StringVar(&options.IdentityPath, "identity-file", operator.V1Alpha2BootstrapIdentityPath, "")
	flags.StringVar(&options.BootstrapPath, "handoff-file", operator.V1Alpha2BootstrapHandoffPath, "")
	flags.StringVar(&options.RepairPath, "repair-handoff-file", managedbootstrap.RepairHandoffPath, "")
	flags.StringVar(&options.listen, "listen", "0.0.0.0:8080", "")
	if err := flags.Parse(args); err != nil {
		return options, errors.New("invalid serve-managed-sql arguments")
	}
	if flags.NArg() != 0 {
		return options, errors.New("invalid serve-managed-sql arguments")
	}
	host, port, err := net.SplitHostPort(options.listen)
	if err != nil || net.ParseIP(host) == nil || port != listenPort {
		return options, errors.New("invalid managed listen address")
	}
	if options.ProfilePath == "" || options.IdentityPath == "" || options.BootstrapPath == "" {
		return options, errors.New("managed profile and bootstrap paths are required")
	}
	return options, nil
}

func runCheckReady(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("check-ready", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	profilePath := flags.String("runtime-profile", operator.V1Alpha2ManagedRuntimeProfilePath, "")
	endpoint := flags.String("listen", "http://127.0.0.1:8080/readyz", "")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return errors.New("invalid check-ready arguments")
	}
	profile, err := readProfile(*profilePath)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout: 2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return checkReady(ctx, client, *endpoint, profile.Storage.AdminToken)
}

func readProfile(path string) (operator.V1Alpha2RuntimeProfile, error) {
	if path == "" {
		return operator.V1Alpha2RuntimeProfile{}, errors.New("managed profile path is required")
	}
	file, err := os.Open(path)
	if err != nil {
		return operator.V1Alpha2RuntimeProfile{}, errors.New("managed profile unavailable")
	}
	profile, decodeErr := operator.DecodeV1Alpha2RuntimeProfile(file)
	return profile, errors.Join(decodeErr, file.Close())
}

func checkReady(ctx context.Context, client *http.Client, endpoint, token string) error {
	if token == "" {
		return errors.New("managed profile admin token is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return errors.New("invalid readiness endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("managed host not ready")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return errors.New("managed host not ready")
	}
	return nil
}
