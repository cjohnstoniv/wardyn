// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runusage"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func usagePod(t *testing.T, cs kubernetes.Interface, ns, name string, run uuid.UUID, component string) {
	t.Helper()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: wardynLabels(run, component, nil)},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "c", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	if _, err := cs.CoreV1().Pods(ns).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func nsMetric(ns, name string, age time.Duration, cpu, mem string) string {
	return fmt.Sprintf(`{"metadata":{"name":%q,"namespace":%q},"timestamp":%q,"window":"15s","containers":[{"name":"c","usage":{"cpu":%q,"memory":%q}}]}`,
		name, ns, time.Now().Add(-age).UTC().Format(time.RFC3339), cpu, mem)
}

// TestSampleUsage_NamespaceQualifiedMembership: the same pod name in two namespaces, only one a member of the run.
func TestSampleUsage_NamespaceQualifiedMembership(t *testing.T) {
	d, cs := newTestDriver(t, Config{Namespaces: []string{"ns-a", "ns-b"}})
	run, other := uuid.New(), uuid.New()
	name := agentPodName(run)
	usagePod(t, cs, "ns-a", name, run, componentAgent)
	usagePod(t, cs, "ns-b", name, other, componentAgent)
	d.metricsRead = func(_ context.Context, ns, _ string) ([]byte, error) {
		return metricsList(nsMetric(ns, name, time.Second, "500m", "10Mi")), nil
	}
	got, err := d.SampleUsage(context.Background(), []string{name})
	if err != nil {
		t.Fatal(err)
	}
	u := got[name]
	if len(u.Parts) != 1 || u.Parts[0].Instance != "ns-a/"+name+"/c" || !u.Complete {
		t.Errorf("reading = %+v, want the one member in ns-a", u)
	}
}

// TestSampleUsage_WindowAndTimestamp: a part is a rate: cores, the item's window and its timestamp, and the working set.
func TestSampleUsage_WindowAndTimestamp(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	run := uuid.New()
	name := agentPodName(run)
	usagePod(t, cs, testNamespace, name, run, componentAgent)
	d.metricsRead = func(_ context.Context, ns, _ string) ([]byte, error) {
		return metricsList(nsMetric(ns, name, 20*time.Second, "250m", "10Mi")), nil
	}
	got, err := d.SampleUsage(context.Background(), []string{name})
	if err != nil {
		t.Fatal(err)
	}
	p := got[name].Parts[0]
	if p.CPUSecondsTotal != nil || p.CPUCores == nil || *p.CPUCores != 0.25 || p.Window != 15*time.Second || p.WorkingSetBytes != 10<<20 {
		t.Errorf("part = %+v", p)
	}
	if age := time.Since(p.At); age < 19*time.Second || age > 25*time.Second {
		t.Errorf("At = %v (age %v), want the item's timestamp", p.At, age)
	}
}

// TestSampleUsage_MissingPodIncomplete: a member pod with no fresh sample makes the reading incomplete, and a run whose
// every pod lacks one has none. The canary and an image check are not members.
func TestSampleUsage_MissingPodIncomplete(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	run := uuid.New()
	name := agentPodName(run)
	usagePod(t, cs, testNamespace, name, run, componentAgent)
	usagePod(t, cs, testNamespace, "proxy-"+name, run, componentProxy)
	usagePod(t, cs, testNamespace, "canary-"+name, run, componentCanary)
	d.metricsRead = func(_ context.Context, ns, _ string) ([]byte, error) {
		return metricsList(nsMetric(ns, name, time.Second, "1", "1Mi"), nsMetric(ns, "proxy-"+name, time.Hour, "1", "1Mi")), nil
	}
	got, err := d.SampleUsage(context.Background(), []string{name})
	if err != nil {
		t.Fatal(err)
	}
	if u := got[name]; u.Complete || len(u.Parts) != 1 {
		t.Errorf("reading = %+v, want one part and Complete false (the proxy's sample is stale)", u)
	}
	d.metricsRead = func(context.Context, string, string) ([]byte, error) { return metricsList(), nil }
	if got, _ := d.SampleUsage(context.Background(), []string{name}); len(got) != 0 {
		t.Errorf("no sample gave a reading: %+v", got)
	}
}

