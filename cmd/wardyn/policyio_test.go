// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPolicyIO_YAMLEqualsJSON proves the YAML skin is exactly the JSON schema:
// an equivalent YAML and JSON document must decode to the same RunPolicySpec,
// and malformed input must error instead of silently yielding a zero spec.
func TestPolicyIO_YAMLEqualsJSON(t *testing.T) {
	const yamlDoc = `
allowed_domains:
  - api.anthropic.com
  - "*.anthropic.com"
first_use_approval: always_deny
min_confinement_class: CC1
auto_stop_after_sec: 900
`
	const jsonDoc = `{
  "allowed_domains": ["api.anthropic.com", "*.anthropic.com"],
  "first_use_approval": "always_deny",
  "min_confinement_class": "CC1",
  "auto_stop_after_sec": 900
}`

	fromYAML := decodeSpec(t, yamlDoc)
	fromJSON := decodeSpec(t, jsonDoc)
	if !reflect.DeepEqual(fromYAML, fromJSON) {
		t.Fatalf("YAML and JSON decoded to different specs:\n yaml=%+v\n json=%+v", fromYAML, fromJSON)
	}
	if fromYAML.FirstUseApproval.Normalize() != types.FirstUseAlwaysDeny {
		t.Fatalf("first_use_approval not carried through: %q", fromYAML.FirstUseApproval)
	}
	if fromYAML.MinConfinementClass != types.CC1 || fromYAML.AutoStopAfterSec != 900 {
		t.Fatalf("scalar fields lost: %+v", fromYAML)
	}

	if _, err := policyToJSON([]byte("allowed_domains: [oops\nunterminated")); err == nil {
		t.Fatal("expected malformed YAML to error, got nil")
	}
}

// TestReadPolicyFile_RejectsUnknownSpecField pins that readPolicyFile
// (backing `policy set -f`) decodes the spec
// strictly, so a misspelled field fails at authoring time instead of
// silently vanishing. Covers both the bare-spec shape and the full-body
// {"name":...,"spec":{...}} shape.
func TestReadPolicyFile_RejectsUnknownSpecField(t *testing.T) {
	dir := t.TempDir()

	bareSpec := dir + "/bare.json"
	writeFile(t, bareSpec, `{"allowed_domains":["example.com"],"min_confinement_klass":"CC1"}`)
	if _, err := readPolicyFile(nil, bareSpec, "my-policy"); err == nil {
		t.Fatal("bare spec with unknown field: expected an error, got nil")
	}

	fullBody := dir + "/full.json"
	writeFile(t, fullBody, `{"name":"my-policy","spec":{"allowed_domains":["example.com"],"min_confinement_klass":"CC1"}}`)
	if _, err := readPolicyFile(nil, fullBody, ""); err == nil {
		t.Fatal("full body with unknown spec field: expected an error, got nil")
	}
}

// TestReadPolicyFile_ToleratesStrayTopLevelKeys guards the negative: a file
// produced by `policy get --json` (id/created_at/updated_at alongside
// name/spec) must still round-trip into `policy set -f` — only the SPEC is
// decoded strict, not the enclosing body.
func TestReadPolicyFile_ToleratesStrayTopLevelKeys(t *testing.T) {
	dir := t.TempDir()
	file := dir + "/dump.json"
	writeFile(t, file, `{"id":"11111111-1111-1111-1111-111111111111","name":"my-policy",`+
		`"spec":{"allowed_domains":["example.com"],"min_confinement_class":"CC1"},`+
		`"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`)

	body, err := readPolicyFile(nil, file, "")
	if err != nil {
		t.Fatalf("readPolicyFile: %v", err)
	}
	if body.Name != "my-policy" || body.Spec.MinConfinementClass != types.CC1 {
		t.Errorf("body = %+v, want name=my-policy min_confinement_class=CC1", body)
	}
}

