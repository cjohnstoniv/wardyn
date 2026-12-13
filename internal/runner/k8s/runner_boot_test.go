// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

func TestRunnerAccessReviewNamesMissingVerbs(t *testing.T) {
	h := newRunnerHarness(t)
	h.cs.PrependReactor("create", "selfsubjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
		sar := a.(clienttesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		ra := sar.Spec.ResourceAttributes
		sar.Status.Allowed = !(ra.Resource == "pods" && ra.Verb == "patch") && !(ra.Resource == "nodes" && ra.Verb == "list")
		return true, sar, nil
	})
	err := h.d.CheckRunnerAccess(context.Background(), "wardyn-runner")
	if !errors.Is(err, errRunnerAccessMissing) || !strings.Contains(err.Error(), testNamespace+"/pods:patch") || !strings.Contains(err.Error(), "nodes:list") {
		t.Fatalf("CheckRunnerAccess: %v", err)
	}
}

// TestRunnerAccessReviewChecksWorkloadVerbs: the WardynWorkload verbs are asked only for the
// listed workload namespaces, the status ones as a subresource, and each missing one is named.
func TestRunnerAccessReviewChecksWorkloadVerbs(t *testing.T) {
	h := newRunnerHarness(t)
	var asked []string
	h.cs.PrependReactor("create", "selfsubjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
		sar := a.(clienttesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		ra := sar.Spec.ResourceAttributes
		if ra.Group == "wardyn.dev" {
			asked = append(asked, ra.Namespace+"/"+ra.Resource+"/"+ra.Subresource+":"+ra.Verb)
		}
		sar.Status.Allowed = !(ra.Resource == "wardynworkloads" && ra.Subresource == "status" && ra.Verb == "patch")
		return true, sar, nil
	})
	if err := h.d.CheckRunnerAccess(context.Background(), "wardyn-runner"); err != nil || len(asked) != 0 {
		t.Fatalf("no workload namespaces: err %v, asked %v, want none", err, asked)
	}
	err := h.d.CheckRunnerAccess(context.Background(), "wardyn-runner", "team-a")
	if !errors.Is(err, errRunnerAccessMissing) || !strings.Contains(err.Error(), "team-a/wardynworkloads/status.wardyn.dev:patch") || strings.Contains(err.Error(), "wardynworkloads.wardyn.dev:get") {
		t.Fatalf("CheckRunnerAccess: %v, want only the status patch in team-a named", err)
	}
	if want := "team-a/wardynworkloads/:watch"; !slices.Contains(asked, want) {
		t.Errorf("asked %v, want %s among them", asked, want)
	}
	if unused := "team-a/wardynworkloads/status:update"; slices.Contains(asked, unused) {
		t.Errorf("asked %v, want no %s: the runner only patches the status", asked, unused)
	}
}

func TestRunnerForeignObjects(t *testing.T) {
	h := newRunnerHarness(t)
	ctx := context.Background()
	if err := h.d.CheckForeignObjects(ctx); err != nil {
		t.Fatalf("an empty namespace: %v", err)
	}
	mine := h.proxyPod("n1")
	if _, err := h.cs.CoreV1().Pods(testNamespace).Create(ctx, mine, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := h.d.CheckForeignObjects(ctx); err != nil {
		t.Fatalf("own objects: %v", err)
	}
	server := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "server-run", Namespace: testNamespace, Labels: map[string]string{labelManaged: "true"}}}
	if _, err := h.cs.NetworkingV1().NetworkPolicies(testNamespace).Create(ctx, server, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := h.d.CheckForeignObjects(ctx); !errors.Is(err, errRunnerForeignObjects) || !strings.Contains(err.Error(), "networkpolicy/server-run") {
		t.Fatalf("a server's object: %v", err)
	}
}

func TestRunnerKubeletFloor(t *testing.T) {
	h := newRunnerHarness(t)
	ctx := context.Background()
	add := func(name, arch, version string, unschedulable bool) {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"kubernetes.io/arch": arch}},
			Spec: corev1.NodeSpec{Unschedulable: unschedulable}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: version}}}
		if err := h.cs.Tracker().Add(n); err != nil {
			t.Fatal(err)
		}
	}
	add("new", "amd64", "v1.31.0", false)
	add("arm-old", "arm64", "v1.29.3", false)
	add("cordoned-old", "amd64", "v1.30.1", true)
	if err := h.d.CheckKubeletFloor(ctx, "amd64"); err != nil {
		t.Fatalf("floor: %v", err)
	}
	add("old", "amd64", "v1.30.9-eks-1", false)
	add("odd", "amd64", "unknown", false)
	err := h.d.CheckKubeletFloor(ctx, "amd64")
	if !errors.Is(err, errKubeletBelowFloor) || !strings.Contains(err.Error(), "old (v1.30.9-eks-1)") || !strings.Contains(err.Error(), "odd (unknown)") || strings.Contains(err.Error(), "cordoned") {
		t.Fatalf("CheckKubeletFloor: %v", err)
	}
}

