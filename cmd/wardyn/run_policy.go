// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	yaml "gopkg.in/yaml.v3"

	"github.com/cjohnstoniv/wardyn/internal/egress/domainmatch"
	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// The wording is the approved packet's (S-3..S-10, S-12, S-14..S-23, S-27,
// S-28, S-30, S-33, S-49, S-50). Change it there first.
const (
	runPolicyShort = "Show the policy a run got when it started, as YAML"
	runPolicyLong  = `Shows where a run's policy came from, what Wardyn changed when the run started, and the policy itself as YAML. ` +
		`If you're an admin, you can reuse the YAML as is with "wardyn run --policy-file", unless the run used an organization component's shared secret: ` +
		`then the YAML is a record of the run, not a policy to reuse, and you select the component again on the new run. ` +
		`Anyone else sees hidden values as <redacted> and fills them in first.`

	runPolicyNotYet = "Wardyn records this run's policy when its sandbox is set up. This run hasn't reached that step."
	runPolicyNever  = "This run stopped before its sandbox was set up, so no policy was applied to it."
	runPolicyOlder  = "This run started before Wardyn recorded each change, so some changes may not be listed."
	runPolicyHidden = "Values shown as <redacted> are hidden from you. Fill them in before using this as a policy."
	// runPolicyShared is printed when a grant carries the shared mark Wardyn sets
	// for an organization component's secret: policy validation refuses that mark.
	runPolicyShared = "This run used an organization component's shared secret. This is a record of the run, not a policy to reuse: Wardyn refuses a policy that sets shared. Select the component again on the new run."
	runPolicyHeader = "Changed when the run started"
	// runPolicyAsValueHeader heads the secrets that went in as their value although a placeholder switch was on (#3741).
	runPolicyAsValueHeader = "Went in as their value (no placeholder):"

	// The host marks (#2956). The console's SUMMARY in policy-tab-copy.ts holds the same strings.
	runPolicyInspected             = "Inspected"
	runPolicyPartlyInspected       = "Partly inspected"
	runPolicyTunnelOnly            = "Tunnel only"
	runPolicyInspectedMeaning      = "Wardyn opens this traffic to add a credential or check it, so the sandbox must trust Wardyn's certificate."
	runPolicyPartlyMeaning         = "Wardyn opens only the destinations listed with it, so the sandbox must trust Wardyn's certificate for them. The rest of what this entry allows passes through unread."
	runPolicyPartlyUnlistedMeaning = "Wardyn opens some of the destinations this entry allows, and this record does not list which. The sandbox must trust Wardyn's certificate for those. The rest passes through unread."
	runPolicyTunnelOnlyMeaning     = "Wardyn passes this traffic through without reading it. It sees only the host name. Wardyn leaves the TLS connection intact, but a corporate upstream proxy that inspects traffic can still break an app that pins its certificate."
	runPolicyTunnelOnlyAllowAll    = "Hosts not listed as Inspected pass through unread."
)

// runPolicyCmd returns `wardyn run policy <run-id> [--json]`. The header lines
// are YAML comments, so the output redirected to a file is a policy file: as is
// for an admin, a starting point for anyone else (runPolicyHidden says so). A
// run with a shared component grant is the exception: runPolicyShared says its
// output is a record.
func runPolicyCmd(client clientFn) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "policy <run-id>",
		Short: runPolicyShort,
		Long:  runPolicyLong,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("run", args[0])
			if err != nil {
				return err
			}
			c := client()
			view, err := c.GetRunPolicy(cmd.Context(), id)
			if err != nil {
				return err
			}
			if asJSON {
				return emitJSON(cmd.OutOrStdout(), view)
			}
			// Never an empty file behind `> p.yaml`: no policy is an error.
			switch view.State {
			case sdk.RunPolicyViewNotYet:
				//lint:ignore ST1005 the sentence the operator reads, as written in the approved copy; it ends as a sentence does
				return errors.New(runPolicyNotYet)
			case sdk.RunPolicyViewNever:
				//lint:ignore ST1005 the sentence the operator reads, as written in the approved copy; it ends as a sentence does
				return errors.New(runPolicyNever)
			}
			body, err := runPolicyYAML(view)
			if err != nil {
				return err
			}
			person := ""
			if slices.ContainsFunc(view.Changes, func(ch sdk.RunPolicyChange) bool { return ch.Cause == "limits" }) {
				if person, err = limitsPerson(cmd, c, id); err != nil {
					return err
				}
			}
			out := cmd.OutOrStdout()
			for _, line := range runPolicyHeaderLines(view, person) {
				fmt.Fprintln(out, "# "+line)
			}
			_, err = out.Write(body)
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the full response as JSON")
	return cmd
}

