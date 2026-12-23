// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"encoding/json"
	"fmt"
)

// withoutLaptopGateways is cfgJSON without its llm_laptop_gateways key, or cfgJSON itself when it has none.
func withoutLaptopGateways(cfgJSON []byte) ([]byte, error) {
	var data map[string]json.RawMessage
	if err := json.Unmarshal(cfgJSON, &data); err != nil {
		return nil, fmt.Errorf("remote: read the revived proxy config: %w", err)
	}
	if _, ok := data["llm_laptop_gateways"]; !ok {
		return cfgJSON, nil
	}
	delete(data, "llm_laptop_gateways")
	return json.Marshal(data)
}
