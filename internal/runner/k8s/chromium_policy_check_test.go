// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

var (
	testChromiumPolicy  = runner.ManagedFile{Path: runner.ChromiumPolicyFile, Mode: 0o644, Content: []byte(`{"ExtensionInstallBlocklist":["*"]}`)}
	testDeliveredSecret = runner.ManagedFile{Path: runner.ComponentSecretDir + "/api-token", Mode: runner.ComponentSecretFileMode, AgentOwned: true, Content: []byte("tok")}
)

// assertChromiumPolicyCheck checks that pod's init containers are want, in order, and that the
// image check, when it is there, runs spec's image as the agent with nothing of the run, under the
// agent's own hardening and resources.
func assertChromiumPolicyCheck(t *testing.T, pod *corev1.Pod, spec runner.SandboxSpec, want []string) {
	t.Helper()
	var got []string
	for _, c := range pod.Spec.InitContainers {
		got = append(got, c.Name)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("init containers = %q, want %q", got, want)
	}
	if len(want) == 0 || want[0] != chromiumPolicyCheckName {
		return
	}
	c := pod.Spec.InitContainers[0]
	sc := c.SecurityContext
	switch {
	case c.Image != spec.Image:
		t.Errorf("the check runs %q, want the run's image %q", c.Image, spec.Image)
	case !slices.Equal(c.Command, []string{"sh", "-c", chromiumPolicyCheckScript, chromiumPolicyCheckName, "", "0"}):
		t.Errorf("the check's command = %q, want the script on the image's own root, owned by uid 0", c.Command)
	case len(c.VolumeMounts) > 0 || len(c.Env) > 0 || len(c.EnvFrom) > 0:
		t.Errorf("the check has mounts %+v or env; it must read the image's own directories and nothing of the run", c.VolumeMounts)
	case sc == nil || sc.RunAsUser == nil || *sc.RunAsUser != runner.AgentUID || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot ||
		sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation || sc.Capabilities == nil ||
		!slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || sc.SeccompProfile == nil ||
		sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault:
		t.Errorf("the check's security context = %+v, want the agent's", sc)
	case !apiequality.Semantic.DeepEqual(sc, agentSecurityContext()):
		t.Errorf("the check's security context = %+v, want agentSecurityContext()'s: every capability dropped, RuntimeDefault seccomp", sc)
	case !apiequality.Semantic.DeepEqual(c.Resources, resourceRequirements(spec.Resources)):
		t.Errorf("the check's resources = %+v, want the agent's own, %+v", c.Resources, resourceRequirements(spec.Resources))
	case c.TerminationMessagePolicy != corev1.TerminationMessageFallbackToLogsOnError:
		t.Errorf("the check's termination message policy = %q, want its refusal kept as the message", c.TerminationMessagePolicy)
	}
}

// A pod that delivers the browser lockdown's file runs the image check first, before any other
// container. A pod without that file has no check.
func TestCreateSandbox_ChecksTheImageBeforeTheChromiumPolicy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []runner.ManagedFile
		want  []string
	}{
		{"the policy alone", []runner.ManagedFile{testChromiumPolicy}, []string{chromiumPolicyCheckName}},
		{"the policy and a delivered secret", []runner.ManagedFile{testChromiumPolicy, testDeliveredSecret}, []string{chromiumPolicyCheckName, stageAgentSecretsName}},
		{"no policy", managedSandboxSpec().ManagedFiles, nil},
		{"no policy, a delivered secret", []runner.ManagedFile{testDeliveredSecret}, []string{stageAgentSecretsName}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{})
			installProxyIPReactor(t, cs, "10.244.0.12")
			installAgentRunningReactor(t, cs)
			spec := testSandboxSpec()
			spec.ManagedFiles = tc.files
			sb, err := d.CreateSandbox(context.Background(), spec)
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			pod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get agent pod: %v", err)
			}
			assertChromiumPolicyCheck(t, pod, spec, tc.want)
		})
	}
}

// A moved run's agent pod is built as a create builds it, the image check first.
func TestImportedAgentPod_ChecksTheImageBeforeTheChromiumPolicy(t *testing.T) {
	d, _ := newTestDriver(t, Config{})
	spec := testSandboxSpec()
	spec.ManagedFiles = []runner.ManagedFile{testChromiumPolicy, testDeliveredSecret}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "wardyn-run", UID: "svc-uid"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.9"}}
	pod, err := (&keepDriver{Driver: d}).importedAgentPod(spec, importPlan{ns: testNamespace}, svc)
	if err != nil {
		t.Fatalf("importedAgentPod: %v", err)
	}
	assertChromiumPolicyCheck(t, pod, spec, []string{chromiumPolicyCheckName, stageAgentSecretsName})
}

