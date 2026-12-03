// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k6_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/k8s"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The drives case runs after TestK6 with the runnerd release upgraded to drives.enabled=true. The script seeds a
// static PersistentVolume and a ReadOnlyMany claim in the runs namespace (K6_DRIVE_CLAIM, holding the file
// K6_DRIVE_SEED_FILE with the text K6_DRIVE_SEED) and holds runnerd at 0 replicas, as TestK6 does: this suite drives
// the Driver in process under runnerd's own token.

const driveClaimResource = "persistentvolumeclaims"

// drivesEnv is TestK6's harness without its cases: the clients, the fake organisation and the scheduling nodes.
func drivesEnv(t *testing.T) *env {
	t.Helper()
	adminCfg, err := clientcmd.BuildConfigFromFlags("", must(t, "K6_ADMIN_KUBECONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	saCfg, err := clientcmd.BuildConfigFromFlags("", must(t, "KUBECONFIG"))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{
		admin: kubernetes.NewForConfigOrDie(adminCfg), sa: kubernetes.NewForConfigOrDie(saCfg),
		runsNS: must(t, "K6_RUNS_NS"), extraNS: must(t, "K6_EXTRA_RUNS_NS"), ownNS: must(t, "K6_OWN_NS"), saName: must(t, "K6_SA"),
		runnerID: must(t, "K6_RUNNER_ID"), relayIP: must(t, "K6_RELAY_IP"), orgURL: must(t, "K6_ORG_URL"),
		proxyImage: must(t, "WARDYN_PROXY_IMAGE"), agentImage: must(t, "K6_AGENT_IMAGE"),
		arch:  must(t, "K6_ARCH"),
		store: newStore(), fences: newFences(),
	}
	orgU, err := url.Parse(e.orgURL)
	if err != nil {
		t.Fatalf("K6_ORG_URL: %v", err)
	}
	e.cp = newFakeControlPlane(t, orgU.Hostname(), must(t, "K6_APISERVER"))
	if err := json.Unmarshal([]byte(must(t, "K6_RUNNERD_SELECTOR")), &e.peerLabels); err != nil {
		t.Fatalf("K6_RUNNERD_SELECTOR: %v", err)
	}
	e.sink = newFakeSink(t, e.cp.ip)
	nodes, err := e.admin.CoreV1().Nodes().List(bg, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var workers []string
	for _, n := range nodes.Items {
		e.nodes = append(e.nodes, n.Name)
		if _, cp := n.Labels["node-role.kubernetes.io/control-plane"]; !cp {
			workers = append(workers, n.Name)
		}
	}
	sort.Strings(workers)
	if len(workers) < 2 {
		t.Fatalf("the suite needs two worker nodes, found %v", workers)
	}
	e.pin, e.other = workers[0], workers[1]
	return e
}

// drivesDriver is e.newDriver with the runner's drives switch set as the chart's drives.enabled sets it.
func (e *env) drivesDriver(t *testing.T, drives bool) *k8s.Driver {
	t.Helper()
	e.setSched(t, e.pin)
	e.cordon(t, e.pin, false)
	hd, err := k8s.NewHardDeny("cluster.local", []string{e.relayIP}, nil)
	if err != nil {
		t.Fatal(err)
	}
	d, err := k8s.NewRunner(substrate.Deps{ProxyImage: e.proxyImage}, func(c *k8s.Config) {
		c.Namespaces = []string{e.runsNS}
		c.RunnerID = e.runnerID
		c.Drives = drives
		c.ControlPlaneRelay = func(u *url.URL) (string, error) {
			if u.Port() != "8443" {
				return "", fmt.Errorf("relay_port_mismatch: the control-plane URL uses port %q and the relay Service exposes 8443", u.Port())
			}
			return e.cp.ip, nil
		}
		c.RunnerdPeer = &k8s.RunnerdPeer{Namespace: e.ownNS, PodLabels: e.peerLabels, RelayPort: 8443, SinkPort: 8444}
		c.Evidence = e.store.view(nil)
		c.Fence = e.fences.fence
		c.IPFenced = e.fences.fenced
		c.Sink = e.sink
		c.HardDeny = hd
		c.ReadNodes = true
		c.Arch = e.arch
		c.Unfence = e.fences.unfence
		c.StartTimeout = 90 * time.Second
		c.SandboxPlacement = fmt.Sprintf(`{"nodeSelector":{%q:"on"}}`, schedLabel)
	})
	if err != nil {
		t.Fatalf("k8s.NewRunner (drives %v) under the rendered Role: %v", drives, err)
	}
	return d
}

// keptDrive is the mount the control plane sends for a drive kept on this runner: the seeded static claim, in ns.
func (e *env) keptDrive(t *testing.T, claim, ns string) types.DriveMount {
	t.Helper()
	self, err := uuid.Parse(e.runnerID)
	if err != nil {
		t.Fatalf("K6_RUNNER_ID %q: %v", e.runnerID, err)
	}
	return types.DriveMount{
		DriveID: uuid.New(), Backend: types.DriveBackendK8sPVCStatic, ObjectName: claim, DriveName: "k6-drive", HomeName: "k6",
		Target: runner.SharedRoot + "/k6-drive", ReadOnly: true, Team: true, RunnerID: &self, Namespace: ns,
	}
}

// driveRun is a small run carrying drives.
func (e *env) driveRun(id uuid.UUID, drives ...types.DriveMount) runner.SandboxSpec {
	sp := e.spec(id)
	// The case proves what the claim does, not capacity: request a sliver of a CI-sized kind worker.
	sp.Resources = runner.Resources{CPURequestMillis: 100, MemoryRequestMiB: 256}
	sp.Drives = drives
	return sp
}

// canGetClaims asks runnerd's token whether it may get a claim in the runs namespace.
func (e *env) canGetClaims(t *testing.T) bool {
	t.Helper()
	r, err := e.sa.AuthorizationV1().SelfSubjectAccessReviews().Create(bg, &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: e.runsNS, Verb: "get", Resource: driveClaimResource}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("SSAR get %s in %s: %v", driveClaimResource, e.runsNS, err)
	}
	return r.Status.Allowed
}

// waitClaimAccess waits for the authorizer to show runnerd's claim access as want.
func (e *env) waitClaimAccess(t *testing.T, want bool) {
	t.Helper()
	if err := poll(bg, time.Minute, func(context.Context) (bool, error) { return e.canGetClaims(t) == want, nil }); err != nil {
		t.Fatalf("runnerd's get %s in %s did not become %v within a minute", driveClaimResource, e.runsNS, want)
	}
}

// withClaimAccessWithheld removes the persistentvolumeclaims rule from the runs-namespace Role while fn runs, which
// is the default render's Role, and puts it back after.
func (e *env) withClaimAccessWithheld(t *testing.T, fn func()) {
	t.Helper()
	roles, err := e.admin.RbacV1().Roles(e.runsNS).List(bg, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	isClaimRule := func(r rbacv1.PolicyRule) bool { return slices.Contains(r.Resources, driveClaimResource) }
	var role *rbacv1.Role
	for i := range roles.Items {
		if slices.ContainsFunc(roles.Items[i].Rules, isClaimRule) {
			role = &roles.Items[i]
		}
	}
	if role == nil {
		t.Fatalf("no Role in %s grants %s: drives.enabled did not reach the chart's Role", e.runsNS, driveClaimResource)
	}
	orig := slices.Clone(role.Rules)
	role.Rules = slices.DeleteFunc(slices.Clone(role.Rules), isClaimRule)
	if _, err := e.admin.RbacV1().Roles(e.runsNS).Update(bg, role, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("withholding the claim rule from Role %s: %v", role.Name, err)
	}
	defer func() {
		cur, err := e.admin.RbacV1().Roles(e.runsNS).Get(bg, role.Name, metav1.GetOptions{})
		if err == nil {
			cur.Rules = orig
			_, err = e.admin.RbacV1().Roles(e.runsNS).Update(bg, cur, metav1.UpdateOptions{})
		}
		if err != nil {
			t.Errorf("restoring Role %s: %v: later cases and the release no longer match the chart", role.Name, err)
			return
		}
		e.waitClaimAccess(t, true)
	}()
	e.waitClaimAccess(t, false)
	fn()
}

// caseDriveKeptReadOnly (K-A): a drive kept on this runner mounts its claim read-only, and a write fails.
func caseDriveKeptReadOnly(t *testing.T, e *env, d *k8s.Driver, claim string) {
	seedFile, seed := must(t, "K6_DRIVE_SEED_FILE"), must(t, "K6_DRIVE_SEED")
	m := e.keptDrive(t, claim, e.runsNS)
	id := uuid.New()
	e.cleanupRun(t, id)
	e.setSched(t, e.pin)
	ctx, cancel := context.WithTimeout(bg, createWait)
	_, err := d.CreateSandbox(ctx, e.driveRun(id, m))
	cancel()
	if err != nil {
		t.Fatalf("CreateSandbox with the drive kept here: %v", err)
	}
	pod, err := e.admin.CoreV1().Pods(e.runsNS).Get(bg, ref(id), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var volumeRO bool
	for _, v := range pod.Spec.Volumes {
		if c := v.PersistentVolumeClaim; c != nil && c.ClaimName == claim {
			volumeRO = c.ReadOnly
		}
	}
	if !volumeRO {
		t.Errorf("the pod's claim volume is not ReadOnly: %+v", pod.Spec.Volumes)
	}
	if out, code := keptExec(t, d, id, "cat", m.Target+"/"+seedFile); code != 0 || strings.TrimSpace(out) != seed {
		t.Errorf("reading the seeded file: exit %d, output %q, want %q", code, out, seed)
	}
	if out, code := keptExec(t, d, id, "sh", "-c", "echo changed >"+m.Target+"/"+seedFile); code == 0 {
		t.Errorf("a write to the read-only claim succeeded: %q", out)
	}
	if out, code := keptExec(t, d, id, "sh", "-c", "touch "+m.Target+"/new-file"); code == 0 {
		t.Errorf("creating a file on the read-only claim succeeded: %q", out)
	}
	if out, _ := keptExec(t, d, id, "cat", m.Target+"/"+seedFile); strings.TrimSpace(out) != seed {
		t.Errorf("the seeded file changed after the refused writes: %q", out)
	}
	note(t, "claim %s read at %s; volume and mount read-only; an overwrite and a create both refused", claim, m.Target)
	if err := d.StopSandbox(bg, ref(id)); err != nil {
		t.Fatalf("StopSandbox: %v", err)
	}
	e.waitRunGone(t, id, goneWait)
}

// caseDriveNamedClaimWithoutAccess (K-B) pins residual R18: with only runnerd's token and no claim access at all
// (the default render), a bare pod naming a claim in the runs namespace is admitted. Kubernetes checks no
// permission on a claim a pod names, so the namespace is the boundary, not the Role. A pod can name only a
// claim in its own namespace: PersistentVolumeClaimVolumeSource has no namespace field.
func caseDriveNamedClaimWithoutAccess(t *testing.T, e *env, claim string) {
	e.withClaimAccessWithheld(t, func() {
		name := "k6-claim-probe-" + short()
		p := e.testPod(name, "", nil, "sleep 5")
		p.Spec.Volumes = []corev1.Volume{{Name: "claim", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim, ReadOnly: true}}}}
		p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "claim", MountPath: "/claim", ReadOnly: true}}
		e.dropTestPod(t, name)
		if _, err := e.sa.CoreV1().Pods(e.runsNS).Create(bg, p, metav1.CreateOptions{}); err != nil {
			t.Fatalf("R18 changed: a pod naming claim %s was refused under runnerd's token with no claim access: %v", claim, err)
		}
	})
	note(t, "runnerd's token has no claim access here, and a pod naming %s in %s was still admitted", claim, e.runsNS)
}