// limitsPerson is who the limits belong to when the reader is not that person:
// "" for the run's own creator, else the creator. When the run cannot be read
// the command fails: guessing would print "your limits" for somebody else's run.
// A failed identity lookup reads as the creator, for the same reason.
func limitsPerson(cmd *cobra.Command, c *sdk.Client, id uuid.UUID) (string, error) {
	run, err := c.GetRun(cmd.Context(), id)
	if err != nil {
		return "", err
	}
	raw, err := c.Me(cmd.Context())
	if err != nil {
		return run.CreatedBy, nil
	}
	var me struct {
		Principal string `json:"principal"`
	}
	if json.Unmarshal(raw, &me) == nil && me.Principal != "" && me.Principal == run.CreatedBy {
		return "", nil
	}
	return run.CreatedBy, nil
}

// runPolicyHeaderLines is the comment block above the YAML: where the policy
// started, what changed and why, then the two caveats that apply.
func runPolicyHeaderLines(v sdk.RunPolicyView, person string) []string {
	lines := []string{runPolicySourceLine(v.Source)}
	if v.Source.Preset != "" {
		lines = append(lines, fmt.Sprintf("Launched from the preset %q, version %d.", v.Source.Preset, v.Source.PresetVersion))
	}
	if len(v.Changes) > 0 {
		lines = append(lines, runPolicyHeader)
		for _, ch := range v.Changes {
			lines = append(lines, runPolicyChangeLabel(ch, person)+": "+strings.Join(runPolicyEntries(ch), ", "))
		}
	}
	if len(v.SecretsAsValue) > 0 {
		lines = append(lines, runPolicyAsValueHeader)
		for _, e := range v.SecretsAsValue {
			name := e.SecretName
			if name == "" {
				name = "(name hidden)"
			}
			to := ""
			if e.Delivery == "runner_resident" {
				to = ", to the runner"
			}
			lines = append(lines, "  "+e.Kind+" "+name+" for "+e.Host+to+": "+e.Reason)
		}
	}
	lines = append(lines, runPolicyHostLines(v)...)
	if !v.Complete {
		lines = append(lines, runPolicyOlder)
	}
	if v.Redacted {
		lines = append(lines, runPolicyHidden)
	}
	if runPolicyHasSharedGrant(v.Spec) {
		lines = append(lines, runPolicyShared)
	}
	return lines
}

// runPolicyHostLines marks each allowed host Inspected, Partly inspected (with the destinations opened) or Tunnel only, then each host the proxy opens
// outside the allowlist as Inspected, then says what each mark means. Nothing for a run that recorded
// no marks. Under allow-all, the hosts the proxy opens outside the allowlist as Inspected, then the one
// line that says every host not listed passes through unread.
func runPolicyHostLines(v sdk.RunPolicyView) []string {
	if v.HostMarks == nil || v.Spec == nil {
		return nil
	}
	var lines []string
	if v.Spec.AllowAllEgress {
		for _, host := range v.HostMarks.Outside {
			lines = append(lines, host+": "+runPolicyInspected)
		}
		if len(v.HostMarks.Outside) > 0 {
			lines = append(lines, runPolicyInspected+": "+runPolicyInspectedMeaning)
		}
		return append(lines, runPolicyTunnelOnlyAllowAll)
	}
	var inspected, partlyListed, partlyUnlisted, tunnel bool
	for _, host := range v.Spec.AllowedDomains {
		mark := runPolicyTunnelOnly
		subset, partial := v.HostMarks.Partial[host]
		isInspected := slices.Contains(v.HostMarks.Inspected, host)
		// A record with no partial (an older server, or a current one with no partly-opened entry) puts an entry in
		// Inspected when the proxy opened any of it. Read as the server itself reads such a record (scopedHostMarks):
		// a wildcard is opened in part, which hosts unknown; a host with no port is opened whole only when terminated
		// lists that host on every port, else in part, on the ports listed.
		if isInspected && v.HostMarks.Partial == nil {
			if sub, whole := legacyOpened(host, v.HostMarks.Terminated); !whole {
				partial, subset = true, sub
			}
		}
		switch {
		case partial:
			mark = runPolicyPartlyInspected
			if len(subset) > 0 {
				mark += " (opens " + strings.Join(subset, ", ") + ")"
				partlyListed = true
			} else {
				partlyUnlisted = true
			}
		case isInspected:
			mark, inspected = runPolicyInspected, true
		default:
			tunnel = true
		}
		lines = append(lines, host+": "+mark)
	}
	for _, host := range v.HostMarks.Outside {
		lines = append(lines, host+": "+runPolicyInspected)
		inspected = true
	}
	if inspected {
		lines = append(lines, runPolicyInspected+": "+runPolicyInspectedMeaning)
	}
	if partlyListed {
		lines = append(lines, runPolicyPartlyInspected+": "+runPolicyPartlyMeaning)
	}
	if partlyUnlisted {
		lines = append(lines, runPolicyPartlyInspected+": "+runPolicyPartlyUnlistedMeaning)
	}
	if tunnel {
		lines = append(lines, runPolicyTunnelOnly+": "+runPolicyTunnelOnlyMeaning)
	}
	return lines
}

