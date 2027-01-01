//go:build (linux || darwin) && !s3

package rhiza

import (
	"bytes"
	"testing"
)

func TestManagedProfileRejectsDisabledS3(t *testing.T) {
	if _, err := decodeManagedProfile(bytes.NewBufferString(managedGuardedProfileJSON())); err == nil {
		t.Fatal("S3 profile accepted without S3 support")
	}
}