// caseDriveRefusedBeforeAnyPod (K-C): a drive naming another served namespace, and a managed drive, are
// refused before the run creates anything.
func caseDriveRefusedBeforeAnyPod(t *testing.T, e *env, d *k8s.Driver, claim string) {
	managed := e.keptDrive(t, "wardyn-drive-"+strings.Repeat("a", 32)+"-d-"+strings.Repeat("b", 20), e.runsNS)
	managed.Backend, managed.Target, managed.ReadOnly, managed.Team, managed.SizeMiB = types.DriveBackendK8sPVC, runner.DrivesRoot+"/k6-managed", false, false, 64
	for _, c := range []struct {
		name  string
		mount types.DriveMount
	}{
		{"a drive kept in another served namespace", e.keptDrive(t, claim, e.extraNS)},
		{"a managed drive", managed},
	} {
		id := uuid.New()
		e.cleanupRun(t, id)
		_, err := d.CreateSandbox(bg, e.driveRun(id, c.mount))
		if err == nil || !strings.Contains(err.Error(), "not kept on this runner") {
			t.Errorf("%s: CreateSandbox = %v, want the refusal that it is not kept on this runner", c.name, err)
		}
		for _, ns := range []string{e.runsNS, e.extraNS} {
			if gone, left := e.runGoneIn(bg, ns, id); !gone {
				t.Errorf("%s: the refused run left objects in %s: %s", c.name, ns, left)
			}
		}
	}
	note(t, "a drive kept in %s and a managed drive both refused with nothing created", e.extraNS)
}

