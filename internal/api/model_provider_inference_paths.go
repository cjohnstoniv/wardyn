// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A provider with a base_url can list inference_paths: more model routes on its host, each with the usage
// dialect its answers are in, for the run proxy's meter (types.ProviderInferencePathRefusal holds the rules).
// They change what is counted and nothing else: no credential, route or check. So they are not part of the
// address rule (pathPrefixesAddress, providerAddressChanged), and editing them removes nobody's stored credential.

// normalizeProviderInferencePaths trims each path and its shape the way base_url is trimmed, one trailing
// slash included; none is nil, as absent.
func normalizeProviderInferencePaths(mp *types.ModelProvider) {
	for i := range mp.InferencePaths {
		ip := &mp.InferencePaths[i]
		ip.Path, ip.Shape = types.NormalizeProviderPathPrefix(ip.Path), strings.TrimSpace(ip.Shape)
	}
	if len(mp.InferencePaths) == 0 {
		mp.InferencePaths = nil
	}
}

// validateProviderInferencePaths refuses inference_paths that break a rule, with
// model_provider_inference_path_invalid and the field inference_paths.
func validateProviderInferencePaths(mp types.ModelProvider) error {
	if err := types.ProviderInferencePathRefusal(mp); err != nil {
		return providerReasonError{reason: reasonModelProviderInferencePathInvalid,
			err: atField("inference_paths", fmt.Errorf("model_providers: %q: %w", mp.ID, err))}
	}
	return nil
}

// addInferencePaths records a key lane's declared routes for the run's proxy, under the lane's address. A
// lane whose provider declares none adds nothing.
func (d *providerDispatch) addInferencePaths(l providerKeyLane) {
	if len(l.provider.InferencePaths) == 0 {
		return
	}
	if d.inferencePaths == nil {
		d.inferencePaths = map[string][]types.ProviderInferencePath{}
	}
	d.inferencePaths[providerModelKey(l)] = slices.Clone(l.provider.InferencePaths)
}

// addSubscriptionLaneInferencePaths records the declared routes of lane's provider when it is a subscription. Its
// gateway is dialled like a key lane's, so its routes are metered too; nothing else of the key arm applies: no
// credential grant, model list or header. Any other lane adds nothing.
func (d *providerDispatch) addSubscriptionLaneInferencePaths(lane providerLane) {
	if lane.chosen != nil && lane.chosen.provider.Kind == types.ModelProviderAnthropicSubscription {
		d.addSubscriptionInferencePaths(lane.chosen.provider)
	}
}

// addSubscriptionInferencePaths records a subscription provider's declared routes under the address its
// traffic is dialled at: its base_url's scheme, host and port (providerSubscriptionBase). Without a base_url
// the lane dials the vendor and declares none.
func (d *providerDispatch) addSubscriptionInferencePaths(p types.ModelProvider) {
	if p.BaseURL == "" {
		return
	}
	d.addInferencePaths(providerKeyLane{provider: p, upstream: providerSubscriptionBase(p)})
}
