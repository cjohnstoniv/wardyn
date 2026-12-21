// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// policyCmd manages run policies in the control plane. Any signed-in person may
// read policies; creating, replacing and deleting one is for an administrator
// (the server's operator-only routes). The server validates every spec before
// persisting it (a bad spec is rejected with HTTP 400). `set` reads the policy
// body from a JSON or YAML file (creating or replacing, per whether a
// <policy-id> is given); `render` converts either to canonical JSON.
func policyCmd(client clientFn) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "policy",
		Short: "Manage run policies (egress allowlist, confinement floor, eligible grants)",
	}

	var listJSON bool
	var listLimit, listOffset int
	list := &cobra.Command{
		Use:   "list",
		Short: "List all policies",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			policies, truncated, err := client().ListPoliciesPage(cmd.Context(), listPageOptsAt(listLimit, listOffset)...)
			if err != nil {
				return err
			}
			warnListTruncated(cmd, truncated, "policy", len(policies), listOffset)
			if listJSON {
				return emitJSON(cmd.OutOrStdout(), policies)
			}
			tw := newTab(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ID\tNAME\tMIN_CC\tFIRST_USE\tGRANTS\tUPDATED")
			for _, p := range policies {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n",
					p.ID, p.Name, p.Spec.MinConfinementClass,
					p.Spec.FirstUseApproval.Normalize(), len(p.Spec.EligibleGrants),
					p.UpdatedAt.Format(time.RFC3339))
			}
			return tw.Flush()
		},
	}
	list.Flags().BoolVar(&listJSON, "json", false, "emit raw JSON")
	list.Flags().IntVar(&listLimit, "limit", 0, "max rows to return (0 = server default page)")
	list.Flags().IntVar(&listOffset, "offset", 0, "skip this many rows (page forward past a truncated list)")

	get := &cobra.Command{
		Use:   "get <policy-id>",
		Short: "Show a policy's full spec as JSON",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("policy", args[0])
			if err != nil {
				return err
			}
			p, err := client().GetPolicy(cmd.Context(), id)
			if err != nil {
				return err
			}
			return emitJSON(cmd.OutOrStdout(), p)
		},
	}

	getDefault := &cobra.Command{
		Use:   "default",
		Short: "Show the control plane's configured default (ceiling) policy",
		Long: "Show the control plane's configured default policy — the ceiling applied to any run\n" +
			"created without a policy_id, and the same ceiling a member's inline policy is clamped\n" +
			"against. Previously this ceiling was not visible through the UI, CLI or API.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			spec, err := client().GetDefaultPolicy(cmd.Context())
			if err != nil {
				return err
			}
			return emitJSON(cmd.OutOrStdout(), spec)
		},
	}

	var setFile, setName string
	var setJSON, setOverwrite bool
	set := &cobra.Command{
		Use:   "set [policy-id] -f <file.json>",
		Short: "Create a policy (no id) or replace one by id, from a JSON file ({\"name\":..., \"spec\":{...}})",
		Long: "One upsert verb, like `secret set` and `site-config set`: no positional argument\n" +
			"creates a new policy; a <policy-id> replaces that policy's name and spec.\n" +
			"A replace sends the file's updated_at (as `policy get` prints it) and is refused\n" +
			"if the policy was saved since; --overwrite replaces whatever is stored now.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Validate a given id BEFORE reading/parsing the file: a malformed
			// id is a client-side mistake independent of the file's contents,
			// and should fail the same way regardless of whether the file
			// itself would also have been rejected.
			var id uuid.UUID
			hasID := len(args) == 1
			if hasID {
				var err error
				id, err = parseID("policy", args[0])
				if err != nil {
					return err
				}
			}
			body, err := readPolicyFile(cmd.InOrStdin(), setFile, setName)
			if err != nil {
				return err
			}
			var p sdk.PolicySaved
			verb := "created"
			if hasID {
				verb = "updated"
				p, err = replacePolicy(cmd.Context(), client(), id, body, setOverwrite)
			} else {
				p, err = client().CreatePolicy(cmd.Context(), body)
			}
			if err != nil {
				return err
			}
			if setJSON {
				return emitJSON(cmd.OutOrStdout(), p)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s policy %s (%q, min %s)\n", verb, p.ID, p.Name, p.Spec.MinConfinementClass)
			printMissingRequirements(cmd.ErrOrStderr(), p.Requirements)
			return nil
		},
	}
	set.Flags().StringVarP(&setFile, "file", "f", "", "path to a JSON or YAML policy body (use '-' for stdin)")
	set.Flags().StringVar(&setName, "name", "", "policy name (overrides/supplies the name in the file)")
	set.Flags().BoolVar(&setJSON, "json", false, "emit the resulting policy as JSON")
	set.Flags().BoolVar(&setOverwrite, "overwrite", false, "replace the stored policy whatever it holds now, instead of only the version whose updated_at the file carries")
	_ = set.MarkFlagRequired("file")

	del := &cobra.Command{
		Use:   "delete <policy-id>",
		Short: "Delete a policy",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("policy", args[0])
			if err != nil {
				return err
			}
			if err := client().DeletePolicy(cmd.Context(), id); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "policy %s deleted\n", args[0])
			return nil
		},
	}

	cmd.AddCommand(list, get, getDefault, set, del, policyRenderCmd(), policyCheckCmd(client))
	return subcommandGroup(cmd)
}

