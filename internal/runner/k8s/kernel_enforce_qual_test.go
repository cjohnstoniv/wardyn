// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s && tetragonqual

package k8s

// The kernel.enforce qualification: a real kind cluster with Tetragon, on the hosted runner's kernel
// (scripts/kind-tetragon-enforce-qual.sh runs it; lane-check.yml tetragon-qual and nightly.yml run the script). It uses
// the driver's own policy, sentinel, init check and agent wrapper, never copies of them, and proves for each piece:
// the outcome in the selected pod, and a neighbouring pod in the same namespace unaffected.
//
//   - attach: the init check passes only once the policy enforces (the pod reaches Running);
//   - "direct loader exec denied": a glibc and a musl loader exec refused with EPERM in the selected pod, run in the
//     neighbour; recorded as kernel.enforce.blocked through the real ingest mapper; the sentinel's denial posts nothing;
//   - sensor loss: deleting the policy, and restarting Tetragon on the node, each stop a wrapped agent (exit 99).
//
// Every check writes one line to $QUAL_EVIDENCE_DIR/checks.txt ("PASS name" or "FAIL name: why").

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

const qualNS = "wardyn-qual"

type qualRig struct {
	t        *testing.T
	d        *Driver
	cs       kubernetes.Interface
	dyn      dynamic.Interface
	evidence *os.File
	failed   bool
}

func (q *qualRig) check(name string, err error) {
	q.t.Helper()
	line := "PASS " + name
	if err != nil {
		line = "FAIL " + name + ": " + err.Error()
		q.failed = true
		q.t.Error(line)
	}
	fmt.Fprintln(q.evidence, line)
	q.t.Log(line)
}