// The check's script, driven on the host's own file system: a tree the test makes stands for the
// image's root, and the test's own uid for root. Every directory above the policy directory that the
// image ships must be a real directory of that owner with no group or other write bit, and the image
// must not ship the policy directory itself.
func TestChromiumPolicyCheckScript(t *testing.T) {
	uid := os.Getuid()
	mk := func(t *testing.T, root, rel string, mode os.FileMode) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.Mkdir(p, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil { // Mkdir's mode passes through the umask
			t.Fatal(err)
		}
	}
	link := func(t *testing.T, root, rel, target string) {
		t.Helper()
		if err := os.Symlink(filepath.Join(root, target), filepath.Join(root, rel)); err != nil {
			t.Fatal(err)
		}
	}
	tree := func(etc, chromium, policies os.FileMode) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			mk(t, root, "etc", etc)
			mk(t, root, "etc/chromium", chromium)
			mk(t, root, "etc/chromium/policies", policies)
		}
	}
	full := tree(0o755, 0o755, 0o755)
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, string)
		owner int
		want  string // "" for exit 0, else a piece of the refusal
	}{
		{"an image without /etc/chromium", func(t *testing.T, r string) { mk(t, r, "etc", 0o755) }, uid, ""},
		{"an image without policies", func(t *testing.T, r string) {
			mk(t, r, "etc", 0o755)
			mk(t, r, "etc/chromium", 0o755)
		}, uid, ""},
		{"every directory root-owned", full, uid, ""},
		{"/etc/chromium group-writable", tree(0o755, 0o775, 0o755), uid, "its /etc/chromium must be"},
		{"/etc/chromium other-writable", tree(0o755, 0o757, 0o755), uid, "its /etc/chromium must be"},
		{"/etc/chromium/policies group-writable", tree(0o755, 0o755, 0o775), uid, "its /etc/chromium/policies must be"},
		{"/etc other-writable with the sticky bit", tree(os.ModeSticky|0o757, 0o755, 0o755), uid, "its /etc must be"},
		{"/etc/chromium a link to a directory", func(t *testing.T, r string) {
			mk(t, r, "etc", 0o755)
			mk(t, r, "real", 0o755)
			link(t, r, "etc/chromium", "real")
		}, uid, "its /etc/chromium is a link or not a directory"},
		{"/etc/chromium a dangling link", func(t *testing.T, r string) {
			mk(t, r, "etc", 0o755)
			link(t, r, "etc/chromium", "missing")
		}, uid, "its /etc/chromium is a link or not a directory"},
		{"/etc/chromium a file", func(t *testing.T, r string) {
			mk(t, r, "etc", 0o755)
			if err := os.WriteFile(filepath.Join(r, "etc/chromium"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}, uid, "its /etc/chromium is a link or not a directory"},
		{"the image ships the policy directory", func(t *testing.T, r string) {
			full(t, r)
			mk(t, r, "etc/chromium/policies/managed", 0o755)
		}, uid, "it ships /etc/chromium/policies/managed"},
		{"the image ships the policy directory as a dangling link", func(t *testing.T, r string) {
			full(t, r)
			link(t, r, "etc/chromium/policies/managed", "missing")
		}, uid, "it ships /etc/chromium/policies/managed"},
		{"another owner", full, uid + 1, "its / must be"},
		{"/etc/chromium closed to the agent", func(t *testing.T, r string) {
			if uid == 0 {
				t.Skip("uid 0 searches any directory, so this tree cannot stand for the agent's view")
			}
			full(t, r)
			closed := filepath.Join(r, "etc/chromium")
			if err := os.Chmod(closed, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(closed, 0o755) }) // so the temp dir can be removed
		}, uid, "the agent cannot open its /etc/chromium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Chmod(root, 0o755); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, root)
			out, err := exec.Command("sh", "-c", chromiumPolicyCheckScript, chromiumPolicyCheckName, root, strconv.Itoa(tc.owner)).CombinedOutput() //nolint:gosec // the script under test
			if tc.want == "" {
				if err != nil {
					t.Fatalf("the check refused the tree: %v: %s", err, out)
				}
				return
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), tc.want) {
				t.Fatalf("the check = %v: %s, want exit 1 with %q", err, out, tc.want)
			}
		})
	}
}

