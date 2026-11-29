// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const extensionsGroup = "extensions.agents.x-k8s.io"

// servedVersion is one served version of a group, with the resource it serves; the first listed is the one the fake prefers.
func servedVersion(groupVersion, resource, kind string) *metav1.APIResourceList {
	return &metav1.APIResourceList{GroupVersion: groupVersion, APIResources: []metav1.APIResource{{Name: resource, Namespaced: true, Kind: kind}}}
}

// bootAgainst boots the backend against the given served lists. A named template is stored and granted, so only
// the served-API check can refuse. The slog output is captured.
func bootAgainst(t *testing.T, served []*metav1.APIResourceList, template bool) (string, error) {
	t.Helper()
	var buf strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	cs := fake.NewClientset()
	installCanaryReactor(t, cs, false)
	cs.Resources = served
	cfg := Config{AgentSandbox: true, Namespaces: []string{testNamespace}, ProxyImage: "p"}
	dyn := newFakeDynamic()
	if template {
		cfg.AgentSandboxTemplate = asTemplate
		installNamedTemplateAccess(cs, asTemplate)
		if err := dyn.Tracker().Create(sandboxTemplatesGVR, &unstructured.Unstructured{Object: allowedTemplate()}, testNamespace); err != nil {
			t.Fatalf("store the template: %v", err)
		}
	} else {
		installAccessReactor(cs, "", nil)
	}
	useDynamicClient(t, dyn)
	_, err := newWithClient(context.Background(), cs, testRestConfig(), cfg)
	return buf.String(), err
}

// A cluster serving only agents.x-k8s.io/v1 is refused, naming what it does serve.
func TestAgentSandboxBoot_RefusesWithoutV1beta1(t *testing.T) {
	_, err := bootAgainst(t, []*metav1.APIResourceList{servedVersion(agentSandboxGroup+"/v1", "sandboxes", "Sandbox")}, false)
	if err == nil || !strings.Contains(err.Error(), "does not serve agents.x-k8s.io/v1beta1 (it serves v1)") {
		t.Fatalf("boot = %v, want a refusal naming the served v1", err)
	}
}

// Another served version, or a preferred one, boots with one warning; v1beta1 alone does not warn.
func TestAgentSandboxBoot_WarnsOnAnotherServedVersion(t *testing.T) {
	v1beta1 := servedVersion(agentSandboxAPIVersion, "sandboxes", "Sandbox")
	v1 := servedVersion(agentSandboxGroup+"/v1", "sandboxes", "Sandbox")
	for _, tc := range []struct {
		name   string
		served []*metav1.APIResourceList
		want   string // "": no warning
	}{
		{"another version listed second", []*metav1.APIResourceList{v1beta1, v1}, "served=v1beta1,v1"},
		{"another version preferred", []*metav1.APIResourceList{v1, v1beta1}, "preferred=v1"},
		{"v1beta1 alone", []*metav1.APIResourceList{v1beta1}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs, err := bootAgainst(t, tc.served, false)
			if err != nil {
				t.Fatalf("boot: %v", err)
			}
			if warned := strings.Contains(logs, "serves another version of an agent-sandbox API"); warned != (tc.want != "") {
				t.Errorf("warned = %v, want %v; log: %s", warned, tc.want != "", logs)
			}
			if tc.want != "" && !strings.Contains(logs, tc.want) {
				t.Errorf("log %q does not contain %q", logs, tc.want)
			}
		})
	}
}

// The extensions group is checked only when a template is named.
func TestAgentSandboxBoot_TemplateGroupIsChecked(t *testing.T) {
	sandboxes := servedVersion(agentSandboxAPIVersion, "sandboxes", "Sandbox")
	_, err := bootAgainst(t, []*metav1.APIResourceList{sandboxes}, true)
	if want := "WARDYN_K8S_AGENT_SANDBOX_TEMPLATE is on, but the cluster does not serve " + extensionsGroup + "/v1beta1"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("boot = %v, want a refusal containing %q", err, want)
	}
	if _, err := bootAgainst(t, []*metav1.APIResourceList{sandboxes}, false); err != nil {
		t.Errorf("boot with no template named = %v, want the extensions group left unchecked", err)
	}
	logs, err := bootAgainst(t, []*metav1.APIResourceList{sandboxes,
		servedVersion(extensionsGroup+"/v1beta1", "sandboxtemplates", "SandboxTemplate"), servedVersion(extensionsGroup+"/v1alpha1", "sandboxtemplates", "SandboxTemplate")}, true)
	if err != nil {
		t.Fatalf("boot with extensions at [v1beta1, v1alpha1]: %v", err)
	}
	if !strings.Contains(logs, "group="+extensionsGroup) {
		t.Errorf("log %q does not warn about the extensions group", logs)
	}
}

// Both Sandbox creates ask the API server for strict field validation.
func TestAgentSandbox_SandboxCreatesAreStrict(t *testing.T) {
	strict := func(t *testing.T, acts []clienttesting.Action) {
		t.Helper()
		n := 0
		for _, a := range acts {
			if c, ok := a.(clienttesting.CreateActionImpl); ok && a.GetVerb() == "create" && a.GetResource() == sandboxesGVR {
				n++
				if c.CreateOptions.FieldValidation != metav1.FieldValidationStrict {
					t.Errorf("Sandbox create FieldValidation = %q, want %q", c.CreateOptions.FieldValidation, metav1.FieldValidationStrict)
				}
			}
		}
		if n != 1 {
			t.Errorf("Sandbox creates = %d, want 1", n)
		}
	}
	t.Run("run create", func(t *testing.T) {
		d, _, dyn := newSandboxRig(t, Config{SandboxPlacement: asPlacement}, controllerMaking(t, nil))
		dyn.ClearActions()
		if _, err := d.CreateSandbox(context.Background(), asSpec()); err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
		strict(t, dyn.Actions())
	})
	t.Run("import create", func(t *testing.T) {
		k, _, dyn, _ := importRig(t)
		dyn.ClearActions()
		stream, set := workStream(t)
		if _, _, err := k.ImportSandbox(context.Background(), importSpec(), set, 1<<20, stream); err != nil {
			t.Fatalf("ImportSandbox: %v", err)
		}
		strict(t, dyn.Actions())
	})
}