func TestTetragonEnforceQual(t *testing.T) {
	for _, v := range []string{"QUAL_GLIBC_IMAGE", "QUAL_MUSL_IMAGE", "QUAL_VERIFIER_IMAGE", "QUAL_EVIDENCE_DIR", "QUAL_TETRAGON_NAMESPACE"} {
		if os.Getenv(v) == "" {
			t.Fatalf("%s is unset: run scripts/kind-tetragon-enforce-qual.sh", v)
		}
	}
	cfg, err := loadRestConfig()
	if err != nil {
		t.Fatal(err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := os.Create(filepath.Join(os.Getenv("QUAL_EVIDENCE_DIR"), "checks.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	q := &qualRig{t: t, d: &Driver{clientset: cs, restConfig: cfg, enforceDyn: dyn,
		cfg: Config{KernelEnforce: true, ProxyImage: os.Getenv("QUAL_VERIFIER_IMAGE")}}, cs: cs, dyn: dyn, evidence: ev}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()
	if _, err := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: qualNS}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	shIdle := []string{"sh", "-c", "sleep 3600"}
	neighbour := q.neighbourPod(ctx, os.Getenv("QUAL_GLIBC_IMAGE"))
	glibc := q.targetPod(ctx, "glibc", os.Getenv("QUAL_GLIBC_IMAGE"), shIdle)
	musl := q.targetPod(ctx, "musl", os.Getenv("QUAL_MUSL_IMAGE"), shIdle)
	// An image with no shell at all: the verifier image, whose /agent is the qualification's agent.
	noshell := q.targetPod(ctx, "noshell", os.Getenv("QUAL_VERIFIER_IMAGE"), []string{"/agent", "idle"})
	if glibc == nil || musl == nil || noshell == nil || neighbour == nil {
		t.Fatal("a qualification pod did not start; see checks.txt")
	}

	// "direct loader exec denied", in each selected pod and not in the neighbour.
	q.check("loader-denied-glibc", q.wantDenied(ctx, glibc, "/lib64/ld-linux-x86-64.so.2 /bin/true"))
	q.check("loader-denied-musl", q.wantDenied(ctx, musl, "/lib/ld-musl-x86_64.so.1 /bin/true"))
	q.check("neighbour-loader-runs", q.wantRuns(ctx, neighbour, "/lib64/ld-linux-x86-64.so.2 /bin/true"))
	q.check("neighbour-sentinel-runs", q.wantRuns(ctx, neighbour, enforceSentinelDir+"/"+groundtruth.EnforceSentinelName))
	q.check("selected-plain-exec-runs", q.wantRuns(ctx, glibc, "/bin/true"))

	// The run's own proxy, a pod of the same run under the proxy component, is not selected.
	if proxy := q.sameRunProxyPod(ctx, glibc); proxy != nil {
		q.check("same-run-proxy-loader-runs", q.wantRuns(ctx, proxy, "/lib64/ld-linux-x86-64.so.2 /bin/true"))
		q.check("same-run-proxy-sentinel-runs", q.wantRuns(ctx, proxy, enforceSentinelPath))
	}

	// The ingest's mapping, on Tetragon's real export.
	q.check("recorded-blocked", q.recorded(ctx, glibc))

	// Sensor loss: the policy deleted, then Tetragon restarted, each stop a gated agent.
	// The glibc agent first tries to stop its gate (PID 1 of its container) and kills every other process it can
	// see, as an agent could a watchdog of its own; the no-shell agent runs a descendant; the musl agent just runs.
	deletePolicy := func(pod *corev1.Pod) func() error {
		return func() error {
			return dyn.Resource(tracingPoliciesNamespacedGVR).Namespace(qualNS).Delete(ctx, groundtruth.EnforcePolicyPrefix+pod.Labels[labelRun], metav1.DeleteOptions{})
		}
	}
	q.check("loss-policy-deleted-after-agent-attacks-stops-agent", q.lossStopsAgent(ctx, glibc, "agent-1", []string{"sh", "-c", qualAttackingAgent}, deletePolicy(glibc)))
	q.check("loss-policy-deleted-runner-deletes-pod", q.runnerTearsDown(ctx, glibc))
	q.check("loss-policy-deleted-noshell-descendant-stops-agent", q.lossStopsAgent(ctx, noshell, "agent-1", []string{"/agent"}, deletePolicy(noshell)))
	q.check("loss-tetragon-restart-stops-agent", q.lossStopsAgent(ctx, musl, "agent-1", []string{"sh", "-c", "echo agent-started; exec sleep 600"}, func() error {
		return q.restartTetragon(ctx, musl.Spec.NodeName)
	}))
	if q.failed {
		t.Fatal("the qualification did not pass")
	}
}

// targetPod is a selected pod: the driver's enforceAgentPod and attachEnforcePolicy, after its Secret.
func (q *qualRig) targetPod(ctx context.Context, name, image string, mainCmd []string) *corev1.Pod {
	runID := uuid.New()
	spec := runner.SandboxSpec{RunID: runID, Image: image, KernelEnforce: true, Resources: runner.Resources{CPUMillis: 100, MemoryMiB: 64}}
	if err := q.sentinelSecret(ctx, runID); err != nil {
		q.check("target-"+name+"-secret", err)
		return nil
	}
	pod := q.d.enforceAgentPod(q.basePod(runID, image, mainCmd), spec)
	created, err := q.cs.CoreV1().Pods(qualNS).Create(ctx, pod, metav1.CreateOptions{})
	if err == nil {
		err = q.d.attachEnforcePolicy(ctx, spec, created)
	}
	if err == nil {
		created, err = q.waitRunning(ctx, pod.Name)
	}
	q.check("attach-confirmed-"+name, err)
	if err != nil {
		return nil
	}
	return created
}

// neighbourPod is in the same namespace with the same sentinel mount, under another run's labels, with no policy.
func (q *qualRig) neighbourPod(ctx context.Context, image string) *corev1.Pod {
	runID := uuid.New()
	if err := q.sentinelSecret(ctx, runID); err != nil {
		q.check("neighbour-secret", err)
		return nil
	}
	pod := q.d.enforceAgentPod(q.basePod(runID, image, []string{"sh", "-c", "sleep 3600"}), runner.SandboxSpec{RunID: runID, Image: image, KernelEnforce: true})
	pod.Spec.InitContainers = nil // no check: nothing selects this pod
	if _, err := q.cs.CoreV1().Pods(qualNS).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		q.check("neighbour-start", err)
		return nil
	}
	got, err := q.waitRunning(ctx, pod.Name)
	q.check("neighbour-start", err)
	return got
}

// sameRunProxyPod is a pod of target's run under the proxy component, with the run's sentinel mounted: the run's
// policy selects only its agent pod, so nothing here is denied.
func (q *qualRig) sameRunProxyPod(ctx context.Context, target *corev1.Pod) *corev1.Pod {
	runID, _ := uuid.Parse(target.Labels[labelRun])
	pod := q.basePod(runID, target.Spec.Containers[0].Image, []string{"sh", "-c", "sleep 3600"})
	pod.Name, pod.Labels = "wardyn-proxy-qual", wardynLabels(runID, componentProxy, nil)
	pod.Spec.Volumes = target.Spec.Volumes
	pod.Spec.Containers[0].VolumeMounts = target.Spec.Containers[0].VolumeMounts
	if _, err := q.cs.CoreV1().Pods(qualNS).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		q.check("same-run-proxy-start", err)
		return nil
	}
	got, err := q.waitRunning(ctx, pod.Name)
	q.check("same-run-proxy-start", err)
	return got
}

