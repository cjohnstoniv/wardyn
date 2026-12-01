// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The model-pick reason (provider_models.go): the same closed set and convention as reasons.go.

// reasonModelNotListed is POST /runs, /runs/preflight and /runs/policy-preview (422) refusing a model pick
// (the body's model) that the run's chosen provider does not list, a pick on a provider with no list, or a
// pick on a run no provider serves.
const reasonModelNotListed = "model_not_listed"
