// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// MaxProviderInferencePaths bounds inference_paths.
const MaxProviderInferencePaths = 16

// ProviderInferencePath is one declared model route: Path on base_url's host, where a segment written {name}
// matches any one segment, and Shape, the usage dialect its answers are in.
type ProviderInferencePath struct {
	Path  string `json:"path"`
	Shape string `json:"shape"`
}

// InferencePathShapes are the dialects a path may declare: the vendors' own usage objects the meter reads.
// They equal the modelusage.Shape strings (a test pins that; types must not import modelusage).
var InferencePathShapes = []string{"anthropic_messages", "openai_chat", "openai_responses", "ollama"}

// InferencePathPlaceholder reports whether seg is written as a placeholder: any segment with a brace in it.
// Only a whole {name} is valid (ProviderInferencePathRefusal); the proxy matches a valid one against any one
// segment.
func InferencePathPlaceholder(seg string) bool { return strings.ContainsAny(seg, "{}") }

// validInferencePathName reports whether seg is a whole {name}: a-z and _, 1 to 32 bytes.
func validInferencePathName(seg string) bool {
	if len(seg) < 3 || len(seg) > 34 || seg[0] != '{' || seg[len(seg)-1] != '}' {
		return false
	}
	return !strings.ContainsFunc(seg[1:len(seg)-1], func(c rune) bool { return c != '_' && (c < 'a' || c > 'z') })
}

// ProviderInferencePathRefusal is why a provider's inference_paths cannot be stored, or nil. Each path is on
// base_url's host, so the provider needs one; it is a plain path (egress.PathPrefixRefusal) whose placeholder
// segments are whole {name}s and whose last segment is a literal, its shape is one of InferencePathShapes, at
// most MaxProviderInferencePaths are listed, and no two can match the same request path, so at most one
// declaration ever applies.
func ProviderInferencePathRefusal(p ModelProvider) error {
	if len(p.InferencePaths) == 0 {
		return nil
	}
	if p.BaseURL == "" {
		return fmt.Errorf("inference_paths needs base_url: each path is on its host")
	}
	if len(p.InferencePaths) > MaxProviderInferencePaths {
		return fmt.Errorf("inference_paths: %d paths, at most %d", len(p.InferencePaths), MaxProviderInferencePaths)
	}
	for i, ip := range p.InferencePaths {
		segs := strings.Split(ip.Path, "/")
		plain := make([]string, len(segs))
		for k, s := range segs {
			plain[k] = s
			if InferencePathPlaceholder(s) {
				plain[k] = "x"
			}
		}
		if why := egress.PathPrefixRefusal(strings.Join(plain, "/")); why != "" {
			return fmt.Errorf("inference_paths[%d] %q %s", i, ip.Path, why)
		}
		for _, s := range segs {
			if InferencePathPlaceholder(s) && !validInferencePathName(s) {
				return fmt.Errorf("inference_paths[%d] %q: a {name} segment must be the whole segment, name of a-z and _ (1-32)", i, ip.Path)
			}
		}
		if InferencePathPlaceholder(segs[len(segs)-1]) {
			return fmt.Errorf("inference_paths[%d] %q: the last segment must be a literal, not {name}", i, ip.Path)
		}
		if !slices.Contains(InferencePathShapes, ip.Shape) {
			return fmt.Errorf("inference_paths[%d] shape %q is not one of %s", i, ip.Shape, strings.Join(InferencePathShapes, ", "))
		}
	}
	for i, ip := range p.InferencePaths {
		for j, o := range p.InferencePaths[:i] {
			if inferencePathsOverlap(o.Path, ip.Path) {
				return fmt.Errorf("inference_paths[%d] %q matches the same paths as inference_paths[%d] %q", i, ip.Path, j, o.Path)
			}
		}
	}
	return nil
}

// inferencePathsOverlap reports whether two declared paths can match one request path: the same segment count,
// and every segment pair equal or with a placeholder on either side.
func inferencePathsOverlap(a, b string) bool {
	as, bs := strings.Split(a, "/"), strings.Split(b, "/")
	if len(as) != len(bs) {
		return false
	}
	for k := range as {
		if as[k] != bs[k] && !InferencePathPlaceholder(as[k]) && !InferencePathPlaceholder(bs[k]) {
			return false
		}
	}
	return true
}
