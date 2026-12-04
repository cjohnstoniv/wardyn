// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command wardyn-enforce is kernel.enforce's verifier in a run's agent pod (internal/enforcegate). It ships in the
// wardyn-proxy image.
package main

import (
	"os"

	"github.com/cjohnstoniv/wardyn/internal/enforcegate"
)

func main() { os.Exit(enforcegate.Main(os.Args[1:], os.Stderr)) }
