// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package main is a trivial Go program used as the github-push workspace.
// The agent adds GREETING.md, commits, and pushes through the git broker, then
// attempts a PR. The PR always fails: the broker manages api.github.com, so a
// brokered run's egress denies it, even with a write-scoped grant. With the
// stock read-only demo grant the push fails too (see TASK.md).
package main

import "fmt"

func main() {
	fmt.Println("hello from wardyn github-push demo")
}