// TestSampleUsage_Unavailable: no metrics-server, or a Role that may not list it, is unavailable, not a zero.
func TestSampleUsage_Unavailable(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	run := uuid.New()
	usagePod(t, cs, testNamespace, agentPodName(run), run, componentAgent)
	for name, err := range map[string]error{
		"forbidden": apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("no")),
		"not found": apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, ""),
		"503":       apierrors.NewServiceUnavailable("down"),
	} {
		d.metricsRead = func(context.Context, string, string) ([]byte, error) { return nil, err }
		if _, got := d.SampleUsage(context.Background(), []string{agentPodName(run)}); !errors.Is(got, runner.ErrActivityUnavailable) {
			t.Errorf("%s: err = %v, want ErrActivityUnavailable", name, got)
		}
	}
}

// TestPodLabels_ConfinementClass: a pod takes the class label only from CC1 to CC3, and the sandbox's own class replaces
// whatever spec.Labels carried.
func TestPodLabels_ConfinementClass(t *testing.T) {
	run := uuid.New()
	build := func(extra map[string]string) map[string]string {
		pod := &corev1.Pod{}
		Placement{}.apply(pod, run, componentAgent, extra)
		return pod.Labels
	}
	if l := build(withClassLabel(map[string]string{labelConfinementClass: "CC1", "x": "y"}, types.CC3)); l[labelConfinementClass] != "CC3" || l["x"] != "y" || l[labelRun] != run.String() {
		t.Errorf("labels = %v", l)
	}
	if _, ok := build(withClassLabel(map[string]string{labelConfinementClass: "CC3"}, ""))[labelConfinementClass]; ok {
		t.Error("a spec with no class carried the label its Labels named")
	}
	if _, ok := build(map[string]string{labelConfinementClass: "bogus"})[labelConfinementClass]; ok {
		t.Error("a value outside CC1 to CC3 was written")
	}
}

// TestSampleUsage_MissingContainerIncomplete: a pod whose status shows a second container running, an extra or an
// ephemeral one, but whose metrics name only one, is an incomplete reading; the same pod with both reported is complete.
func TestSampleUsage_MissingContainerIncomplete(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	run := uuid.New()
	name := agentPodName(run)
	running := corev1.ContainerStatus{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	main, extra, dbg := running, running, running
	main.Name, extra.Name, dbg.Name = "c", "extra", "debugger"
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: wardynLabels(run, componentAgent, nil)},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{main, extra}, EphemeralContainerStatuses: []corev1.ContainerStatus{dbg}}}
	if _, err := cs.CoreV1().Pods(testNamespace).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	d.metricsRead = func(_ context.Context, ns, _ string) ([]byte, error) {
		return metricsList(nsMetric(ns, name, time.Second, "500m", "10Mi")), nil
	}
	got, err := d.SampleUsage(context.Background(), []string{name})
	if err != nil {
		t.Fatal(err)
	}
	if u := got[name]; u.Complete || len(u.Parts) != 1 {
		t.Errorf("reading = %+v, want one part and Complete false (two running containers have no metric)", u)
	}
	all := fmt.Sprintf(`{"metadata":{"name":%q,"namespace":%q},"timestamp":%q,"window":"15s","containers":[`+
		`{"name":"c","usage":{"cpu":"1","memory":"1Mi"}},{"name":"extra","usage":{"cpu":"1","memory":"1Mi"}},{"name":"debugger","usage":{"cpu":"1","memory":"1Mi"}}]}`,
		name, testNamespace, time.Now().Add(-time.Second).UTC().Format(time.RFC3339))
	d.metricsRead = func(context.Context, string, string) ([]byte, error) { return metricsList(all), nil }
	got, err = d.SampleUsage(context.Background(), []string{name})
	if err != nil {
		t.Fatal(err)
	}
	if u := got[name]; !u.Complete || len(u.Parts) != 3 {
		t.Errorf("reading = %+v, want three parts and Complete", u)
	}
}