// TestPolicyReadersRefuseAFieldInTwoCases: a policy that writes one field in two letter cases (here
// with a long s, which encoding/json reads as an s) is refused by `policy set`, `run --policy-file`
// and `policy render` before anything is sent. The file is re-encoded with its keys sorted first, so
// the spelling that sorts last would otherwise be kept, and here empty the deny list.
func TestPolicyReadersRefuseAFieldInTwoCases(t *testing.T) {
	dir := t.TempDir()
	const twice = `the policy has the key "denied_domains" twice, written "denied_domains" and "denied_domainſ"`
	spec, specYAML, body := dir+"/spec.json", dir+"/spec.yaml", dir+"/body.json"
	writeFile(t, spec, `{"denied_domains":["evil.example"],"denied_domainſ":[]}`)
	writeFile(t, specYAML, "denied_domains: [evil.example]\ndenied_domainſ: []\n")
	writeFile(t, body, `{"name":"p","spec":{"denied_domains":["evil.example"]},"ſpec":{}}`)
	const specTwice = `parse policy body: the policy has the key "spec" twice, written "spec" and "ſpec"`
	for path, want := range map[string]string{spec: "parse policy JSON: " + twice, specYAML: "parse policy JSON: " + twice, body: specTwice} {
		if _, err := readPolicyFile(nil, path, "p"); err == nil || err.Error() != want {
			t.Errorf("policy set -f %s: %v, want %q", path, err, want)
		}
	}
	if _, err := readRunPolicyFile(spec); err == nil || err.Error() != "parse --policy-file "+spec+": "+twice {
		t.Errorf("run --policy-file: %v, want the field named twice", err)
	}
	for path, want := range map[string]string{spec: "invalid RunPolicySpec: " + twice, body: specTwice} {
		render := policyRenderCmd()
		render.SetArgs([]string{"-f", path})
		render.SetOut(&bytes.Buffer{})
		render.SetErr(&bytes.Buffer{})
		render.SilenceUsage = true
		if err := render.Execute(); err == nil || err.Error() != want {
			t.Errorf("policy render -f %s: %v, want %q", path, err, want)
		}
	}
	// One spelling in another case is read, as the server reads it.
	writeFile(t, spec, `{"Denied_Domains":["evil.example"]}`)
	if got, err := readRunPolicyFile(spec); err != nil || len(got.DeniedDomains) != 1 {
		t.Errorf("one spelling = %+v, %v; want the deny list read", got.DeniedDomains, err)
	}
}

func decodeSpec(t *testing.T, doc string) types.RunPolicySpec {
	t.Helper()
	j, err := policyToJSON([]byte(doc))
	if err != nil {
		t.Fatalf("policyToJSON: %v", err)
	}
	var spec types.RunPolicySpec
	if err := json.Unmarshal(j, &spec); err != nil {
		t.Fatalf("unmarshal spec: %v", err)
	}
	return spec
}

// TestPolicySet_DashReadsTheCommandsInput: `policy set -f -` reads what the command was given with SetIn, not the
// process's stdin, so a test that feeds input does not hang.
func TestPolicySet_DashReadsTheCommandsInput(t *testing.T) {
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		raw, _ := json.Marshal(req)
		sent = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"11111111-1111-1111-1111-111111111111","name":"from-input"}`))
	}))
	defer srv.Close()
	if _, _, err := runCLI(t, `{"name":"from-input","spec":{"allowed_domains":["example.com"]}}`,
		"policy", "set", "-f", "-", "--url", srv.URL, "--token", "tok"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sent, `"from-input"`) || !strings.Contains(sent, "example.com") {
		t.Errorf("the policy sent does not carry the input: %s", sent)
	}
}

// Every file reader stores what the file says: a date stays its text, and a number YAML 1.1 reads in another base
// is refused before anything is sent.
func TestFileReadersKeepWhatIsWritten(t *testing.T) {
	got, err := policyToJSON([]byte("name: 2026-12-01\nhold_seconds: 600\n"))
	if want := `{"hold_seconds":600,"name":"2026-12-01"}`; err != nil || string(got) != want {
		t.Errorf("policyToJSON = %s, %v, want %s", got, err, want)
	}
	const doc = "name: a\nhold_seconds: 0600\n"
	const want = `the number "0600" is ambiguous`
	_, policyErr := policyToJSON([]byte(doc))
	cmd := &cobra.Command{}
	cmd.SetIn(strings.NewReader(doc))
	_, workloadErr := readWorkloadDocs(cmd, "-")
	_, wallsErr := readWallsSpec(strings.NewReader(doc), "-")
	for reader, err := range map[string]error{"policy": policyErr, "workload": workloadErr, "walls": wallsErr} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s reader: err = %v, want %s", reader, err, want)
		}
	}
}