// policyRenderCmd converts a JSON or YAML policy (full body or bare spec) to
// canonical JSON. Purely local — it never talks to the control plane; its job is
// to surface a bad spec at authoring time instead of at launch, so it decodes
// strictly (DisallowUnknownFields), mirroring the server's validator.
func policyRenderCmd() *cobra.Command {
	var renderFile string
	render := &cobra.Command{
		Use:   "render -f <file>",
		Short: "Convert a JSON or YAML policy spec to canonical JSON (strict: a misspelled field fails here, not at launch)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var raw []byte
			var err error
			if renderFile == "-" {
				raw, err = io.ReadAll(cmd.InOrStdin())
			} else {
				raw, err = os.ReadFile(renderFile)
			}
			if err != nil {
				return fmt.Errorf("read policy file: %w", err)
			}
			jsonBytes, err := policyToJSON(raw)
			if err != nil {
				return err
			}
			// Accept a bare spec or a {"spec":{...}} body; isolate the spec.
			specBytes := jsonBytes
			if hasSpec(jsonBytes) {
				var body struct {
					Spec json.RawMessage `json:"spec"`
				}
				if err := json.Unmarshal(jsonBytes, &body); err != nil {
					return fmt.Errorf("parse policy body: %w", err)
				}
				if err := types.RefuseRepeatedJSONKeysFor(jsonBytes, "the policy", &body); err != nil {
					return fmt.Errorf("parse policy body: %w", err)
				}
				specBytes = body.Spec
			}
			// Strict decode so an unknown/misspelled field is caught locally,
			// mirroring the server's DisallowUnknownFields validator.
			spec, err := decodeSpecStrict(specBytes)
			if err != nil {
				return fmt.Errorf("invalid RunPolicySpec: %w", err)
			}
			out, err := json.MarshalIndent(spec, "", "  ")
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(out))
			return nil
		},
	}
	render.Flags().StringVarP(&renderFile, "file", "f", "", "path to a JSON or YAML policy or spec (use '-' for stdin)")
	_ = render.MarkFlagRequired("file")
	return render
}

// replacePolicy replaces policy id with body, guarded by the updated_at the file
// carried, so a file from before a later save is refused. With overwrite the
// guard is the stored updated_at, read just before, so it replaces whatever the
// policy holds now.
func replacePolicy(ctx context.Context, c *sdk.Client, id uuid.UUID, body sdk.PolicyRequest, overwrite bool) (sdk.PolicySaved, error) {
	if overwrite {
		cur, err := c.GetPolicy(ctx, id)
		if err != nil {
			return sdk.PolicySaved{}, err
		}
		body.ExpectedUpdatedAt = &cur.UpdatedAt
	}
	if body.ExpectedUpdatedAt == nil {
		return sdk.PolicySaved{}, fmt.Errorf("the file has no updated_at: start from `wardyn policy get %s`, or pass --overwrite to replace the stored policy whatever it holds now", id)
	}
	return c.UpdatePolicy(ctx, id, body)
}

