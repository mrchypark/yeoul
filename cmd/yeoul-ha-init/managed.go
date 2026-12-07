//go:build linux || darwin

package main

import (
	"context"

	rhizastore "github.com/mrchypark/yeoul/internal/storage/rhiza"
	"github.com/mrchypark/yeoul/pkg/yeoul"
)

func openManagedBackend(ctx context.Context, paths managedPaths) (backendCloser, engineOpener, error) {
	backend, err := rhizastore.OpenManaged(ctx, rhizastore.ManagedConfig{
		ProfilePath:   paths.ProfilePath,
		IdentityPath:  paths.IdentityPath,
		BootstrapPath: paths.BootstrapPath,
		RepairPath:    paths.RepairPath,
	})
	if err != nil {
		return nil, nil, err
	}
	openEngine := func(ctx context.Context) (yeoul.Engine, error) {
		return yeoul.OpenManaged(ctx, backend)
	}
	return backend, openEngine, nil
}