// runnerTearsDown reads pod after its policy was deleted, as Wait does, and wants the runner to report the loss and
// delete the pod.
func (q *qualRig) runnerTearsDown(ctx context.Context, pod *corev1.Pod) error {
	// The policy is deleted here too, so this check stands on its own when the check before it failed early.
	err := q.dyn.Resource(tracingPoliciesNamespacedGVR).Namespace(qualNS).Delete(ctx, groundtruth.EnforcePolicyPrefix+pod.Labels[labelRun], metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	live, err := q.cs.CoreV1().Pods(qualNS).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if code, lost, err := q.d.enforceLost(ctx, qualNS, live); err != nil || !lost || code != 99 {
		return fmt.Errorf("enforceLost = %d, %v, %v; want 99, true", code, lost, err)
	}
	// Only NotFound or a different pod under the name is the delete; any other read error proves nothing.
	var firstErr error
	for i := 0; i < 30; i++ {
		got, err := q.cs.CoreV1().Pods(qualNS).Get(ctx, pod.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || err == nil && got.UID != live.UID {
			return nil
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("pod %s still exists 60s after the runner's delete (first read error: %v)", pod.Name, firstErr)
}

func (q *qualRig) basePod(runID uuid.UUID, image string, cmd []string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: agentPodName(runID), Namespace: qualNS, Labels: wardynLabels(runID, componentAgent, nil)},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: boolPtr(false),
			Containers: []corev1.Container{{
				Name: mainContainerName, Image: image, ImagePullPolicy: corev1.PullNever,
				Command: cmd, SecurityContext: agentSecurityContext(),
			}},
		},
	}
}

func (q *qualRig) sentinelSecret(ctx context.Context, runID uuid.UUID) error {
	data := addEnforceSentinel(nil, runner.SandboxSpec{KernelEnforce: true})
	_, err := q.cs.CoreV1().Secrets(qualNS).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName(runID), Namespace: qualNS}, Data: data}, metav1.CreateOptions{})
	return err
}

func (q *qualRig) waitRunning(ctx context.Context, name string) (*corev1.Pod, error) {
	deadline := time.Now().Add(4 * time.Minute)
	for time.Now().Before(deadline) {
		pod, err := q.cs.CoreV1().Pods(qualNS).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		for _, s := range pod.Status.InitContainerStatuses {
			if t := s.State.Terminated; t != nil && t.ExitCode != 0 {
				return nil, fmt.Errorf("init %s exited %d: %s", s.Name, t.ExitCode, strings.TrimSpace(t.Message))
			}
		}
		for _, s := range pod.Status.ContainerStatuses {
			if s.Name == mainContainerName && s.State.Running != nil {
				return pod, nil
			}
		}
		time.Sleep(2 * time.Second)
	}
	return nil, fmt.Errorf("pod %s not Running within 4m", name)
}

// sh runs a shell line in the pod's main container and returns its combined output with the line's status appended.
func (q *qualRig) sh(ctx context.Context, pod *corev1.Pod, line string) (string, error) {
	ex, err := q.d.newExecutor(qualNS, pod.Name, mainContainerName, []string{"sh", "-c", line + ` 2>&1; echo "rc=$?"`}, false, false)
	if err != nil {
		return "", err
	}
	var out, errb bytes.Buffer
	if err := ex.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &out, Stderr: &errb}); err != nil {
		return out.String() + errb.String(), err
	}
	return out.String() + errb.String(), nil
}

func (q *qualRig) wantDenied(ctx context.Context, pod *corev1.Pod, line string) error {
	out, err := q.sh(ctx, pod, line)
	if err != nil {
		return fmt.Errorf("exec: %w (%s)", err, out)
	}
	if !strings.Contains(out, "rc=126") || !strings.Contains(out, "not permitted") {
		return fmt.Errorf("want status 126 and EPERM, got %q", strings.TrimSpace(out))
	}
	return nil
}