// caseDriveBootAccess (K-D): boot's access review passes with the rule, and with it withheld refuses naming
// persistentvolumeclaims:get; a runner with drives off asks for no claim access.
func caseDriveBootAccess(t *testing.T, e *env, on, off *k8s.Driver) {
	if err := on.CheckRunnerAccess(bg, e.ownNS); err != nil {
		t.Errorf("CheckRunnerAccess with drives on and the rule rendered: %v", err)
	}
	e.withClaimAccessWithheld(t, func() {
		err := on.CheckRunnerAccess(bg, e.ownNS)
		want := e.runsNS + "/" + driveClaimResource + ":get"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("CheckRunnerAccess with drives on and the rule withheld = %v, want a refusal naming %s", err, want)
		}
		if err := off.CheckRunnerAccess(bg, e.ownNS); err != nil {
			t.Errorf("CheckRunnerAccess with drives off asked for claim access: %v", err)
		}
	})
	note(t, "boot review passes with %s:get, refuses naming it without, and drives off asks for none", driveClaimResource)
}

func TestK6Drives(t *testing.T) {
	if os.Getenv("WARDYN_TEST_K6") != "1" {
		t.Skip("WARDYN_TEST_K6=1 not set; run scripts/k6-kind-conformance.sh")
	}
	e := drivesEnv(t)
	claim := must(t, "K6_DRIVE_CLAIM")
	on, off := e.drivesDriver(t, true), e.drivesDriver(t, false)

	var results []string
	kase := func(name string, fn func(t *testing.T)) {
		var status, detail string
		t.Run(name, func(t *testing.T) {
			// A run a case leaves fenced keeps its proxy IP refused for the rest of the suite (see TestK6).
			t.Cleanup(func() {
				if ips := e.fences.held(); len(ips) > 0 {
					reserveIPs(t, k6FencedIP, ips)
				}
			})
			defer func() {
				if ids := e.runs.take(); t.Failed() {
					e.dump(t, ids)
				}
			}()
			defer func() {
				detail = notes(t)
				switch {
				case t.Failed():
					status = "FAIL"
				case t.Skipped():
					status = skipStatus(t)
				default:
					status = "PASS"
				}
			}()
			fn(t)
		})
		results = append(results, fmt.Sprintf("K6-CASE\t%s\t%s\t%s", name, status, detail))
	}
	kase("k-a-kept-claim-read-only", func(t *testing.T) { caseDriveKeptReadOnly(t, e, on, claim) })
	kase("k-b-named-claim-needs-no-claim-access", func(t *testing.T) { caseDriveNamedClaimWithoutAccess(t, e, claim) })
	kase("k-c-refused-before-any-pod", func(t *testing.T) { caseDriveRefusedBeforeAnyPod(t, e, on, claim) })
	kase("k-d-boot-access-review", func(t *testing.T) { caseDriveBootAccess(t, e, on, off) })
	for _, r := range results {
		fmt.Println(r)
	}
}
