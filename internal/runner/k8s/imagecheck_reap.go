// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

var _ runner.FencedPrewrappedImageChecker = (*Driver)(nil)

// PrewrappedCheckNamespace implements runner.FencedPrewrappedImageChecker: the namespace checkPrewrappedImage creates
// the attempt's policy and pods in. A runner's substrate checks no images.
func (d *Driver) PrewrappedCheckNamespace() string {
	if d.runnerMode() {
		return ""
	}
	return d.defaultNamespace()
}

// CheckPrewrappedImageKeepingPolicy implements runner.FencedPrewrappedImageChecker.
func (d *Driver) CheckPrewrappedImageKeepingPolicy(ctx context.Context, attempt uuid.UUID, ref string) []runner.ImageArchVerdict {
	return d.checkPrewrappedImage(ctx, attempt, ref, true)
}

// servesImageCheckNamespace refuses a namespace this driver does not serve: the attempt was placed elsewhere, or under
// another configuration, and nothing here may be taken as its cleanup.
func (d *Driver) servesImageCheckNamespace(ns string) error {
	if d.runnerMode() {
		return runner.ErrNoPrewrappedReaper
	}
	if ns == "" || !slices.Contains(d.cfg.Namespaces, ns) {
		return fmt.Errorf("%w: %q (this server serves %s)", runner.ErrPlacementNotServed, ns, strings.Join(d.cfg.Namespaces, ", "))
	}
	return nil
}

// ContainPrewrappedImageCheck implements runner.FencedPrewrappedImageChecker: every pod labelled with the attempt in ns,
// Pending ones included, is asked to go with at least a one-second grace. No wait; the NetworkPolicy stays.
func (d *Driver) ContainPrewrappedImageCheck(ctx context.Context, attempt uuid.UUID, ns string) error {
	if err := d.servesImageCheckNamespace(ns); err != nil {
		return err
	}
	zero := int64(0)
	err := d.clientset.CoreV1().Pods(ns).DeleteCollection(ctx, metav1.DeleteOptions{GracePeriodSeconds: runnerGrace(&zero)},
		metav1.ListOptions{LabelSelector: labelRun + "=" + attempt.String()})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: contain image check %s: %w", attempt, err)
	}
	return nil
}

// ReapPrewrappedImageCheck implements runner.FencedPrewrappedImageChecker with teardownByRunID in ns: the pods are
// deleted, nil comes back only once a pod list there shows none, and only then does the NetworkPolicy go.
func (d *Driver) ReapPrewrappedImageCheck(ctx context.Context, attempt uuid.UUID, ns string) error {
	if err := d.servesImageCheckNamespace(ns); err != nil {
		return err
	}
	d.noteNamespace(attempt, ns)
	zero := int64(0)
	return d.teardownByRunID(ctx, attempt, &zero)
}
