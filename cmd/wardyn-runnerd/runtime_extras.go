// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package main

import (
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// proxySettings are the run proxy settings the caps name: every one this build carries, and the
// local model relay where the substrate serves it. run_inputs is named only while the proxy image the next sidecar
// starts on is this build's own, which the caller reads once (effectiveProxyMatchesBuild) so the caps' run_inputs
// setting and stage_inputs come from the same snapshot of the image.
func (e runtimeExtras) proxySettings(matchesBuild bool) []string {
	list := slices.Clone(runnerwire.ProxySettings)
	if !matchesBuild {
		list = slices.DeleteFunc(list, func(s string) bool { return s == runnerwire.ProxySettingRunInputs })
	}
	if e.localModelRelay {
		list = append(list, runnerwire.ProxySettingLocalModelRelay)
	}
	return list
}

// effectiveProxyMatchesBuild reports whether the image the runner's sidecars start on is this build's published proxy
// image (runInputsProxyImage). It reads the image now, so a runner that followed its organisation to another
// release stops matching, and one that followed back matches again.
func (e runtimeExtras) effectiveProxyMatchesBuild() bool {
	return e.runInputsImage != nil && runInputsProxyImage(e.runInputsImage())
}

// proxyImageSetter wraps the driver's set of the sidecar image so that a change also sends the caps again: watch
// takes the hook that marks them unsent (runtimeExtras.netPolWatch), apply is the set followOrgProxyImage calls.
// A change made before the hook is known is sent with the first caps.
func proxyImageSetter(set func(string)) (watch func(func()), apply func(string)) {
	var changed func()
	return func(f func()) { changed = f }, func(image string) {
		set(image)
		if changed != nil {
			changed()
		}
	}
}
