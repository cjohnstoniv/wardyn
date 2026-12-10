// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/setup"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// llmPathExists is LLMReady: at least one enabled model provider serves an
// agent. A deployment fact, never a person's.
func llmPathExists(sc types.SiteConfig) bool {
	return slices.ContainsFunc(modelProviderRows(sc), func(p types.ModelProvider) bool {
		return !p.Disabled && len(p.Harnesses) > 0
	})
}

// setupProviders detects the resident coding-agent CLIs on the wardynd host.
func (s *Server) setupProviders() []SetupProvider {
	provs := setup.DetectCLIProviders()
	providers := make([]SetupProvider, 0, len(provs))
	for _, p := range provs {
		providers = append(providers, SetupProvider{Tool: p.Tool, Installed: p.Installed})
	}
	return providers
}
