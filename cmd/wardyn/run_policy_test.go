// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// policyViewServer answers the three reads `run policy` makes.
func policyViewServer(t *testing.T, view sdk.RunPolicyView, createdBy, principal string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/policy"):
			_ = json.NewEncoder(w).Encode(view)
		case r.URL.Path == "/api/v1/me":
			_ = json.NewEncoder(w).Encode(map[string]string{"principal": principal})
		default:
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: view.RunID, CreatedBy: createdBy})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func execRunPolicy(t *testing.T, srv *httptest.Server, args ...string) (stdout string, err error) {
	t.Helper()
	cmd := runPolicyCmd(func() *sdk.Client { return &sdk.Client{BaseURL: srv.URL} })
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SilenceUsage = true // the root sets it once flags parse (main.go)
	cmd.SetArgs(args)
	err = cmd.Execute()
	return out.String(), err
}

func recordedView() sdk.RunPolicyView {
	id := uuid.New()
	at := time.Now().UTC()
	return sdk.RunPolicyView{
		RunID: uuid.New(), State: sdk.RunPolicyViewRecorded, Complete: true,
		Source: sdk.RunPolicySource{Kind: "stored", PolicyID: &id, Name: "ci"},
		Spec: &types.RunPolicySpec{
			AllowedDomains:      []string{"api.anthropic.com", "registry.npmjs.org"},
			DeniedDomains:       []string{"corp.example"},
			MinConfinementClass: types.CC2,
			FirstUseApproval:    types.FirstUseAlwaysDeny,
			WorkspaceMounts:     []types.WorkspaceMount{{Source: "<redacted>", Target: "/home/agent/work/shared"}},
			EligibleGrants: []types.GrantSpec{{
				Kind: types.GrantAPIKey, Scope: json.RawMessage(`{"header":"Authorization","host":"api.anthropic.com"}`), TTLSeconds: 300,
			}},
		},
		Changes: []sdk.RunPolicyChange{
			{Cause: "workspace", Field: "allowed_domains", Added: []string{"registry.npmjs.org"}},
			{Cause: "unit", Field: "denied_domains", Added: []string{"corp.example"}, Unit: "walled"},
			{Cause: "restart", Field: "denied_domains", Added: []string{"paste.example"}, At: &at},
		},
	}
}

func TestRunPolicy_YAMLRoundTripsAsAPolicy(t *testing.T) {
	view := recordedView()
	view.Spec.LLMInspection = &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true, WorkspaceSecretNames: []string{"prod-db"}}
	view.Spec.Resources = &types.ResourceLimits{DiskMiB: 4096}
	out, err := execRunPolicy(t, policyViewServer(t, view, "alice", "alice"), view.RunID.String())
	if err != nil {
		t.Fatal(err)
	}
	asJSON, err := policyToJSON([]byte(out))
	if err != nil {
		t.Fatalf("the output is not a YAML document: %v\n%s", err, out)
	}
	got, err := decodeSpecStrict(asJSON)
	if err != nil {
		t.Fatalf("the output does not strict-decode as a policy: %v\n%s", err, out)
	}
	want, _ := json.Marshal(view.Spec)
	gotJSON, _ := json.Marshal(got)
	if !bytes.Equal(want, gotJSON) {
		t.Errorf("round trip changed the policy:\n want %s\n got  %s\nyaml:\n%s", want, gotJSON, out)
	}
	if i := strings.Index(out, "allowed_domains:"); i < 0 || strings.Index(out, "min_confinement_class:") < i {
		t.Errorf("the spec's key order was lost:\n%s", out)
	}
}

