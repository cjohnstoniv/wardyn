// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// stepImageBuild answers the image's registration or builder refusal (imageBuildRefusal), which
// stepSeedWorkspace found and held back, after the confinement floor and the placement gates. So a floor the
// run's pool does not allow, or a placement that cannot run the request, answers first at every door, and
// create also answers a class the runner does not advertise (confinement_class_unsupported) before the image.
// The dry doors only read that class, so Review's 400 carries confinement_class_offered for it. Create and the
// policy preview write the plain 400. Review's 400 also names the class the run would get and why it was
// raised, so the caller sees the floor the image would then have to meet.
func (s *Server) stepImageBuild(f *runFold, rec *foldRecorder) bool {
	if isAdoptedRun(*f.req) {
		return true // no image of the request's to build or register
	}
	if f.mode == foldPreflight {
		return !writePreflightImageRefusal(f.w, f.imageBuildRefusal, f.enforced,
			blastRadiusRaiseCause(f.confinementRaised),
			confinementRaisedBy(*f.req, f.carriedImage, f.wsRefs, f.comps, f.spec, f.ceiling),
			confinementClassOffered(f.placed.read, f.placed.classes, f.enforced))
	}
	return !f.imageBuildRefusal.write(s, f.w, f.r)
}
