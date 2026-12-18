// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"strings"
	"testing"

	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// setServed makes the fake API server serve exactly the given plugin policy kinds.
func setServed(t *testing.T, disc discovery.DiscoveryInterface, kinds ...adoptionPolicyKind) {
	t.Helper()
	fd := disc.(*fakediscovery.FakeDiscovery)
	fd.Resources = nil
	for _, k := range kinds {
		fd.Resources = append(fd.Resources, &metav1.APIResourceList{
			GroupVersion: k.gvr.GroupVersion().String(),
			APIResources: []metav1.APIResource{{Name: k.gvr.Resource, Namespaced: true}},
		})
	}
}

func pluginPolicy(k adoptionPolicyKind, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": k.gvr.GroupVersion().String(),
		"kind":       strings.ReplaceAll(k.name, " ", ""),
		"metadata":   map[string]any{"name": name, "namespace": adoptionTestNS},
	}}
}

func TestAdoptionPluginPolicies(t *testing.T) {
	ctx := context.Background()
	for _, k := range adoptionExtraPolicyKinds {
		t.Run(k.name, func(t *testing.T) {
			listKinds := map[schema.GroupVersionResource]string{}
			for _, o := range adoptionExtraPolicyKinds {
				listKinds[o.gvr] = strings.ReplaceAll(o.name, " ", "") + "List"
			}
			newRig := func(t *testing.T, served bool, objects ...string) *adoptionRig {
				t.Helper()
				r := newAdoptionRig(t, restricted())
				dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds)
				for _, name := range objects {
					if err := dyn.Tracker().Create(k.gvr, pluginPolicy(k, name), adoptionTestNS); err != nil {
						t.Fatal(err)
					}
				}
				useDynamicClient(t, dyn)
				if served {
					setServed(t, r.c.cs.Discovery(), k)
				}
				return r
			}

			t.Run("served and none present passes", func(t *testing.T) {
				if got := newRig(t, true).d.checkAdoptionNamespace(ctx, adoptionTestNS); got != "" {
					t.Fatalf("got %q, want ready", got)
				}
			})
			t.Run("served and one present refuses naming it", func(t *testing.T) {
				got := newRig(t, true, "zz-open", "allow-all").d.checkAdoptionNamespace(ctx, adoptionTestNS)
				if want := k.name + " allow-all is not one Wardyn wrote"; got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			})
			t.Run("not served is never read", func(t *testing.T) {
				if got := newRig(t, false, "allow-all").d.checkAdoptionNamespace(ctx, adoptionTestNS); got != "" {
					t.Fatalf("got %q, want ready: a kind the API server does not serve cannot hold a policy", got)
				}
			})
			t.Run("a failed discovery refuses", func(t *testing.T) {
				r := newRig(t, false)
				r.c.cs.Discovery().(*fakediscovery.FakeDiscovery).PrependReactor("get", "resource", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, context.DeadlineExceeded
				})
				if got := r.d.checkAdoptionNamespace(ctx, adoptionTestNS); !strings.Contains(got, "could not tell whether the API server serves") {
					t.Fatalf("got %q, want a discovery refusal", got)
				}
			})
		})
	}
}

func TestAdoptionBootReviewsPluginPolicyListOnlyWhereServed(t *testing.T) {
	cfg := Config{Namespaces: []string{testNamespace}, ProxyImage: "wardyn/wardyn-proxy:test",
		AdoptionNamespaces: []string{"team-a", "team-b"}, AdoptionPolicyPrefix: "wardyn"}
	for _, k := range adoptionExtraPolicyKinds {
		denyList := func(c *recheckCluster) {
			c.cs.PrependReactor("create", "selfsubjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
				in := a.(clienttesting.CreateAction).GetObject().(*authzv1.SelfSubjectAccessReview).DeepCopy()
				ra := in.Spec.ResourceAttributes
				in.Status.Allowed = !(ra.Group == k.gvr.Group && ra.Resource == k.gvr.Resource && ra.Verb == "list" && ra.Namespace == "team-b")
				return true, in, nil
			})
		}
		t.Run(k.name+" served, list denied, refuses", func(t *testing.T) {
			c := newRecheckCluster(t)
			setServed(t, c.cs.Discovery(), k)
			denyList(c)
			_, err := newWithClient(context.Background(), c.cs, testRestConfig(), cfg)
			if err == nil {
				t.Fatal("boot succeeded without list on a served policy kind")
			}
			for _, want := range []string{"list", k.gvr.Resource + "." + k.gvr.Group, `"team-b"`} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("refusal %q does not name %q", err, want)
				}
			}
		})
		t.Run(k.name+" not served, list denied, boots", func(t *testing.T) {
			c := newRecheckCluster(t)
			denyList(c)
			if _, err := newWithClient(context.Background(), c.cs, testRestConfig(), cfg); err != nil {
				t.Fatalf("boot refused for a kind the API server does not serve: %v", err)
			}
		})
	}
}
