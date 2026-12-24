// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"reflect"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// baselineAsserted reports whether sent asserts an egress baseline that stored does not hold: an egress
// block whose hosts differ, or a baseline mark on a suffix stored has not marked. A document silent
// about the baseline (no egress block, no marks), as a pre-0.9 file is, asserts nothing.
func baselineAsserted(sent, stored types.SiteConfig) bool {
	hosts := func(sc types.SiteConfig) []string {
		if sc.Egress == nil {
			return nil
		}
		return normalizedHosts(sc.Egress.BaselineHosts)
	}
	if sent.Egress != nil && !slices.Equal(hosts(sent), hosts(stored)) {
		return true
	}
	marked := map[string]bool{}
	for _, h := range stored.InternalHosts {
		if h.Baseline {
			marked[normalizedHost(h.HostSuffix)] = true
		}
	}
	for _, h := range sent.InternalHosts {
		if h.Baseline && !marked[normalizedHost(h.HostSuffix)] {
			return true
		}
	}
	return false
}

// recordingAsserted reports whether sent names a recording block that stored does not hold. An unset
// block reads as its zero value, as the server compares them; a document silent about it asserts nothing.
func recordingAsserted(sent, stored types.SiteConfig) bool {
	if sent.Recording == nil {
		return false
	}
	var have types.SiteRecording
	if stored.Recording != nil {
		have = *stored.Recording
	}
	return *sent.Recording != have
}

// assistantAsserted is recordingAsserted for the assistant block.
func assistantAsserted(sent, stored types.SiteConfig) bool {
	if sent.Assistant == nil {
		return false
	}
	var have types.AssistantSettings
	if stored.Assistant != nil {
		have = *stored.Assistant
	}
	return !reflect.DeepEqual(sent.Assistant.Normalized(), have.Normalized())
}

// normalizedHost lowercases a host name and drops a trailing dot. The server's normalizeHostName
// (internal/api/egress_baseline.go) lowercases and trims space but keeps a trailing dot, so this compares
// more loosely than the server writes.
func normalizedHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// normalizedHosts is the sorted, de-duplicated set of normalizedHost over list.
func normalizedHosts(list []string) []string {
	out := make([]string, len(list))
	for i, h := range list {
		out[i] = normalizedHost(h)
	}
	slices.Sort(out)
	return slices.Compact(out)
}
