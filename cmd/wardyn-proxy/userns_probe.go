// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// usernsProbeFlag is the k8s substrate's user-namespace probe (internal/runner/k8s userns.go): a throwaway pod asks
// for hostUsers: false and runs this binary with the directories it mounted. The binary answers only what the pod can
// see from inside, so a node whose runtime, kernel or volume type cannot do user namespaces reads as a failure.
var usernsProbeFlag = flag.String("userns-probe", "", "internal: exit 0 only inside a user namespace whose volumes are usable; a comma-separated list of directories, each \"ro:\"-prefixed when it is read-only (k8s substrate only)")

// exitIfUserNSProbe runs the probe the flag names, if any, and exits with its code.
func exitIfUserNSProbe() {
	if *usernsProbeFlag == "" {
		return
	}
	os.Exit(runUserNSProbe(*usernsProbeFlag, "/proc/self/uid_map", "/proc/self/gid_map", os.Stderr))
}

// runUserNSProbe answers 0 when both id maps are a user namespace's and every directory works, else 1 with the
// reason on stderr, which the pod's termination message carries to the substrate.
func runUserNSProbe(dirs, uidMap, gidMap string, stderr io.Writer) int {
	for _, p := range []string{uidMap, gidMap} {
		if err := checkIDMap(p); err != nil {
			fmt.Fprintln(stderr, "userns-probe:", err)
			return 1
		}
	}
	for _, d := range strings.Split(dirs, ",") {
		if d = strings.TrimSpace(d); d == "" {
			continue
		}
		if err := checkProbeDir(d); err != nil {
			fmt.Fprintln(stderr, "userns-probe:", err)
			return 1
		}
	}
	return 0
}

// checkIDMap refuses a map that gives id 0 the same id outside: the host's own namespace (0 0 4294967295), where
// hostUsers: false was dropped or not honoured. A map that does not map id 0 at all is refused too.
func checkIDMap(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 3 {
			continue
		}
		inside, e1 := strconv.ParseUint(fields[0], 10, 64)
		outside, e2 := strconv.ParseUint(fields[1], 10, 64)
		count, e3 := strconv.ParseUint(fields[2], 10, 64)
		if e1 != nil || e2 != nil || e3 != nil || inside > 0 || count == 0 {
			continue
		}
		if outside == 0 {
			return fmt.Errorf("%s maps id 0 to the host's id 0: the pod is not in a user namespace", path)
		}
		return nil
	}
	return fmt.Errorf("%s maps no id 0", path)
}

// checkProbeDir lists a read-only directory, and writes, syncs and removes a file in any other.
func checkProbeDir(spec string) error {
	dir, ro := strings.CutPrefix(spec, "ro:")
	if _, err := os.ReadDir(dir); err != nil {
		return fmt.Errorf("list %s: %w", dir, err)
	}
	if ro {
		return nil
	}
	f, err := os.CreateTemp(dir, ".userns-probe-*")
	if err != nil {
		return fmt.Errorf("write in %s: %w", dir, err)
	}
	name := f.Name()
	defer os.Remove(name)
	_, werr := f.WriteString("x")
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return fmt.Errorf("write in %s: %w", dir, err)
	}
	return nil
}