// legacyOpened reads an Inspected entry of a record with no partial against its terminated list: whole for a host
// and port, or for a host with no port that terminated lists with no port; else the terminated host:port entries of
// that host (none for a wildcard, whose hosts cannot be told from here). The entry and each terminated host are
// normalised by domainmatch.Classify, the function the server reads them with: an entry is stored as it was typed
// ("PyPI.org", "pypi.org.") and terminated lists hosts as the proxy spells them.
func legacyOpened(entry string, terminated []string) ([]string, bool) {
	exact, wild, port := domainmatch.Classify(entry)
	if wild != "" {
		return nil, false
	}
	if port != 0 {
		return nil, true
	}
	var sub []string
	for _, t := range terminated {
		host, _, tport := domainmatch.Classify(t)
		if host != exact {
			continue
		}
		if tport == 0 {
			return nil, true
		}
		sub = append(sub, t)
	}
	return sub, false
}

// runPolicyHasSharedGrant reports whether any grant carries "shared": true in its
// scope, the mark validatePolicySpec refuses in an authored policy.
func runPolicyHasSharedGrant(spec *types.RunPolicySpec) bool {
	if spec == nil {
		return false
	}
	return slices.ContainsFunc(spec.EligibleGrants, func(g types.GrantSpec) bool {
		var sc struct {
			Shared bool `json:"shared"`
		}
		return json.Unmarshal(g.Scope, &sc) == nil && sc.Shared
	})
}

func runPolicySourceLine(s sdk.RunPolicySource) string {
	switch {
	case s.Kind == "stored" && s.Deleted && s.Name != "":
		return fmt.Sprintf("Started from the saved policy %q, which has since been deleted.", s.Name)
	case s.Kind == "stored" && s.Deleted:
		return "Started from a saved policy that has since been deleted."
	case s.Kind == "stored" && s.Name != "":
		return fmt.Sprintf("Started from the saved policy %q.", s.Name)
	case s.Kind == "inline":
		return "Started from a policy written for this run."
	case s.Kind == "default":
		return "Started from your organization's default policy."
	case s.Kind == "unit" && s.Name != "":
		return fmt.Sprintf("Started from the %s governance unit.", s.Name)
	case s.Kind == "unit":
		// A profile since deleted: the console says the same (policy-tab.tsx).
		return "Started from your organization's default policy."
	}
	return "Wardyn set this policy for this run."
}

// runPolicyChangeLabel is the heading a cause sits under. person is "" when the
// reader owns the run.
func runPolicyChangeLabel(ch sdk.RunPolicyChange, person string) string {
	switch ch.Cause {
	case "limits":
		if person == "" {
			return "Narrowed to fit your limits"
		}
		return "Narrowed to fit the limits set for " + person
	case "workspace":
		return "Added for the workspace"
	case "component":
		return "Added for an attached component"
	case "source_control":
		return "Added so the run can reach its code"
	case "git_broker":
		return "Routed through Wardyn's GitHub connection"
	case "model_access":
		return "Added so the agent can reach its model"
	case "mirror":
		return "Switched to your organization's package mirror"
	case "unit":
		return fmt.Sprintf("Limited by the %s governance unit", ch.Unit)
	case "restart":
		if ch.At != nil {
			return "Blocked when the run was restarted on " + ch.At.Format("Jan 2, 2006")
		}
		return "Blocked when the run was restarted"
	case "org_disk":
		return "Disk size set from your organization's default"
	}
	return "Set by Wardyn when the run started"
}

// runPolicyEntries lists what a change added, then what it removed. A host
// reads as itself; an entry of any other field is named by its field, as
// "field=entry".
func runPolicyEntries(ch sdk.RunPolicyChange) []string {
	name := func(e string) string {
		if ch.Field == "allowed_domains" || ch.Field == "denied_domains" {
			return e
		}
		return ch.Field + "=" + e
	}
	var out []string
	for _, e := range ch.Added {
		out = append(out, name(e))
	}
	for _, e := range ch.Removed {
		out = append(out, name(e))
	}
	return out
}

// runPolicyYAML is the spec as a YAML document in the spec's own key order.
// The JSON encoding is parsed as YAML (a superset) into a node tree and its
// flow style cleared, which keeps the order a map round trip would lose.
func runPolicyYAML(v sdk.RunPolicyView) ([]byte, error) {
	if v.Spec == nil {
		return nil, errors.New("the server returned no policy for this run")
	}
	raw, err := json.Marshal(v.Spec)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("render policy as YAML: %w", err)
	}
	clearYAMLStyle(&doc)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("render policy as YAML: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func clearYAMLStyle(n *yaml.Node) {
	n.Style = 0
	for _, c := range n.Content {
		clearYAMLStyle(c)
	}
}
