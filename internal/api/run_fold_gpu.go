// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"net/http"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// featureGPU: "may ask for a GPU in a run" (#2958). Restricted by migration 0440 on the same terms as inbound: nobody until
// an allow names it, an `all` allow included. Asked at create, preflight and the preview when the request asks for a GPU.
const featureGPU = "gpu"

const (
	gpuUnknown       = "Unknown gpu %q. Use nvidia, render, or leave it empty."
	gpuNotGranted    = "GPU runs aren't turned on for you. Ask your admin, or start the run without a GPU."
	gpuNotAContainer = "A GPU is given only to a container run. Choose a container, or start the run without a GPU."
	gpuNotPlaced     = "This deployment has no runner to place a GPU run on. Start the run without a GPU."
	gpuNotOnRunner   = "A GPU is given only on a remote-hosted runner, never on a self-hosted or organization runner. Choose remote placement, or start the run without a GPU."
	gpuNotOffered    = "No remote-hosted runner in %s offers the %s GPU to a %s run. A GPU is given only to a CC1 run on Docker with CDI and the runc runtime, not the nvidia default runtime. Ask for CC1, ask your admin, or start the run without a GPU."
)

// stepGPU admits a request's gpu ask: a known kind, the caller's gpu feature grant, a container, and a target of the
// run's pool that hands the kind to the run's class. Only this deployment's own executors (remote-hosted runners) hand
// one in, so the plan keeps only those that do and bind picks one of them. A kept target that is full is not a
// refusal: the run waits as any full pool does. It reads the plan's own target facts and no runner or mode, so every
// door answers alike. The driver refuses again at create.
func (s *Server) stepGPU(f *runFold, _ *foldRecorder) bool {
	if isAdoptedRun(*f.req) {
		return true // a GPU is a sandbox choice, refused as a field
	}
	kind := types.GPUKind(f.req.GPU)
	if kind == types.GPUNone {
		return true
	}
	if !kind.Valid() {
		writeErrorReason(f.w, http.StatusBadRequest, reasonGPUUnknown, fmt.Sprintf(gpuUnknown, f.req.GPU))
		return false
	}
	if s.runCapabilityRefusal(f.r, capFeature, featureGPU, "runs.gpu", gpuNotGranted).write(s, f.w, f.r) {
		return false
	}
	gpuRefusal := func(msg string) bool {
		return !placementRunRefusal(&placement.Refusal{Reason: placement.ReasonPlacementCapability, Field: "gpu"}, msg).write(s, f.w, f.r)
	}
	switch {
	case types.MachineKind(f.req.MachineKind).Normalize() != "":
		return gpuRefusal(gpuNotAContainer)
	case !f.place.pooled:
		return gpuRefusal(gpuNotPlaced)
	case f.place.placement != types.PlacementRemote:
		return gpuRefusal(gpuNotOnRunner)
	}
	f.place.keepTargets(func(t poolTarget) bool {
		return t.runnerID == nil && slices.Contains(t.facts.Classes, f.enforced) && slices.Contains(t.facts.GPU[f.enforced], kind)
	})
	if len(f.place.eligible) == 0 {
		return gpuRefusal(fmt.Sprintf(gpuNotOffered, f.place.pool.Name, kind, f.enforced))
	}
	return true
}