func (q *qualRig) wantRuns(ctx context.Context, pod *corev1.Pod, line string) error {
	out, err := q.sh(ctx, pod, line)
	if err != nil {
		return fmt.Errorf("exec: %w (%s)", err, out)
	}
	if !strings.Contains(out, "rc=0") {
		return fmt.Errorf("want status 0, got %q", strings.TrimSpace(out))
	}
	return nil
}

type qualCorrelator map[string]uuid.UUID

func (c qualCorrelator) RunForContainer(string) (uuid.UUID, bool) { return uuid.Nil, false }
func (c qualCorrelator) RunForPod(ns, name, _ string) (uuid.UUID, bool) {
	id, ok := c[ns+"/"+name]
	return id, ok
}

// recorded reads Tetragon's export on the pod's node and maps it with the ingest's own mapper: the loader denial is
// a kernel.enforce.blocked on the run, and no event of the policy names the sentinel (its denial posts nothing).
func (q *qualRig) recorded(ctx context.Context, pod *corev1.Pod) error {
	runID := uuid.MustParse(pod.Labels[labelRun])
	mapper := groundtruth.NewMapper(qualCorrelator{qualNS + "/" + pod.Name: runID})
	var lines []string
	seen := map[string]int{}
	// The evidence keeps what was read, from the Tetragon pod's live export-stdout log (not the script's dump), and
	// every action the ingest mapped from it, so a miss can be read back.
	defer func() {
		fmt.Fprintf(q.evidence, "recorded-blocked: export lines read: %d; mapped actions: %v\n", len(lines), seen)
		_ = os.WriteFile(filepath.Join(os.Getenv("QUAL_EVIDENCE_DIR"), "export-read.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
	}()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		if lines, err = q.exportLines(ctx, pod.Spec.NodeName); err != nil {
			return err
		}
		clear(seen)
		blocked := false
		for _, l := range lines {
			// The sentinel's denial posts nothing (NoPost): only an enforcement event naming it is wrong. Its exec
			// where it is not denied (the neighbour, a container before its attach) is ordinary exec telemetry.
			if strings.Contains(l, `"process_kprobe"`) && strings.Contains(l, groundtruth.EnforceSentinelName) {
				return fmt.Errorf("the export carries an enforcement event for the sentinel: %s", l)
			}
			e, ok := mapper.MapLine([]byte(l))
			if !ok {
				continue
			}
			seen[e.Action]++
			enforcement := e.Action == groundtruth.ActionEnforceBlocked || e.Action == groundtruth.ActionEnforceKilledAfter
			if enforcement && strings.Contains(e.Target, groundtruth.EnforceSentinelName) {
				return fmt.Errorf("the ingest recorded the sentinel as %s: %s", e.Action, l)
			}
			if e.Action == groundtruth.ActionEnforceBlocked && e.RunID != nil && *e.RunID == runID && strings.HasSuffix(e.Target, "/ld-linux-x86-64.so.2") {
				blocked = true
			}
		}
		if blocked {
			return nil
		}
		time.Sleep(5 * time.Second)
	}
	return fmt.Errorf("no kernel.enforce.blocked for run %s with target .../ld-linux-x86-64.so.2 in the export within 90s", runID)
}

func (q *qualRig) tetragonPod(ctx context.Context, node string) (*corev1.Pod, error) {
	pods, err := q.cs.CoreV1().Pods(os.Getenv("QUAL_TETRAGON_NAMESPACE")).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/name=tetragon", FieldSelector: "spec.nodeName=" + node,
	})
	if err != nil {
		return nil, err
	}
	if len(pods.Items) != 1 {
		return nil, fmt.Errorf("%d Tetragon pods on node %s, want 1", len(pods.Items), node)
	}
	return &pods.Items[0], nil
}

func (q *qualRig) exportLines(ctx context.Context, node string) ([]string, error) {
	tp, err := q.tetragonPod(ctx, node)
	if err != nil {
		return nil, err
	}
	raw, err := q.cs.CoreV1().Pods(tp.Namespace).GetLogs(tp.Name, &corev1.PodLogOptions{Container: "export-stdout"}).DoRaw(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the export: %w", err)
	}
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 1<<20), 1<<24)
	for sc.Scan() {
		// Only the policy's own events: the sentinel's exec, run unenforced in the neighbour and before the attach,
		// rightly appears as a process_exec.
		if l := sc.Text(); strings.Contains(l, groundtruth.EnforcePolicyPrefix) {
			out = append(out, l)
		}
	}
	return out, sc.Err()
}

