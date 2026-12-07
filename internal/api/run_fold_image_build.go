// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// stepImageBuild answers the image's registration or builder refusal (imageBuildRefusal), which
// stepSeedWorkspace found and held back: after the confinement floor and the placement gates, so a run
// whose floor no runner offers is told that first, at every door. Create and the policy preview write the
// plain 400. Review's 400 also names the class the run would get and why it was raised, so the caller sees
// the floor the image would then have to meet.
func (s *Server) stepImageBuild(f *runFold, rec *foldRecorder) bool {
	if f.mode == foldPreflight {
		return !writePreflightImageRefusal(f.w, f.imageBuildRefusal, f.enforced,
			blastRadiusRaiseCause(f.confinementRaised),
			confinementRaisedBy(*f.req, f.carriedImage, f.wsRefs, f.comps, f.spec, f.ceiling))
	}
	return !f.imageBuildRefusal.write(s, f.w, f.r)
}