func TestRunnerProxyRunByIP(t *testing.T) {
	h := newRunnerHarness(t)
	ctx := context.Background()
	if _, err := h.cs.CoreV1().Pods(testNamespace).Create(ctx, h.proxyPod("n1"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	id, ok, err := h.d.ProxyRunByIP(ctx, netip.MustParseAddr("10.244.1.7"))
	if err != nil || !ok || id != h.runID {
		t.Fatalf("ProxyRunByIP = %v %v %v", id, ok, err)
	}
	if _, ok, _ := h.d.ProxyRunByIP(ctx, netip.MustParseAddr("10.244.1.8")); ok {
		t.Fatal("an unknown source mapped to a run")
	}
	other := h.proxyPod("n1")
	other.Name, other.Labels[labelRun], other.Labels[runner.LabelRunnerID], other.Status.PodIP = "foreign", uuid.NewString(), "another-runner", "10.244.1.9"
	if _, err := h.cs.CoreV1().Pods(testNamespace).Create(ctx, other, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.d.ProxyRunByIP(ctx, netip.MustParseAddr("10.244.1.9")); ok {
		t.Fatal("another runner's proxy was admitted")
	}
}

// A source lookup asks the apiserver for the pods holding that address only, so unrelated proxies are never read; a
// mapped IPv4 source is asked for in its plain form. What comes back is still checked: a deleting proxy is refused.
func TestRunnerProxyRunByIPSelectsByAddress(t *testing.T) {
	h := newRunnerHarness(t)
	ctx := context.Background()
	var fields []string
	h.cs.PrependReactor("list", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		fields = append(fields, a.(clienttesting.ListAction).GetListRestrictions().Fields.String())
		return false, nil, nil
	})
	if _, ok, err := h.d.ProxyRunByIP(ctx, netip.MustParseAddr("::ffff:10.244.1.8")); ok || err != nil {
		t.Fatalf("ProxyRunByIP = %v, %v; want a miss", ok, err)
	}
	if !slices.Equal(fields, []string{"status.podIP=10.244.1.8"}) {
		t.Fatalf("list field selectors = %q, want only status.podIP=10.244.1.8", fields)
	}
	deleting := h.proxyPod("n1")
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	if _, err := h.cs.CoreV1().Pods(testNamespace).Create(ctx, deleting, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.d.ProxyRunByIP(ctx, netip.MustParseAddr(deleting.Status.PodIP)); ok {
		t.Fatal("a deleting proxy was admitted")
	}
}

func TestRunnerRelaySourceVerdict(t *testing.T) {
	if err := relaySourceVerdict("10.244.1.7", netip.MustParseAddr("10.244.1.7")); err != nil {
		t.Fatal(err)
	}
	if err := relaySourceVerdict("10.244.1.7", netip.MustParseAddr("10.0.0.5")); !errors.Is(err, errRelaySourceRewritten) {
		t.Fatalf("rewritten source: %v", err)
	}
	if err := relaySourceVerdict("", netip.MustParseAddr("10.0.0.5")); !errors.Is(err, errRelayProbeInconclusive) {
		t.Fatalf("no pod IP: %v", err)
	}
}

// The probe connects and exits before its kubelet has posted the pod's status, so the pod's IP can be missing
// when the relay sees the connection: the verdict waits for it instead of reading once.
func TestRunnerRelayProbeWaitsForThePodIP(t *testing.T) {
	h := newRunnerHarness(t)
	var connected atomic.Bool
	var laterGets atomic.Int32
	h.cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		name := a.(clienttesting.GetAction).GetName()
		if !strings.HasPrefix(name, "wardyn-relay-probe-") {
			return false, nil, nil
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}}
		if connected.Load() && laterGets.Add(1) > 1 {
			pod.Status.PodIP = "10.244.1.7"
		}
		return true, pod, nil
	})
	observed := func(context.Context) (netip.Addr, error) {
		connected.Store(true)
		return netip.MustParseAddr("10.244.1.7"), nil
	}
	if err := h.d.ProbeRelaySource(context.Background(), "10.96.0.9", 8443, observed); err != nil {
		t.Fatalf("ProbeRelaySource with the pod's IP posted after the connection: %v", err)
	}
}

