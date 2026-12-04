// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Command qual-noshell-agent is the kernel.enforce qualification's agent in an image with no shell
// (scripts/kind-tetragon-enforce-qual.sh): "idle" is the main container's placeholder; with no argument it starts a
// descendant of its own and both wait, so the gate's loss must end a process tree it never started directly.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"time"
)

func main() {
	switch {
	case len(os.Args) > 1 && os.Args[1] == "idle":
	case len(os.Args) > 1 && os.Args[1] == "descendant":
		fmt.Println("descendant-started")
	default:
		child := exec.Command(os.Args[0], "descendant")
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			fmt.Println("descendant:", err)
			os.Exit(1)
		}
		fmt.Println("agent-started")
	}
	time.Sleep(time.Hour)
}
