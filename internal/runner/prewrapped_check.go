// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// PrewrappedImageChecker is a prewrapped image's registration check, run by the control plane's own
// Kubernetes substrate: one short pod per architecture from the pinned image, behind a deny-all
// NetworkPolicy, that looks for the image contract's tools and runs `wardyn-rec -contract`. It lives in this
// tagless package because the control plane cannot see a `k8s`-tagged symbol.
type PrewrappedImageChecker interface {
	// PrewrappedCheckUnavailable says why this substrate cannot run the check, or "" when it can.
	PrewrappedCheckUnavailable() string
	// CheckPrewrappedImage runs attempt's check pods for ref and returns one verdict per candidate
	// architecture. Every pod and policy of the attempt is torn down before it returns, or left to the
	// orphan sweep when that fails.
	CheckPrewrappedImage(ctx context.Context, attempt uuid.UUID, ref string) []ImageArchVerdict
}

// FencedPrewrappedImageChecker is a PrewrappedImageChecker whose cleanup is bound to where the check ran, and whose
// NetworkPolicy can be kept until a creation fence has passed.
type FencedPrewrappedImageChecker interface {
	PrewrappedImageChecker
	// PrewrappedCheckNamespace is where a check's objects are created, "" when this substrate checks none.
	PrewrappedCheckNamespace() string
	// CheckPrewrappedImageKeepingPolicy is CheckPrewrappedImage that leaves the attempt's NetworkPolicy in place: each
	// architecture's pod is still deleted once its verdict is read.
	CheckPrewrappedImageKeepingPolicy(ctx context.Context, attempt uuid.UUID, ref string) []ImageArchVerdict
	// ContainPrewrappedImageCheck asks for every pod of attempt in namespace to be deleted, never by force, without
	// waiting and without touching the NetworkPolicy. It proves nothing.
	ContainPrewrappedImageCheck(ctx context.Context, attempt uuid.UUID, namespace string) error
	// ReapPrewrappedImageCheck deletes every pod and the NetworkPolicy of attempt in namespace, never by force, and returns
	// nil only once the substrate lists none of attempt's pods there. The policy goes after the pods. An error leaves
	// whatever is left for a later call. It is idempotent: an attempt with nothing left answers nil.
	ReapPrewrappedImageCheck(ctx context.Context, attempt uuid.UUID, namespace string) error
}

var (
	// ErrNoPrewrappedReaper is the answer where no substrate can contain or reap a check: nothing is proven gone.
	ErrNoPrewrappedReaper = errors.New("runner: no substrate here reaps prewrapped image checks")
	// ErrPlacementNotServed is the answer for a namespace this substrate does not serve: nothing there was touched.
	ErrPlacementNotServed = errors.New("runner: the image check's namespace is not served here")
)

// PrewrappedCandidateArches are the architectures a prewrapped image is checked on.
var PrewrappedCandidateArches = []string{"amd64", "arm64"}

// ImageArchVerdict is one architecture's check outcome. Detail is bounded and never carries a credential.
type ImageArchVerdict struct {
	Arch   string
	Code   string
	Detail string
}

// One architecture's check outcome. Anything not ImageCheckPassed is not a pass.
const (
	ImageCheckPassed          = "passed"
	ImageCheckPlatformMissing = "platform_missing" // the image has no build for this architecture
	ImageCheckNoNode          = "no_node"          // no node of this architecture to check on
	ImageCheckUnpullable      = "unpullable"       // the cluster could not pull it; Detail says why
	ImageCheckContractMissing = "contract_missing" // Detail names the missing tool
	ImageCheckContractOld     = "contract_old"     // wardyn-rec predates -contract: built FROM an older agent-base
	ImageCheckTimedOut        = "timed_out"
	ImageCheckFailed          = "failed" // any other outcome; Detail says what was seen
)

// ImageCheckScript is the check pod's whole command (`sh -c`). Exit 3 names a missing tool, exit 4 is a
// wardyn-rec without -contract or with another line; only exit 0 after the exact contract line passes.
var ImageCheckScript = func() string {
	var b strings.Builder
	for _, t := range types.ImageContractTools {
		test := "-x"
		if strings.HasSuffix(t, ".sh") {
			test = "-r" // sourced by agent-run, not executed
		}
		b.WriteString(`[ ` + test + ` /usr/local/bin/` + t + ` ] || { echo "missing ` + t + `"; exit 3; }; `)
	}
	b.WriteString(`out=$(/usr/local/bin/wardyn-rec -contract 2>&1) || { echo "wardyn-rec -contract failed"; exit 4; }; `)
	b.WriteString(`[ "$out" = "` + types.ImageContractLine + `" ] || { echo "wardyn-rec -contract printed another line"; exit 4; }; `)
	b.WriteString(`echo "` + types.ImageContractLine + `"`)
	return b.String()
}()

// AggregateImageCheck turns an attempt's per-architecture verdicts into the row's one verdict. It is ready
// when at least one architecture passed and every other one only lacks a build or a node; the accepted
// architectures are those that passed, and reason then names an architecture left out and why. Anything
// else is refused, with reason naming the first architecture whose outcome refuses it. reason is
// "<code>:<arch>[:<detail>]".
func AggregateImageCheck(vs []ImageArchVerdict) (status, reason string, accepted []string) {
	var leftOut, refusal string
	for _, v := range vs {
		r := v.Code + ":" + v.Arch
		if v.Detail != "" {
			r += ":" + v.Detail
		}
		switch v.Code {
		case ImageCheckPassed:
			accepted = append(accepted, v.Arch)
		case ImageCheckPlatformMissing, ImageCheckNoNode:
			if leftOut == "" {
				leftOut = r
			}
		default:
			if refusal == "" {
				refusal = r
			}
		}
	}
	slices.Sort(accepted)
	switch {
	case refusal != "":
		return types.BaseImageCheckRefused, refusal, nil
	case len(accepted) == 0 && leftOut != "":
		return types.BaseImageCheckRefused, leftOut, nil
	case len(accepted) == 0:
		return types.BaseImageCheckRefused, ImageCheckFailed + "::no architecture was checked", nil
	}
	return types.BaseImageCheckReady, leftOut, accepted
}
