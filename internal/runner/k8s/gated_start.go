// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

// A held start (runner.SandboxSpec.GateAgent): the agent pod is created with a scheduling gate, so no
// container in it runs until the control plane releases it after the run's proxy confirmed its policy.
// The pod exists before its ref is published, so any teardown deletes it. The release is a patch that
// tests the pod's identity, which any delete defeats, and it leaves the releasing policy generation in
// the pod's gate annotation.

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

const (
	// readbackGate is the scheduling gate a held agent pod is created with; the release removes it.
	readbackGate = "wardyn.dev/readback"
	// gateAnnotation records the hold in the pod itself: gateHeld at create, gateReleasedPrefix and the
	// policy generation at release, written in the same patch that removes the gate.
	gateAnnotation     = "wardyn.dev/readback-gate"
	gateHeld           = "held"
	gateReleasedPrefix = "released-"
	// gateHoldSlack is how long past its start budget a held pod may wait for its release.
	gateHoldSlack = 90 * time.Second
	// gateFailTimeout bounds the teardown of a held pod after a failure, whatever the caller's context.
	gateFailTimeout = 30 * time.Second
	// gateReadBound bounds the one fresh read after a create or a release whose answer did not arrive.
	gateReadBound = 5 * time.Second
)

// heldPod is the cleanup identity of an agent pod this process created held. Every field but the
// three flags is set once, at the create, before the entry is stored in Driver.gates; pausedAt is set
// before the sandbox is returned. The entry stays stored until a teardown that used it completes, or
// the start is reported.
type heldPod struct {
	ns, name, uid string
	// initImages and images are the create response's containers, in order, as containerImages lists them.
	initImages, images []string
	claims             []k8stypes.UID
	clock              *startClock
	pausedAt           time.Time
	runtimeClassName   string
	runtimeHandler     string
	extras             []string

	mu sync.Mutex
	// released: a patch of this process applied. patchUnknown: a patch was sent whose outcome is
	// unknown. ending: a teardown of this pod has begun.
	released, patchUnknown, ending bool
}

// beginTeardown marks that a teardown of the pod has begun; a release in flight finishes first.
func (e *heldPod) beginTeardown() {
	e.mu.Lock()
	e.ending = true
	e.mu.Unlock()
}

// createdPod is the created pod's identity, which teardown deletes by name under its UID.
func (e *heldPod) createdPod() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: e.name, UID: k8stypes.UID(e.uid)}}
}

// completed removes the entry once a teardown that used it returned nil. Nil-safe for a run with no entry.
func (e *heldPod) completed(d *Driver, runID uuid.UUID, err error) error {
	if e != nil && err == nil {
		d.gates.CompareAndDelete(runID, e)
	}
	return err
}

// failGated tears down a held run after a failure in its create, release or start, through its entry
// and on a bound of its own that the caller's cancellation does not cut. It leaves the entry stored:
// only a teardown that completed removes it.
func (d *Driver) failGated(ctx context.Context, runID uuid.UUID, e *heldPod) error {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gateFailTimeout)
	defer cancel()
	zero := int64(0)
	return d.teardownRunHeld(fctx, runID, nil, e, &zero)
}