func TestRunPolicy_HeaderLines(t *testing.T) {
	view := recordedView()
	restartedOn := view.Changes[2].At.Format("Jan 2, 2006")
	view.Redacted = true
	view.Changes = append(view.Changes, sdk.RunPolicyChange{
		Cause: "limits", Field: "allowed_domains", Removed: []string{"pastebin.com"}, Detail: []string{"Removed pastebin.com."},
	}, sdk.RunPolicyChange{
		Cause: "component", Field: "allowed_domains", Added: []string{"api.stripe.com"},
	})
	t.Run("the owner", func(t *testing.T) {
		out, err := execRunPolicy(t, policyViewServer(t, view, "alice", "alice"), view.RunID.String())
		if err != nil {
			t.Fatal(err)
		}
		head, _, _ := strings.Cut(out, "allowed_domains:")
		for _, want := range []string{
			`# Started from the saved policy "ci".`,
			"# Changed when the run started\n",
			"# Added for the workspace: registry.npmjs.org\n",
			"# Added for an attached component: api.stripe.com\n",
			"# Limited by the walled governance unit: corp.example\n",
			"# Blocked when the run was restarted on " + restartedOn + ": paste.example\n",
			"# Narrowed to fit your limits: pastebin.com\n",
			"# Values shown as <redacted> are hidden from you. Fill them in before using this as a policy.\n",
		} {
			if !strings.Contains(head, want) {
				t.Errorf("header lacks %q:\n%s", want, head)
			}
		}
		if strings.Contains(head, "started before Wardyn recorded") {
			t.Errorf("the older-run line appeared for a complete run:\n%s", head)
		}
		for _, line := range strings.Split(strings.TrimRight(head, "\n"), "\n") {
			if !strings.HasPrefix(line, "#") {
				t.Errorf("header line %q is not a YAML comment", line)
			}
		}
	})
	t.Run("someone else reading it names the person", func(t *testing.T) {
		out, err := execRunPolicy(t, policyViewServer(t, view, "dana@acme.example", "admin"), view.RunID.String())
		if err != nil || !strings.Contains(out, "# Narrowed to fit the limits set for dana@acme.example: pastebin.com\n") {
			t.Errorf("err %v, output:\n%s", err, out)
		}
	})
	t.Run("no hidden-values line for an admin, and an older run says so", func(t *testing.T) {
		v := recordedView()
		v.Complete = false
		out, _ := execRunPolicy(t, policyViewServer(t, v, "alice", "alice"), v.RunID.String())
		if strings.Contains(out, "<redacted> are hidden") || !strings.Contains(out, "# This run started before Wardyn recorded each change, so some changes may not be listed.\n") {
			t.Errorf("output:\n%s", out)
		}
	})
	t.Run("every source line", func(t *testing.T) {
		for src, want := range map[sdk.RunPolicySource]string{
			{Kind: "stored", Name: "ci", Deleted: true}:           `Started from the saved policy "ci", which has since been deleted.`,
			{Kind: "stored", Deleted: true}:                       "Started from a saved policy that has since been deleted.",
			{Kind: "inline"}:                                      "Started from a policy written for this run.",
			{Kind: "default"}:                                     "Started from your organization's default policy.",
			{Kind: "unit", Name: "walled"}:                        "Started from the walled governance unit.",
			{Kind: "unit"}:                                        "Started from your organization's default policy.",
			{Kind: "unknown"}:                                     "Wardyn set this policy for this run.",
			{Kind: "inline", Preset: "nightly", PresetVersion: 3}: "Started from a policy written for this run.\n# Launched from the preset \"nightly\", version 3.",
		} {
			if got := strings.Join(runPolicyHeaderLines(sdk.RunPolicyView{Source: src, Complete: true}, ""), "\n# "); got != want {
				t.Errorf("source %+v = %q, want %q", src, got, want)
			}
		}
	})
}

// A run launched with an organization component's shared header secret carries
// "shared": true on its grant. The export keeps it (the security tier reads the
// policy as recorded), and policy validation refuses it, so the header says the
// output is a record. TestRunPolicyView_SharedComponentExportIsARecord (internal/api)
// pins the refusal itself.
func TestRunPolicy_SharedComponentGrantSaysTheExportIsARecord(t *testing.T) {
	view := recordedView()
	view.Spec.EligibleGrants = append(view.Spec.EligibleGrants, types.GrantSpec{
		Kind: types.GrantAPIKey, TTLSeconds: 3600,
		Scope: json.RawMessage(`{"host":"org-api.example","secret_name":"corp-token","require_tls":true,"shared":true}`),
	})
	out, err := execRunPolicy(t, policyViewServer(t, view, "alice", "alice"), view.RunID.String())
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(out, "allowed_domains:")
	if !strings.Contains(head, "# "+runPolicyShared+"\n") {
		t.Errorf("header lacks the record sentence:\n%s", head)
	}
	plain, err := execRunPolicy(t, policyViewServer(t, recordedView(), "alice", "alice"), view.RunID.String())
	if err != nil || strings.Contains(plain, "shared secret") {
		t.Errorf("a run with no shared grant must not carry the sentence (err %v):\n%s", err, plain)
	}
}