// readPolicyFile parses a JSON policy body from path ("-" means in, the command's input). The file
// may contain a full body ({"name":..., "spec":{...}}) or a bare spec object;
// when the top-level "spec" key is absent the whole document is treated as the
// spec. A non-empty nameOverride always wins over any name in the file. The
// enclosing body is parsed loosely (a `policy get --json` dump carries stray
// top-level keys like "id" that a round-trip edit should tolerate), but the spec
// itself is decoded STRICT — see decodeSpecStrict — so a
// misspelled/unknown spec field fails here, at authoring time, instead of
// silently vanishing into a policy the operator believes enforces it. A
// top-level "updated_at" becomes ExpectedUpdatedAt, so a replace from an older
// dump is refused instead of undoing a later save.
func readPolicyFile(in io.Reader, path, nameOverride string) (sdk.PolicyRequest, error) {
	var raw []byte
	var err error
	if path == "-" {
		raw, err = io.ReadAll(in)
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return sdk.PolicyRequest{}, fmt.Errorf("read policy file: %w", err)
	}
	// Accept JSON or YAML: normalize to canonical JSON so the shape probe and the
	// unmarshals below (and the server's strict validator) all see one format.
	if raw, err = policyToJSON(raw); err != nil {
		return sdk.PolicyRequest{}, fmt.Errorf("parse policy file: %w", err)
	}

	var body sdk.PolicyRequest
	specBytes := raw
	if hasSpec(raw) {
		// Full body shape: pull out the name loosely and isolate the spec bytes
		// for strict decoding below.
		var probe struct {
			Name      string          `json:"name"`
			Spec      json.RawMessage `json:"spec"`
			UpdatedAt *time.Time      `json:"updated_at"`
		}
		if perr := json.Unmarshal(raw, &probe); perr != nil {
			return sdk.PolicyRequest{}, fmt.Errorf("parse policy body: %w", perr)
		}
		if perr := types.RefuseRepeatedJSONKeysFor(raw, "the policy", &probe); perr != nil {
			return sdk.PolicyRequest{}, fmt.Errorf("parse policy body: %w", perr)
		}
		body.Name = probe.Name
		specBytes = probe.Spec
		body.ExpectedUpdatedAt = probe.UpdatedAt
	}
	spec, serr := decodeSpecStrict(specBytes)
	if serr != nil {
		return sdk.PolicyRequest{}, fmt.Errorf("parse policy JSON: %w", serr)
	}
	body.Spec = spec

	if nameOverride != "" {
		body.Name = nameOverride
	}
	if body.Name == "" {
		return sdk.PolicyRequest{}, fmt.Errorf("policy name is required (set \"name\" in the file or pass --name)")
	}
	return body, nil
}

// decodeSpecStrict decodes canonical JSON into a RunPolicySpec, rejecting any
// field the type doesn't recognize (DisallowUnknownFields) — the same shape as
// the server's own strict validator. Shared by readPolicyFile (`policy set`),
// the --policy-file branch of `run`, and policyRenderCmd, so a misspelled spec
// field fails identically wherever it's authored. An empty or null spec is
// refused, so a missing or truncated source never renders as a policy; `{}` is
// a spec that sets nothing.
func decodeSpecStrict(raw []byte) (types.RunPolicySpec, error) {
	if t := bytes.TrimSpace(raw); len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return types.RunPolicySpec{}, errors.New("the policy spec is empty or null: write {} for a spec that sets nothing")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var spec types.RunPolicySpec
	if err := dec.Decode(&spec); err != nil {
		return types.RunPolicySpec{}, err
	}
	// The decode kept the last of a field written in two letter cases, so a restriction written
	// under the other spelling would be dropped. A key written twice in one case never gets here:
	// policyToJSON refuses it.
	if err := types.RefuseRepeatedJSONKeysFor(raw, "the policy", &spec); err != nil {
		return types.RunPolicySpec{}, err
	}
	return spec, nil
}

// readRunPolicyFile reads --policy-file as the inline RunPolicySpec.
func readRunPolicyFile(policyFile string) (types.RunPolicySpec, error) {
	data, err := os.ReadFile(policyFile)
	if err != nil {
		return types.RunPolicySpec{}, fmt.Errorf("read --policy-file: %w", err)
	}
	// Accept JSON or YAML: bridge to canonical JSON, then unmarshal the
	// same json-tagged spec the server validates.
	if data, err = policyToJSON(data); err != nil {
		return types.RunPolicySpec{}, fmt.Errorf("parse --policy-file %s: %w", policyFile, err)
	}
	// Strict decode (DisallowUnknownFields, shared with `policy set`/
	// `policy render`): a misspelled spec field fails here, not as a
	// silently-dropped setting the server never sees.
	spec, err := decodeSpecStrict(data)
	if err != nil {
		return types.RunPolicySpec{}, fmt.Errorf("parse --policy-file %s: %w", policyFile, err)
	}
	return spec, nil
}

// hasSpec reports whether the JSON document has a top-level "spec" key.
func hasSpec(raw []byte) bool {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return false
	}
	_, ok := probe["spec"]
	return ok
}

// printMissingRequirements tells a saver which stored secrets their policy
// names that the saver has not stored. The save is not refused for them, but the
// first run on the policy fails at launch.
func printMissingRequirements(w io.Writer, reqs []sdk.ComponentRequirement) {
	for _, r := range reqs {
		if r.Status == "missing" {
			fmt.Fprintf(w, "warning: %s %q is not stored yet; a run on this policy fails at launch until it is (wardyn secret set %s)\n", r.Kind, r.Name, r.Name)
		}
	}
}