func (q *qualRig) restartTetragon(ctx context.Context, node string) error {
	tp, err := q.tetragonPod(ctx, node)
	if err != nil {
		return err
	}
	return q.cs.CoreV1().Pods(tp.Namespace).Delete(ctx, tp.Name, metav1.DeleteOptions{})
}

// qualAttackingAgent goes into a container's command, where Kubernetes reads $$ as an escaped $: the shell's own $$
// is written $$$$. It says what PID 1 is and who it is, sends KILL and STOP to PID 1 (the gate) and KILL to every
// other process but itself, then says it started and sleeps.
const qualAttackingAgent = `echo "pid1=$(cat /proc/1/comm) self=$$$$ ppid=$PPID"; kill -KILL 1; kill -STOP 1; for p in /proc/[0-9]*; do q=${p#/proc/}; ` +
	`[ "$q" = $$$$ ] || [ "$q" = 1 ] || kill -KILL "$q" 2>/dev/null; done; echo agent-started; exec sleep 600`

// lossStopsAgent starts a gated agent (the driver's enforceCmd) in an ephemeral container, as Exec does, waits for
// it to run, applies loss, and wants the container to exit 99 within 60s.
func (q *qualRig) lossStopsAgent(ctx context.Context, pod *corev1.Pod, name string, agent []string, loss func() error) error {
	live, err := q.cs.CoreV1().Pods(qualNS).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	live.Spec.EphemeralContainers = append(live.Spec.EphemeralContainers, corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
		Name: name, Image: live.Spec.Containers[0].Image, ImagePullPolicy: corev1.PullNever,
		Command:         enforceCmd(agent),
		VolumeMounts:    live.Spec.Containers[0].VolumeMounts,
		SecurityContext: agentSecurityContext(),
	}})
	if _, err := q.cs.CoreV1().Pods(qualNS).UpdateEphemeralContainers(ctx, pod.Name, live, metav1.UpdateOptions{}); err != nil {
		return err
	}
	state := func() (*corev1.ContainerState, error) {
		p, err := q.cs.CoreV1().Pods(qualNS).Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		for _, s := range p.Status.EphemeralContainerStatuses {
			if s.Name == name {
				return &s.State, nil
			}
		}
		return &corev1.ContainerState{}, nil
	}
	running, logs := false, ""
	for i := 0; i < 60 && !running; i++ {
		s, err := state()
		if err != nil {
			return err
		}
		if s.Terminated != nil {
			return fmt.Errorf("the gated agent ended before the loss: exit %d, reason %s %s; its log: %s", s.Terminated.ExitCode, s.Terminated.Reason,
				s.Terminated.Message, q.containerLog(ctx, pod, name))
		}
		if s.Running != nil {
			raw, _ := q.cs.CoreV1().Pods(qualNS).GetLogs(pod.Name, &corev1.PodLogOptions{Container: name}).DoRaw(ctx)
			logs = string(raw)
			running = strings.Contains(logs, "agent-started")
		}
		time.Sleep(2 * time.Second)
	}
	if !running {
		return fmt.Errorf("the gated agent never started (its attach check did not pass)")
	}
	if strings.Contains(logs, "self=") && !regexp.MustCompile(`self=[0-9]+ `).MatchString(logs) {
		return fmt.Errorf("the agent's own pid did not reach its command (an escaping fault): %s", strings.TrimSpace(logs))
	}
	if err := loss(); err != nil {
		return fmt.Errorf("apply the loss: %w", err)
	}
	for i := 0; i < 30; i++ {
		s, err := state()
		if err != nil {
			return err
		}
		if t := s.Terminated; t != nil {
			if t.ExitCode != 99 {
				return fmt.Errorf("the gated agent exited %d (reason %s), want 99; its log: %s", t.ExitCode, t.Reason, q.containerLog(ctx, pod, name))
			}
			return nil
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("the gated agent still runs 60s after the loss")
}

// containerLog is one container's log, its last 2 KiB, for a failure's evidence.
func (q *qualRig) containerLog(ctx context.Context, pod *corev1.Pod, container string) string {
	b, err := q.cs.CoreV1().Pods(qualNS).GetLogs(pod.Name, &corev1.PodLogOptions{Container: container}).DoRaw(ctx)
	if err != nil {
		return "(unreadable: " + err.Error() + ")"
	}
	if len(b) > 2048 {
		b = b[len(b)-2048:]
	}
	return strings.TrimSpace(string(b))
}