// TestSampleUsage_OnlyRunningContainersCount: a sidecar that just ended and is still in PodMetrics is not part of the
// sum, which stays complete; a pod whose status shows nothing running vouches for no sample, so it is incomplete and
// contributes no part.
func TestSampleUsage_OnlyRunningContainersCount(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	run := uuid.New()
	name := agentPodName(run)
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: wardynLabels(run, componentAgent, nil)},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			{Name: "c", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			{Name: "side", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}},
		}}}
	if _, err := cs.CoreV1().Pods(testNamespace).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	both := fmt.Sprintf(`{"metadata":{"name":%q,"namespace":%q},"timestamp":%q,"window":"15s","containers":[`+
		`{"name":"c","usage":{"cpu":"1","memory":"1Mi"}},{"name":"side","usage":{"cpu":"1","memory":"900Mi"}}]}`,
		name, testNamespace, time.Now().Add(-time.Second).UTC().Format(time.RFC3339))
	d.metricsRead = func(context.Context, string, string) ([]byte, error) { return metricsList(both), nil }
	got, err := d.SampleUsage(context.Background(), []string{name})
	if err != nil {
		t.Fatal(err)
	}
	if u := got[name]; !u.Complete || len(u.Parts) != 1 || u.Parts[0].WorkingSetBytes != 1<<20 {
		t.Errorf("reading = %+v, want the running container alone and Complete", u)
	}
	// Nothing running in the status (or none reported yet): the metrics are not vouched for.
	other := uuid.New()
	oname := agentPodName(other)
	usagePod(t, cs, testNamespace, oname, other, componentAgent)
	op, _ := cs.CoreV1().Pods(testNamespace).Get(context.Background(), oname, metav1.GetOptions{})
	op.Status = corev1.PodStatus{}
	if _, err := cs.CoreV1().Pods(testNamespace).Update(context.Background(), op, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	d.metricsRead = func(_ context.Context, ns, _ string) ([]byte, error) {
		return metricsList(nsMetric(ns, oname, time.Second, "1", "1Mi")), nil
	}
	got, err = d.SampleUsage(context.Background(), []string{oname})
	if err != nil {
		t.Fatal(err)
	}
	if u, ok := got[oname]; ok && (u.Complete || len(u.Parts) > 0) {
		t.Errorf("a pod with no running container: reading = %+v, want no complete sum and no part", u)
	}
}

// A container whose key is as long as the accumulator takes, and one byte longer, is counted once: the pod's status
// and its metrics name it alike, and the same sample read again adds nothing.
func TestSampleUsage_LongNamesAreCountedOnce(t *testing.T) {
	ns := strings.Repeat("n", 63)
	for _, keyLen := range []int{runusage.MaxInstanceKey, runusage.MaxInstanceKey + 1} {
		d, cs := newTestDriver(t, Config{Namespaces: []string{ns}})
		run := uuid.New()
		name := agentPodName(run)
		long := strings.Repeat("c", keyLen-len(ns+"/"+name+"/"))
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: wardynLabels(run, componentAgent, nil)},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: long, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
		if _, err := cs.CoreV1().Pods(ns).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		sample := strings.Replace(nsMetric(ns, name, time.Second, "1", "1Mi"), `"name":"c"`, `"name":"`+long+`"`, 1)
		d.metricsRead = func(context.Context, string, string) ([]byte, error) { return metricsList(sample), nil }
		var st types.RunUsageState
		var once float64
		for i := range 2 {
			got, err := d.SampleUsage(context.Background(), []string{name})
			if err != nil {
				t.Fatal(err)
			}
			if u := got[name]; !u.Complete || len(u.Parts) != 1 {
				t.Fatalf("a %d-byte key: reading = %+v, want one part and Complete", keyLen, u)
			}
			st = runusage.Apply(st, got[name], time.Now().Add(-time.Hour), time.Now(), runusage.SampleInterval)
			if i == 0 {
				once = st.CPUSeconds
			}
		}
		if once <= 0 || st.CPUSeconds != once || len(st.Counters) != 1 {
			t.Errorf("a %d-byte key: %v CPU seconds after one sample, %v after the same one again (%d counters)", keyLen, once, st.CPUSeconds, len(st.Counters))
		}
	}
}

// The longest valid namespace, pod and container names still make keys the accumulator takes, a different one for
// each container; a key that already fits is left as it is.
func TestUsageInstance_LongNamesStayValidAndDistinct(t *testing.T) {
	ns, pod := strings.Repeat("n", 63), strings.Repeat("p", 63)
	a, b := usageInstance(ns, pod, strings.Repeat("c", 39)+"a"), usageInstance(ns, pod, strings.Repeat("c", 39)+"b")
	if !runusage.ValidInstance(a) || !runusage.ValidInstance(b) || a == b {
		t.Errorf("long keys %q and %q, want two valid, distinct ones", a, b)
	}
	if got := usageInstance("ns", "pod", "c"); got != "ns/pod/c" {
		t.Errorf("a short key = %q", got)
	}
}
