// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"runtime"
	"slices"

	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/managedprefs"
)

const prefsDomain = managedprefs.Domain

// Swapped in tests.
var (
	prefsOS      = runtime.GOOS
	prefsRoot    = "/Library/Managed Preferences"
	prefsExtract = plutilExtract
	// prefsExtractJSON reads a key whose value is a plist array (managedListKeys), as a JSON array.
	prefsExtractJSON = plutilExtractJSON
	plutilPath       = "/usr/bin/plutil"
)

// managedListKeys are the preferences that hold an array of strings, which managedPref returns as a JSON array.
var managedListKeys = []string{"DriveRoot"}

// managedPref is the string MDM set for key in the profile's preference domain, or "" when this is not
// a Mac, no profile is installed or the key is unset or empty. A profile that cannot be read reads as unset
// here; managedPrefErr is the read that tells the two apart.
func managedPref(key string) string {
	v, _ := managedPrefErr(key)
	return v
}

// managedPrefErr is managedPref that also reports a profile that is there but cannot be read.
func managedPrefErr(key string) (string, error) {
	extract := prefsExtract
	if slices.Contains(managedListKeys, key) {
		extract = prefsExtractJSON
	}
	return managedprefs.Read(prefsOS, prefsRoot, prefsDomain, key, extract)
}

// newManagedOrgCommand prints the profile's OrgURL, nothing when it sets none, and fails on a profile it cannot
// read. The pkg's launcher (deploy/runner/macos/runnerd-managed-start.sh) asks it whether serve could start.
func newManagedOrgCommand() *cobra.Command {
	return &cobra.Command{Use: "managed-org", Short: "Print the organisation URL the managed profile sets", Args: cobra.NoArgs, Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			org, err := managedPrefErr("OrgURL")
			if err == nil && org != "" {
				fmt.Fprintln(cmd.OutOrStdout(), org)
			}
			return err
		}}
}

func plutilExtract(file, key string) (string, error) {
	return managedprefs.PlutilExtract(plutilPath, file, key)
}

func plutilExtractJSON(file, key string) (string, error) {
	return managedprefs.PlutilExtractJSON(plutilPath, file, key)
}
