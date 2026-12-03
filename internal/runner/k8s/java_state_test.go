// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

func javaStateEnvOf(pod *corev1.Pod) map[string]string {
	out := map[string]string{}
	for _, c := range pod.Spec.Containers {
		if c.Name == mainContainerName {
			for _, e := range c.Env {
				out[e.Name] = e.Value
			}
		}
	}
	return out
}

func assertJavaStateVolume(t *testing.T, name string, pod *corev1.Pod, wantIdle string) {
	t.Helper()
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("%s: RestartPolicy = %q, want Never", name, pod.Spec.RestartPolicy)
	}
	var vol *corev1.Volume
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == javaStateVolumeName {
			vol = &pod.Spec.Volumes[i]
		}
	}
	if vol == nil || vol.EmptyDir == nil || vol.EmptyDir.Medium != "" || vol.EmptyDir.SizeLimit == nil || vol.EmptyDir.SizeLimit.String() != "16Mi" {
		t.Fatalf("%s: volume = %+v, want a 16Mi emptyDir with no medium", name, vol)
	}
	var mounts []corev1.VolumeMount
	for _, c := range pod.Spec.Containers {
		if c.Name != mainContainerName {
			for _, m := range c.VolumeMounts {
				if m.Name == javaStateVolumeName {
					t.Errorf("%s: container %s mounts the Java state", name, c.Name)
				}
			}
			continue
		}
		for _, m := range c.VolumeMounts {
			if m.Name == javaStateVolumeName {
				mounts = append(mounts, m)
			}
		}
	}
	if len(mounts) != 1 || mounts[0].MountPath != "/tmp/wardyn-java" || mounts[0].SubPath != "" || mounts[0].SubPathExpr != "" || mounts[0].ReadOnly {
		t.Errorf("%s: mounts = %+v, want one plain read-write mount at /tmp/wardyn-java", name, mounts)
	}
	env := javaStateEnvOf(pod)
	if env[runner.JavaIdleEnv] != wantIdle || env[runner.JavaVolumeEnv] != "1" {
		t.Errorf("%s: %s=%q %s=%q, want %q and 1", name, runner.JavaIdleEnv, env[runner.JavaIdleEnv], runner.JavaVolumeEnv, env[runner.JavaVolumeEnv], wantIdle)
	}
}

// TestAgentPod_JavaStateVolume: every agent pod carries its own emptyDir at /tmp/wardyn-java, whatever the disk limit,
// on a create, a move import and the Sandbox's pod template, with the env that tells readers the idle entrypoint and
// that the kubelet owns the mount point. Exec copies the main container's mounts and env onto its ephemeral container.
func TestAgentPod_JavaStateVolume(t *testing.T) {
	for _, disk := range []int64{0, 512} {
		for _, interactive := range []bool{false, true} {
			name := map[bool]string{false: "task", true: "interactive"}[interactive]
			d, cs := newTestDriver(t, Config{})
			installProxyIPReactor(t, cs, "10.244.0.9")
			installAgentRunningReactor(t, cs)
			spec := testSandboxSpec()
			spec.Env = map[string]string{runner.JavaTrustEnv: "p12"}
			spec.Resources.DiskMiB = disk
			spec.Interactive = interactive
			sb, err := d.CreateSandbox(context.Background(), spec)
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			pod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			wantIdle := map[bool]string{false: "script", true: "agent-run"}[interactive]
			assertJavaStateVolume(t, name+"/create", pod, wantIdle)
			obj, err := agentSandboxObject(pod)
			if err != nil {
				t.Fatal(err)
			}
			assertJavaStateVolume(t, name+"/template", podTemplateOf(t, obj), wantIdle)
		}
		d, _ := newTestDriver(t, Config{})
		spec := testSandboxSpec()
		spec.Env = map[string]string{runner.JavaTrustEnv: "p12"}
		spec.Resources.DiskMiB = disk
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "wardyn-run", UID: "svc-uid"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.9"}}
		pod, err := (&keepDriver{Driver: d}).importedAgentPod(spec, importPlan{ns: testNamespace}, svc)
		if err != nil {
			t.Fatalf("importedAgentPod: %v", err)
		}
		assertJavaStateVolume(t, "import", pod, "agent-run")
	}
	// A run with no CA still gets the volume (the state directory exists for the cleaning step), but no advertisement.
	d, cs := newTestDriver(t, Config{})
	installProxyIPReactor(t, cs, "10.244.0.9")
	installAgentRunningReactor(t, cs)
	sb, err := d.CreateSandbox(context.Background(), testSandboxSpec())
	if err != nil {
		t.Fatal(err)
	}
	pod, _ := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
	if _, ok := javaStateEnvOf(pod)[runner.JavaIdleEnv]; ok {
		t.Error("an advertisement with no CA")
	}
	vols, mounts := javaStateVolume()
	if len(vols) != 1 || len(mounts) != 1 {
		t.Fatalf("javaStateVolume = %d volumes, %d mounts", len(vols), len(mounts))
	}
	src, err := os.ReadFile("exec.go")
	if err != nil || !strings.Contains(string(src), "main.VolumeMounts") || !strings.Contains(string(src), "main.Env") {
		t.Errorf("exec.go no longer copies the main container's mounts and env onto the ephemeral container (%v)", err)
	}
}

// A revive admits a new pod, so /tmp (and the Java state directory) is empty at every start; that holds only
// while the agent pod, the imported pod and the Sandbox template never restart a container in place.
func TestAgentPod_NeverRestarts(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	installProxyIPReactor(t, cs, "10.244.0.9")
	installAgentRunningReactor(t, cs)
	sb, err := d.CreateSandbox(context.Background(), testSandboxSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	pod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	obj, err := agentSandboxObject(pod)
	if err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "wardyn-run", UID: "svc-uid"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.9"}}
	imported, err := (&keepDriver{Driver: d}).importedAgentPod(testSandboxSpec(), importPlan{ns: testNamespace}, svc)
	if err != nil {
		t.Fatalf("importedAgentPod: %v", err)
	}
	for name, p := range map[string]*corev1.Pod{"agent pod": pod, "move-import pod": imported, "Sandbox podTemplate": podTemplateOf(t, obj)} {
		if p.Spec.RestartPolicy != corev1.RestartPolicyNever {
			t.Errorf("%s: RestartPolicy = %q, want Never", name, p.Spec.RestartPolicy)
		}
	}
}