// probeGets answers every Get of the relay probe pod with fn's pod or error, and reports the observed
// connection from src.
func probeGets(h *runnerHarness, fn func() (*corev1.Pod, error)) {
	h.cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if !strings.HasPrefix(a.(clienttesting.GetAction).GetName(), "wardyn-relay-probe-") {
			return false, nil, nil
		}
		pod, err := fn()
		return true, pod, err
	})
}

func shortProbeWait(t *testing.T, d time.Duration) {
	old := probeIPWait
	probeIPWait = d
	t.Cleanup(func() { probeIPWait = old })
}

var probeSource = func(context.Context) (netip.Addr, error) { return netip.MustParseAddr("10.244.1.7"), nil }

// TestRunnerRelayProbeEndsTheWaitWhenThePodIsGone: a probe pod deleted while the verdict waits for its
// IP ends the wait at once with the inconclusive "vanished" verdict, not after probeIPWait.
func TestRunnerRelayProbeEndsTheWaitWhenThePodIsGone(t *testing.T) {
	h := newRunnerHarness(t)
	shortProbeWait(t, 20*time.Second)
	probeGets(h, func() (*corev1.Pod, error) {
		return nil, apierrors.NewNotFound(corev1.Resource("pods"), "wardyn-relay-probe")
	})
	start := time.Now()
	err := h.d.ProbeRelaySource(context.Background(), "10.96.0.9", 8443, probeSource)
	if !errors.Is(err, errRelayProbeInconclusive) || !strings.Contains(err.Error(), "vanished") {
		t.Fatalf("verdict %v, want inconclusive: probe pod vanished", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the verdict took %s: a gone pod must end the wait at once", took)
	}
}

// TestRunnerRelayProbeWaitIsBounded: a pod that never posts an IP refuses inconclusive once probeIPWait
// passes, and a cancelled boot ends the wait as soon as the context does.
func TestRunnerRelayProbeWaitIsBounded(t *testing.T) {
	h := newRunnerHarness(t)
	shortProbeWait(t, 300*time.Millisecond)
	probeGets(h, func() (*corev1.Pod, error) {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "wardyn-relay-probe", Namespace: testNamespace}}, nil
	})
	start := time.Now()
	err := h.d.ProbeRelaySource(context.Background(), "10.96.0.9", 8443, probeSource)
	if took := time.Since(start); !errors.Is(err, errRelayProbeInconclusive) || took < 300*time.Millisecond || took > 5*time.Second {
		t.Fatalf("verdict %v after %s, want inconclusive after the 300ms bound", err, took)
	}

	shortProbeWait(t, 20*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	connected := func(context.Context) (netip.Addr, error) {
		time.AfterFunc(100*time.Millisecond, cancel)
		return probeSource(ctx)
	}
	start = time.Now()
	err = h.d.ProbeRelaySource(ctx, "10.96.0.9", 8443, connected)
	if took := time.Since(start); !errors.Is(err, errRelayProbeInconclusive) || took > 5*time.Second {
		t.Fatalf("verdict %v after %s, want inconclusive soon after the cancel", err, took)
	}
}

// TestDriveAccess_OnlyWithDrives: Config.Drives adds exactly one check per runs namespace,
// persistentvolumeclaims get, and with it off the review never asks about a claim.
func TestDriveAccess_OnlyWithDrives(t *testing.T) {
	for _, drives := range []bool{false, true} {
		h := newRunnerHarness(t, testNamespace, otherNamespace)
		h.d.cfg.Drives = drives
		var asked []string
		h.cs.PrependReactor("create", "selfsubjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
			sar := a.(clienttesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
			ra := sar.Spec.ResourceAttributes
			if ra.Resource == "persistentvolumeclaims" {
				asked = append(asked, ra.Namespace+"/"+ra.Resource+":"+ra.Verb)
			}
			sar.Status.Allowed = true
			return true, sar, nil
		})
		if err := h.d.CheckRunnerAccess(context.Background(), "wardyn-runner"); err != nil {
			t.Fatalf("drives=%v: CheckRunnerAccess: %v", drives, err)
		}
		want := []string(nil)
		if drives {
			want = []string{testNamespace + "/persistentvolumeclaims:get", otherNamespace + "/persistentvolumeclaims:get"}
		}
		if !slices.Equal(asked, want) {
			t.Errorf("drives=%v: asked %v, want %v", drives, asked, want)
		}
	}
}
