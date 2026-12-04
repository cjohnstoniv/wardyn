// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package main

import (
	"context"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// proxySettings are the run proxy settings the caps name: every one this build carries, and the
// local model relay where the substrate serves it. run_inputs is named only while the proxy image the next sidecar
// starts on is this build's own, and trace and ado_cli_tenant only while that image loads this release's keys
// (traceProxyImage). The caller reads the image once (effectiveProxyImage) and passes it, so run_inputs, stage_inputs
// and trace come from one snapshot of it.
func (e runtimeExtras) proxySettings(image string) []string {
	list := slices.Clone(runnerwire.ProxySettings)
	if !runInputsProxyImage(image) {
		list = slices.DeleteFunc(list, func(s string) bool { return s == runnerwire.ProxySettingRunInputs })
	}
	if !traceProxyImage(image) {
		list = slices.DeleteFunc(list, func(s string) bool {
			return s == runnerwire.ProxySettingTrace || s == runnerwire.ProxySettingADOCLITenant
		})
	}
	if e.localModelRelay {
		list = append(list, runnerwire.ProxySettingLocalModelRelay)
	}
	return list
}

// effectiveProxyImage is the image the driver starts the next sidecar with, read now; "" when the extras carry no
// image read, as a zero runtimeExtras in a test does.
func (e runtimeExtras) effectiveProxyImage() string {
	if e.runInputsImage == nil {
		return ""
	}
	return e.runInputsImage()
}

// proxyImageSetter wraps the driver's set of the sidecar image so that a change also sends the caps again: watch
// takes the hook that marks them unsent (runtimeExtras.netPolWatch), apply is the set followOrgProxyImage calls.
// A change made before the hook is known is sent with the first caps. The change also proves the new image by content
// when it can (proveProxyImage), for as long as ctx, the runner's lifetime, lasts.
func proxyImageSetter(ctx context.Context, set func(string)) (watch func(func()), apply func(string)) {
	var changed func()
	return func(f func()) { changed = f }, func(image string) {
		set(image)
		proveProxyImage(ctx, image, "", func() {
			if changed != nil {
				changed()
			}
		})
		if changed != nil {
			changed()
		}
	}
}
