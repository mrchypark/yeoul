//go:build !linux && !darwin

package rhiza

import "context"

func OpenManaged(context.Context, ManagedConfig) (Backend, error) { return nil, ErrUnsupported }
