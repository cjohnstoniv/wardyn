// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/modelusage"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A model provider can declare more model routes on its host (types.ProviderInferencePath): a gateway's own
// inference route, which no built-in parser reads. A POST to a declared route is metered in its declared
// shape, on every metered lane, ahead of the built-in parsers and the not-billed exclusions (usagePlan). The
// declaration changes only what is counted: no credential, route or check.

// inferencePattern is one declared route, split on "/": a nil-placeholder segment is a literal.
type inferencePattern struct {
	segs  []string
	hole  []bool // segs[i] is a {name}, matching any one non-empty segment
	shape modelusage.Shape
}

// inferenceRoutes is the compiled declarations, keyed by localModelKey (host and port); nil when none.
type inferenceRoutes map[string][]inferencePattern

// compileInferencePaths keys each provider's declarations by its address's host and port, the pair the
// brokered route dials. An entry that does not parse is dropped (Config.validateInferencePaths refuses it).
func compileInferencePaths(in map[string][]types.ProviderInferencePath) inferenceRoutes {
	if len(in) == 0 {
		return nil
	}
	out := make(inferenceRoutes, len(in))
	for raw, paths := range in {
		key, _, ok := localModelURLKey(raw)
		if !ok {
			continue
		}
		for _, ip := range paths {
			pat := inferencePattern{segs: strings.Split(strings.TrimPrefix(ip.Path, "/"), "/"), shape: modelusage.Shape(ip.Shape)}
			pat.hole = make([]bool, len(pat.segs))
			for i, s := range pat.segs {
				pat.hole[i] = types.InferencePathPlaceholder(s)
			}
			out[key] = append(out[key], pat)
		}
	}
	return out
}

// validateInferencePaths refuses an entry whose key is not an http(s) URL with a host, and one whose paths
// break the rules the control plane holds them to on write (types.ProviderInferencePathRefusal), an empty list
// included: the control plane sends no entry for a provider that declares none.
func (c *Config) validateInferencePaths() error {
	for raw, paths := range c.InferencePaths {
		u, err := url.Parse(raw)
		ref := localModelRef(raw)
		switch {
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "":
			return fmt.Errorf("config: inference_paths[%s]: want an http:// or https:// address", ref)
		case len(paths) == 0:
			return fmt.Errorf("config: inference_paths[%s]: must list at least one path", ref)
		}
		if err := types.ProviderInferencePathRefusal(types.ModelProvider{BaseURL: "https://stub", InferencePaths: paths}); err != nil {
			return fmt.Errorf("config: inference_paths[%s]: %w", ref, err)
		}
	}
	return nil
}

// match is the shape of the declared route that path, the full upstream path forwarded to host:port, matches,
// or false. One trailing "/" is ignored; a literal is compared byte-exact; a {name} matches one non-empty
// segment. A path with an empty or dot segment matches nothing, since the gateway may read it as another path.
// At most one declaration can match (ProviderInferencePathRefusal), so the first is the one.
func (r inferenceRoutes) match(host string, port int, path string) (modelusage.Shape, bool) {
	pats := r[localModelKey(host, port)]
	if len(pats) == 0 || !strings.HasPrefix(path, "/") {
		return "", false
	}
	segs := strings.Split(strings.TrimSuffix(path[1:], "/"), "/")
	for _, s := range segs {
		if s == "" || s == "." || s == ".." {
			return "", false
		}
	}
	for _, pat := range pats {
		if len(pat.segs) != len(segs) {
			continue
		}
		hit := true
		for i, want := range pat.segs {
			if !pat.hole[i] && want != segs[i] {
				hit = false
				break
			}
		}
		if hit {
			return pat.shape, true
		}
	}
	return "", false
}