func TestRunPolicy_JSONPrintsTheWholeResponse(t *testing.T) {
	view := recordedView()
	out, err := execRunPolicy(t, policyViewServer(t, view, "alice", "alice"), view.RunID.String(), "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got sdk.RunPolicyView
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.RunID != view.RunID || len(got.Changes) != 3 || got.Spec == nil {
		t.Errorf("--json output = %q (err %v), want the whole response", out, err)
	}
}

func TestRunPolicy_NoPolicyExitsNonZeroWithTheSentence(t *testing.T) {
	for state, want := range map[string]string{
		sdk.RunPolicyViewNotYet: "Wardyn records this run's policy when its sandbox is set up. This run hasn't reached that step.",
		sdk.RunPolicyViewNever:  "This run stopped before its sandbox was set up, so no policy was applied to it.",
	} {
		view := sdk.RunPolicyView{RunID: uuid.New(), State: state, Changes: []sdk.RunPolicyChange{}}
		out, err := execRunPolicy(t, policyViewServer(t, view, "alice", "alice"), view.RunID.String())
		if err == nil || err.Error() != want || out != "" {
			t.Errorf("%s: err %v, stdout %q, want the sentence as the error and nothing on stdout", state, err, out)
		}
		if exitCodeFor(err) != 1 {
			t.Errorf("%s: exit code %d, want 1", state, exitCodeFor(err))
		}
	}
}

func TestRunPolicy_HelpIsThePacketsWording(t *testing.T) {
	cmd := runPolicyCmd(func() *sdk.Client { return &sdk.Client{} })
	if cmd.Short != "Show the policy a run got when it started, as YAML" {
		t.Errorf("short = %q", cmd.Short)
	}
	if want := `Shows where a run's policy came from, what Wardyn changed when the run started, and the policy itself as YAML. If you're an admin, you can reuse the YAML as is with "wardyn run --policy-file", unless the run used an organization component's shared secret: then the YAML is a record of the run, not a policy to reuse, and you select the component again on the new run. Anyone else sees hidden values as <redacted> and fills them in first.`; cmd.Long != want {
		t.Errorf("long = %q", cmd.Long)
	}
	if f := cmd.Flags().Lookup("json"); f == nil || f.Usage != "print the full response as JSON" {
		t.Errorf("--json flag = %+v", f)
	}
	if cmd.Flags().Lookup("output") != nil || cmd.Flags().ShorthandLookup("o") != nil {
		t.Error("an -o/--output flag exists; --json is the only output flag in this CLI")
	}
}

func TestRunPolicy_IsUnderRunAndRejectsABadID(t *testing.T) {
	if err := execCmd(t, "run", "policy", "not-a-uuid"); err == nil || !strings.Contains(err.Error(), "invalid run id") {
		t.Errorf("err = %v, want an invalid run id error", err)
	}
	cs := newCmdServer(t, http.StatusOK, recordedView())
	if err := execCmd(t, "--url", cs.URL, "run", "policy", uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if got := cs.last(); got.method != http.MethodGet || !strings.HasSuffix(got.path, "/policy") {
		t.Errorf("request = %s %s, want GET .../policy", got.method, got.path)
	}
}

func TestRunPolicy_LimitsLineNeverClaimsYourWhenTheRunCannotBeRead(t *testing.T) {
	view := recordedView()
	view.Changes = []sdk.RunPolicyChange{{Cause: "limits", Field: "allowed_domains", Removed: []string{"pastebin.com"}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/policy") {
			_ = json.NewEncoder(w).Encode(view)
			return
		}
		http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	out, err := execRunPolicy(t, srv, view.RunID.String())
	if err == nil || out != "" {
		t.Errorf("err %v, stdout %q, want a failure and no policy printed", err, out)
	}
}

func TestRunPolicy_HostMarks(t *testing.T) {
	run := func(t *testing.T, mutate func(*sdk.RunPolicyView)) (head, yaml string) {
		t.Helper()
		view := recordedView()
		view.Spec.AllowedDomains = []string{"api.anthropic.com", "pypi.org"}
		mutate(&view)
		out, err := execRunPolicy(t, policyViewServer(t, view, "alice", "alice"), view.RunID.String())
		if err != nil {
			t.Fatal(err)
		}
		head, yaml, _ = strings.Cut(out, "allowed_domains:")
		return head, yaml
	}
	t.Run("each host is marked, then each mark is explained, as comments above the YAML", func(t *testing.T) {
		head, _ := run(t, func(v *sdk.RunPolicyView) {
			v.HostMarks = &sdk.RunPolicyHostMarks{Inspected: []string{"api.anthropic.com"}, Terminated: []string{"api.anthropic.com"}}
		})
		for _, want := range []string{
			"# api.anthropic.com: Inspected\n",
			"# pypi.org: Tunnel only\n",
			"# Inspected: Wardyn opens this traffic to add a credential or check it, so the sandbox must trust Wardyn's certificate.\n",
			"# Tunnel only: Wardyn passes this traffic through without reading it. It sees only the host name. Wardyn leaves the TLS connection intact, but a corporate upstream proxy that inspects traffic can still break an app that pins its certificate.\n",
		} {
			if !strings.Contains(head, want) {
				t.Errorf("missing %q in:\n%s", want, head)
			}
		}
	})
	t.Run("a wildcard opened in part is Partly inspected, with what is opened, beside a tunneled sibling", func(t *testing.T) {
		head, _ := run(t, func(v *sdk.RunPolicyView) {
			v.Spec.AllowedDomains = []string{"*.corp.example", "build.corp.example", "artifacts.corp.example", "git.corp.example"}
			v.HostMarks = &sdk.RunPolicyHostMarks{
				Inspected:  []string{"artifacts.corp.example"},
				Partial:    map[string][]string{"*.corp.example": {"artifacts.corp.example", "git.corp.example:8443"}, "git.corp.example": {"git.corp.example:8443"}},
				Terminated: []string{"artifacts.corp.example", "git.corp.example:8443"},
			}
		})
		for _, want := range []string{
			"# *.corp.example: Partly inspected (opens artifacts.corp.example, git.corp.example:8443)\n",
			"# build.corp.example: Tunnel only\n",
			"# artifacts.corp.example: Inspected\n",
			"# git.corp.example: Partly inspected (opens git.corp.example:8443)\n",
			"# Partly inspected: Wardyn opens only the destinations listed with it, so the sandbox must trust Wardyn's certificate for them. The rest of what this entry allows passes through unread.\n",
			"# Tunnel only: Wardyn passes this traffic through",
		} {
			if !strings.Contains(head, want) {
				t.Errorf("missing %q in:\n%s", want, head)
			}
		}
		if strings.Contains(head, "# *.corp.example: Inspected") {
			t.Errorf("a wildcard opened in part was marked Inspected:\n%s", head)
		}
	})
	t.Run("a wildcard in an older server's Inspected list is not claimed whole", func(t *testing.T) {
		head, _ := run(t, func(v *sdk.RunPolicyView) {
			v.Spec.AllowedDomains = []string{"*.corp.example", "artifacts.corp.example"}
			v.HostMarks = &sdk.RunPolicyHostMarks{Inspected: []string{"*.corp.example", "artifacts.corp.example"}, Terminated: []string{"artifacts.corp.example"}}
		})
		for _, want := range []string{"# *.corp.example: Partly inspected\n", "# artifacts.corp.example: Inspected\n", "# Partly inspected: Wardyn opens some of the destinations this entry allows"} {
			if !strings.Contains(head, want) {
				t.Errorf("missing %q in:\n%s", want, head)
			}
		}
		if strings.Contains(head, "# *.corp.example: Inspected") {
			t.Errorf("a wildcard from an older envelope was marked Inspected:\n%s", head)
		}
		if strings.Contains(head, "# Partly inspected: Wardyn opens only the destinations listed") {
			t.Errorf("an entry with no list of destinations points at a list:\n%s", head)
		}
	})
	// A record with no partial marks an entry Inspected when the proxy opened any of it. It is read as the server reads
	// it (scopedHostMarks): an entry with no port is opened whole only when terminated lists that host, on every port.
	// Both sides are compared as the proxy normalises a host (lower case, no trailing dot), since an allowlist
	// entry is stored as it was typed and terminated lists hosts normalised.
	for _, tc := range []struct {
		name       string
		allowed    string
		terminated []string
		want       string
		wantMeans  string
	}{
		{"a host with no port that a record with no partial opened on one port is Partly inspected", "pypi.org", []string{"pypi.org:8443"},
			"# pypi.org: Partly inspected (opens pypi.org:8443)\n", "# Partly inspected: Wardyn opens only the destinations listed"},
		{"a host with no port that a record with no partial opened on every port is Inspected", "pypi.org", []string{"pypi.org"},
			"# pypi.org: Inspected\n", ""},
		{"an entry in capitals is read against the proxy's lower case host", "PyPI.org", []string{"pypi.org"},
			"# PyPI.org: Inspected\n", ""},
		{"an entry with a trailing dot is read against the proxy's host", "pypi.org.", []string{"pypi.org"},
			"# pypi.org.: Inspected\n", ""},
		{"an entry in capitals opened on one port is Partly inspected, with that port", "PyPI.org", []string{"pypi.org:8443"},
			"# PyPI.org: Partly inspected (opens pypi.org:8443)\n", "# Partly inspected: Wardyn opens only the destinations listed"},
		{"a host with no port that terminated does not list is Partly inspected, with no list", "pypi.org", []string{"api.github.com"},
			"# pypi.org: Partly inspected\n", "# Partly inspected: Wardyn opens some of the destinations this entry allows"},
		{"a host and port is opened whole", "pypi.org:443", nil,
			"# pypi.org:443: Inspected\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head, _ := run(t, func(v *sdk.RunPolicyView) {
				v.Spec.AllowedDomains = []string{tc.allowed}
				v.HostMarks = &sdk.RunPolicyHostMarks{Inspected: []string{tc.allowed}, Terminated: tc.terminated}
			})
			for _, want := range []string{tc.want, tc.wantMeans} {
				if !strings.Contains(head, want) {
					t.Errorf("missing %q in:\n%s", want, head)
				}
			}
			if tc.wantMeans == "" && strings.Contains(head, "Partly inspected") {
				t.Errorf("an entry opened whole is Partly inspected:\n%s", head)
			}
		})
	}
	t.Run("a host the proxy opens outside the allowlist comes after the allowlist, as Inspected", func(t *testing.T) {
		head, _ := run(t, func(v *sdk.RunPolicyView) {
			v.HostMarks = &sdk.RunPolicyHostMarks{Inspected: []string{}, Terminated: []string{"api.github.com"}, Outside: []string{"api.github.com"}}
		})
		const inspected = "# Inspected: Wardyn opens this traffic to add a credential or check it, so the sandbox must trust Wardyn's certificate.\n"
		var at []int
		for _, want := range []string{"# api.anthropic.com: Tunnel only\n", "# pypi.org: Tunnel only\n", "# api.github.com: Inspected\n", inspected} {
			i := strings.Index(head, want)
			if i < 0 {
				t.Fatalf("missing %q in:\n%s", want, head)
			}
			at = append(at, i)
		}
		if !slices.IsSorted(at) {
			t.Errorf("the outside host does not come after the allowlist, then the meaning:\n%s", head)
		}
	})
	t.Run("a null allowlist still prints the host the proxy opens outside it", func(t *testing.T) {
		head, _ := run(t, func(v *sdk.RunPolicyView) {
			v.HostMarks = &sdk.RunPolicyHostMarks{Inspected: []string{}, Terminated: []string{"api.github.com"}, Outside: []string{"api.github.com"}}
			v.Spec.AllowedDomains = nil
		})
		if !strings.Contains(head, "# api.github.com: Inspected\n") || strings.Contains(head, "Tunnel only") {
			t.Errorf("null allowlist header wrong:\n%s", head)
		}
	})
	t.Run("no marks recorded prints none", func(t *testing.T) {
		head, _ := run(t, func(v *sdk.RunPolicyView) {})
		if strings.Contains(head, "Inspected") || strings.Contains(head, "Tunnel only") {
			t.Errorf("a run with no host_marks printed marks:\n%s", head)
		}
	})
	t.Run("allow-all with nothing opened prints the one line", func(t *testing.T) {
		head, _ := run(t, func(v *sdk.RunPolicyView) {
			v.HostMarks = &sdk.RunPolicyHostMarks{Inspected: []string{}, Terminated: []string{}, Outside: []string{}}
			v.Spec.AllowAllEgress = true
		})
		if !strings.Contains(head, "# Hosts not listed as Inspected pass through unread.\n") || strings.Contains(head, "pypi.org: ") || strings.Contains(head, "Inspected: Wardyn") {
			t.Errorf("allow-all header wrong:\n%s", head)
		}
	})
	t.Run("allow-all lists each host the proxy opens, then its meaning, then the allow-all line", func(t *testing.T) {
		head, _ := run(t, func(v *sdk.RunPolicyView) {
			v.HostMarks = &sdk.RunPolicyHostMarks{Inspected: []string{}, Terminated: []string{"api.github.com", "api.anthropic.com", "api.openai.com"}, Outside: []string{"api.github.com", "api.anthropic.com"}}
			v.Spec.AllowAllEgress = true
		})
		var at []int
		for _, want := range []string{"# api.github.com: Inspected\n", "# api.anthropic.com: Inspected\n", "# Inspected: Wardyn opens", "# Hosts not listed as Inspected pass through unread.\n"} {
			i := strings.Index(head, want)
			if i < 0 {
				t.Fatalf("missing %q in:\n%s", want, head)
			}
			at = append(at, i)
		}
		if !slices.IsSorted(at) || strings.Contains(head, "pypi.org: ") || strings.Contains(head, "api.openai.com") {
			t.Errorf("allow-all header out of order, or lists a terminated host that is not outside:\n%s", head)
		}
	})
}