// installAgentInitReactor is installAgentRunningReactor for a pod with the image check: the check
// is in state, and the main container runs only after a check that ended with exit 0.
func installAgentInitReactor(t *testing.T, cs *fake.Clientset, state corev1.ContainerState) {
	t.Helper()
	cs.PrependReactor("get", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		ga, ok := action.(clienttesting.GetAction)
		if !ok || !strings.HasPrefix(ga.GetName(), "wardyn-agent-") {
			return false, nil, nil
		}
		obj, err := cs.Tracker().Get(podsGVR, action.GetNamespace(), ga.GetName())
		if err != nil {
			return true, nil, err
		}
		pod := obj.(*corev1.Pod).DeepCopy()
		main := corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}
		if ended := state.Terminated; ended != nil && ended.ExitCode == 0 {
			main = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		} else if ended != nil {
			pod.Status.Phase = corev1.PodFailed
		}
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: chromiumPolicyCheckName, State: state}}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: mainContainerName, State: main}}
		return true, pod, nil
	})
}

// The check's refusal ends the sandbox start at once, in the check's own words, and so does an image
// the check cannot pull; nothing of the run is left. A check that passed lets the run start.
func TestCreateSandbox_AFailedInitContainerEndsTheStartAtOnce(t *testing.T) {
	const refusal = "the browser lockdown refuses this image: its /etc/chromium must be a directory owned by root that group and others cannot write, or the agent could move the browser policy aside"
	for _, tc := range []struct {
		name  string
		state corev1.ContainerState
		want  string
	}{
		{"the check refused the image",
			corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error", Message: refusal + "\n"}},
			chromiumPolicyCheckName + " init container failed (exit code 1): " + refusal},
		{"the image cannot be pulled",
			corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image"}},
			mainContainerName + " container stuck waiting (ImagePullBackOff): " + chromiumPolicyCheckName + ":"},
		{"the check passed", corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{StartTimeout: 5 * time.Second})
			installProxyIPReactor(t, cs, "10.244.0.12")
			installAgentInitReactor(t, cs, tc.state)
			spec := testSandboxSpec()
			spec.ManagedFiles = []runner.ManagedFile{testChromiumPolicy}
			_, err := d.CreateSandbox(context.Background(), spec)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("CreateSandbox after a passed check = %v, want it started", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateSandbox = %v, want the start ended with %q", err, tc.want)
			}
			assertRunObjectsGone(t, cs, spec.RunID)
		})
	}
}

// On a browser lockdown run the image check is the first container of the agent's image, so the
// kubelet pulls the image for it, with the agent container still PodInitializing. That pull lights
// the agent's "image: Pulling" step, as its own pull would. A pull for an init container of another
// image does not, and the agent's own pull still does while it reads PodInitializing.
func TestPullingDetail_ReadsTheImageCheckPull(t *testing.T) {
	check := chromiumPolicyCheck([]runner.ManagedFile{testChromiumPolicy}, pullTestImage, corev1.ResourceRequirements{})
	other := corev1.Container{Name: mcpInstallInit, Image: "wardyn/proxy:test"}
	initEvent := func(reason, container string) corev1.Event {
		e := kubeletEvent(reason, "")
		e.InvolvedObject.FieldPath = "spec.initContainers{" + container + "}"
		return e
	}
	for _, tc := range []struct {
		name string
		evs  []corev1.Event
		want string
	}{
		{"the check pulls the same image", []corev1.Event{initEvent("Pulling", check.Name)}, "image: Pulling: " + pullTestImage},
		{"the check pulled it", []corev1.Event{initEvent("Pulling", check.Name), initEvent("Pulled", check.Name)}, ""},
		{"an init container of another image", []corev1.Event{initEvent("Pulling", other.Name)}, ""},
		{"its own pull while PodInitializing", []corev1.Event{kubeletEvent("Pulling", "")}, "image: Pulling: " + pullTestImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{})
			cs.PrependReactor("list", "events", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, &corev1.EventList{Items: tc.evs}, nil
			})
			pod := pullTestPodAt(testNamespace, false)
			pod.Spec.InitContainers = []corev1.Container{*check, other}
			pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}
			if got := d.pullingDetail(context.Background(), pod, mainContainerName, &pullWatch{}); got != tc.want {
				t.Errorf("pullingDetail = %q, want %q", got, tc.want)
			}
		})
	}
}
