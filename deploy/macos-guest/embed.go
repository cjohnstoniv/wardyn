// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package macosguest carries the macOS guest's shipped pins inside wardyn-macvm, so the
// helper checks the very files that sit beside it in this directory. The control plane and the docker
// runner compile them in too: the boot-host list sets the denied domains of every macOS VM run and the
// requests its idle-activity count ignores, the system-service list tags refused egress rows, and the
// prep allowlist feeds the prep proxy.
package macosguest

import (
	_ "embed"
	"encoding/json"
	"slices"
	"sync"
)

// ToolingJSON is tooling.json: the harness CLI pins stage 2 installs.
//
//go:embed tooling.json
var ToolingJSON []byte

// PrepAllowlistJSON is prep-allowlist.json: the hosts the stage-2 prep proxy allows.
// It goes to prepproxy.Config.
//
//go:embed prep-allowlist.json
var PrepAllowlistJSON []byte

// BootHostsJSON is boot-hosts.json: the hosts a macOS guest calls in the background at boot. A run on a
// macOS VM denies them quietly, with no approval raised, unless its policy allows one. It is a deny
// list only: nothing on it is ever allowed.
//
//go:embed boot-hosts.json
var BootHostsJSON []byte

// BootHosts is BootHostsJSON's host list, read once. A list that cannot be read is no hosts and the error.
var BootHosts = sync.OnceValues(func() ([]string, error) {
	var doc struct {
		Hosts []string `json:"hosts"`
	}
	if err := json.Unmarshal(BootHostsJSON, &doc); err != nil {
		return nil, err
	}
	return doc.Hosts, nil
})

// SystemServiceHostsJSON is system-service-hosts.json: more of Apple's background service hosts, with one
// narrow `*.` entry. It only tags: a macOS VM run's refusals of these hosts carry dest_category
// apple_system_service. It allows and denies nothing, and the run's deny and idle-activity lists do not read it.
//
//go:embed system-service-hosts.json
var SystemServiceHostsJSON []byte

// SystemServiceHosts is the hosts a macOS VM run's refusals are tagged apple_system_service for, read once:
// BootHosts' hosts followed by SystemServiceHostsJSON's. A file of either that cannot be read is the error and
// no hosts.
var SystemServiceHosts = sync.OnceValues(func() ([]string, error) {
	boot, err := BootHosts()
	if err != nil {
		return nil, err
	}
	var doc struct {
		Hosts []string `json:"hosts"`
	}
	if err := json.Unmarshal(SystemServiceHostsJSON, &doc); err != nil {
		return nil, err
	}
	return append(slices.Clone(boot), doc.Hosts...), nil
})
