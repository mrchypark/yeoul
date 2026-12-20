//go:build !linux && !darwin

package rhiza

import "context"

func OpenManaged(context.Context) (Backend, error) { return nil, ErrUnsupported }

func ReadManagedProfile() (ManagedProfile, error) { return ManagedProfile{}, ErrUnsupported }