// A secret that went in as its value is listed after the changes, as comments, so the output stays a policy file.
func TestRunPolicyHeaderLines_AsValue(t *testing.T) {
	v := sdk.RunPolicyView{Source: sdk.RunPolicySource{Kind: "inline"}, Complete: true}
	if got := strings.Join(runPolicyHeaderLines(v, ""), "\n"); strings.Contains(got, runPolicyAsValueHeader) {
		t.Errorf("no entry, yet the heading is printed:\n%s", got)
	}
	v.SecretsAsValue = []sdk.RunPolicySecretAsValue{
		{Kind: "env_secret", SecretName: "DEPLOY_TOKEN", Host: "api.example.com", Reason: "the host is not an exact entry of the run's allowlist"},
		{Kind: "file_secret", Host: "git.example.com", Reason: "the host already carries another credential", Delivery: "runner_resident"},
	}
	got := strings.Join(runPolicyHeaderLines(v, ""), "\n")
	want := "Went in as their value (no placeholder):\n" +
		"  env_secret DEPLOY_TOKEN for api.example.com: the host is not an exact entry of the run's allowlist\n" +
		"  file_secret (name hidden) for git.example.com, to the runner: the host already carries another credential"
	if !strings.Contains(got, want) {
		t.Errorf("header lines:\n%s\nwant to contain:\n%s", got, want)
	}
	view := recordedView()
	view.SecretsAsValue = v.SecretsAsValue
	out, err := execRunPolicy(t, policyViewServer(t, view, "alice", "alice"), view.RunID.String())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "# Went in as their value (no placeholder):\n#   env_secret DEPLOY_TOKEN for api.example.com: ") {
		t.Errorf("output:\n%s", out)
	}
}
