//go:build !linux && !darwin

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "yeoul-ha-init is unsupported on this platform")
	os.Exit(1)
}
