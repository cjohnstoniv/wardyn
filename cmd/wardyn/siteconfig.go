// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
	"github.com/spf13/cobra"
)

// siteConfigFieldsAfter066 names the SiteConfig keys added after 0.6.6 (mirrors
// internal/api/site_config.go's siteConfigFieldsAfter066 — kept as a separate
// literal because this package cannot import an internal/api unexported var;
// TestSiteConfigFieldsAfter066MatchesServer fails when the two lists differ). A key
// here that this file's JSON does not MENTION is exactly the shape
// carryForwardUnnamedSiteConfigFields preserves server-side; add a key here
// when you add one to internal/api's list.
var siteConfigFieldsAfter066 = []string{
	"upstream_proxy_no_proxy", "internal_hosts", "workspace_providers", "agent_providers",
	"model_providers", "sign_in_help_text", "sign_in_help_url", "branding", "policy_help", "components",
	"recording", "governance_max_depth", "macos_vm", "images", "sessions", "features", "desktop_watermark",
	"outage_allowance_minutes",
}

// omittedPostV066Fields reports which of siteConfigFieldsAfter066 raw (the
// file's own bytes, not the decoded struct) never MENTIONS — an absent key,
// not a present-but-empty one, since only absence triggers the server's
// carry-forward.
//
// A JSON `null` COUNTS AS OMITTED here, and that is not a liberty: these fields
// are pointers with `omitempty`, so `set` strict-decodes `null` into a nil
// pointer and re-marshals the document WITHOUT the key — the wire the server
// sees is byte-identical to an absent key, and it carries the old block forward.
// Reporting `null` as present printed nothing and let an operator believe they
// had cleared a block they had in fact preserved. (`{}` is the clear form on
// both doors — docs/OPERATIONS.md's provider-doors grid, DESKTOP.md's MDM row.)
func omittedPostV066Fields(raw []byte) ([]string, error) {
	var present map[string]json.RawMessage
	if err := json.Unmarshal(raw, &present); err != nil {
		return nil, err
	}
	var omitted []string
	for _, f := range siteConfigFieldsAfter066 {
		v, ok := present[f]
		if !ok || string(bytes.TrimSpace(v)) == "null" {
			omitted = append(omitted, f)
		}
	}
	return omitted, nil
}

// siteconfig.go — read/replace the operator-wide corporate baseline (upstream
// proxy ref, artifact-registry overrides, SCM hosts) from the host.
//
// Why this exists as a CLI: site-config lives in Postgres, so `make reset-all`
// (which deletes the volume) takes it with them. Without a host-side way to
// re-apply it, an operator who resets comes back up with the UI configured but
// corporate egress silently broken, and the only fix is to re-click through the
// wizard. `get` before a reset and `set` after makes it a two-command
// round-trip that scripts/up.sh can automate.
//
// This document never holds secret values — only secret NAMES (refs), so a
// captured site-config is safe to keep beside the repo. Restore the secrets
// themselves with `wardyn secret set`, which reads the value on stdin.

func siteConfigCmd(client clientFn) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "site-config",
		Short: "Get or replace the operator-wide corporate baseline (proxy / egress redirects / SCM hosts)",
		Long: "Read or replace the operator-wide corporate baseline. The document carries secret\n" +
			"NAMES, never secret values, so it is safe to save alongside the repo:\n\n" +
			"    wardyn site-config get > corp-baseline.json      # before a reset\n" +
			"    wardyn site-config set corp-baseline.json        # after `make setup`\n\n" +
			"`set` sends the whole document (the server contract), so edit what `get`\n" +
			"produced rather than sending a fragment. It does not restore everything `get`\n" +
			"printed: see `wardyn site-config set --help` for the parts it leaves as stored.",
	}
	cmd.AddCommand(siteConfigGetCmd(client), siteConfigSetCmd(client))
	return subcommandGroup(cmd)
}

func siteConfigGetCmd(client clientFn) *cobra.Command {
	return &cobra.Command{
		Use:   "get",
		Short: "Print the current site config as JSON",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := client().GetSiteConfig(cmd.Context())
			if err != nil {
				return err
			}
			return emitJSON(cmd.OutOrStdout(), cfg)
		},
	}
}

func siteConfigSetCmd(client clientFn) *cobra.Command {
	var clearFields []string
	cmd := &cobra.Command{
		Use:   "set [file]",
		Short: "Replace the site config from a JSON file (or stdin with '-')",
		Long: "Replace the site config from a JSON file (or stdin with '-').\n\n" +
			"A list or text field that is empty in the file (\"internal_hosts\": [], \"sign_in_help_text\": \"\") is not sent, so the stored value stays. " +
			"To clear one, name it with --clear (upstream_proxy_no_proxy, internal_hosts, sign_in_help_text, sign_in_help_url). " +
			"A field added after 0.6.6 that the file omits is left as stored, not cleared.\n\n" +
			"Some parts of the file are never applied, and the stored value stays: integrations, runners.enabled, " +
			"onboarding_completed_at, the egress baseline and recording level, which are governance writes " +
			"(PUT /api/v1/governance/egress-baseline and /api/v1/governance/recording), and the assistant settings " +
			"(PUT /api/v1/assistant/settings; a provider this file changes or removes loses its assistant mark). set warns about any integrations or runners.enabled the file " +
			"carries, and about onboarding_completed_at, the egress baseline, the recording level or the assistant settings only when the file's value differs " +
			"from the stored one.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			src := "-"
			if len(args) == 1 {
				src = args[0]
			}
			var raw []byte
			var err error
			if src == "-" {
				raw, err = io.ReadAll(cmd.InOrStdin())
			} else {
				raw, err = os.ReadFile(src)
			}
			if err != nil {
				return fmt.Errorf("read site config: %w", err)
			}
			// Strict decode, same shape as decodeSpecStrict in policy.go and as
			// the server's own decodeStrict. `set` REPLACES the whole document,
			// so a key a non-strict decode drops is not a no-op: the setting the
			// operator meant to write is absent from what we re-marshal, and the
			// stored one is deleted. The server can never catch the typo — it
			// only ever sees the fields that survived this decode.
			var cfg types.SiteConfig
			if err := decodeOneJSONStrict(bytes.NewReader(raw), &cfg); err != nil {
				return fmt.Errorf("parse site config JSON: %w", err)
			}
			// PutSiteConfig strips Integrations before the request (the server
			// 400s on a non-empty one and carries the STORED rows forward
			// instead), so a captured document's integrations are neither sent
			// nor restored. Say so — silence here reads as a restore that
			// happened.
			if n := len(cfg.Integrations); n > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %d integration(s) in this file were not applied — integrations are managed through their own endpoints (`/api/v1/integrations`, or Settings), never this document; the stored ones are left as they are\n", n)
			}
			// runners.enabled has its own audited super-admin route; PutSiteConfig strips it,
			// so a file naming it is not applied. Say so once.
			if cfg.Runners != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: runners.enabled in this file was not applied — turn runners on or off with `PUT /api/v1/runners/settings` (Admin → Runners); the stored value is left as it is\n")
			}
			// F285: a field this file's version predates (upstream_proxy_no_proxy,
			// internal_hosts, workspace_providers, agent_providers all landed after
			// 0.6.6) is left as the server already has it, not cleared — the same
			// carry-forward that protects integrations above, generalized to every
			// key an older `get` could not have written. Computed against the
			// FILE's own bytes (raw), not the decoded struct. A present-but-empty list
			// or string is dropped by omitempty on the way out, so it is reported
			// separately (emptyUnsentFields) and cleared only through --clear.
			omitted, err := omittedPostV066Fields(raw)
			if err != nil {
				return fmt.Errorf("parse site config JSON: %w", err)
			}
			unsent, err := emptyUnsentFields(raw, clearFields)
			if err != nil {
				return err
			}
			// A cleared field is named on the wire, so it is not left as-is.
			omitted = slices.DeleteFunc(omitted, func(f string) bool { return slices.Contains(clearFields, f) })
			res, err := client().PutSiteConfigClearing(cmd.Context(), cfg, clearFields)
			if err != nil {
				return err
			}
			out, dangling, onboardingIgnored := res.SiteConfig, res.DanglingSecretRefs, res.OnboardingCompletedAtIgnored
			// Printed only after a successful apply — an operator debugging a
			// rejected file doesn't need a note about fields that were never
			// reached.
			if len(unsent) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "note: this file has %s empty — an empty value is not sent, so the stored one is kept; pass --clear <field> to clear it\n", strings.Join(unsent, ", "))
			}
			if len(omitted) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "note: this file omits %s — left as the server already has it, not cleared; pass it explicitly to change it\n", strings.Join(omitted, ", "))
			}
			for _, name := range dangling {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: secret %q is referenced but not set — restore it with `wardyn secret set %s`\n", name, name)
			}
			// Same rule as the integrations warning above: onboarding_completed_at
			// is server-owned, so a captured document's copy is dropped on the
			// write (the server carries its OWN mark forward). Say so — silence
			// here reads as a restore that happened, and this file is exactly the
			// one an operator applies after a reset, when the mark it carries is
			// the pre-reset install's.
			if onboardingIgnored {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: onboarding_completed_at in this file was not applied — the setup flow owns that mark on this install; the stored one is left as it is\n")
			}
			// #1215: a valid branding.logo_path with no branding record to hold it
			// succeeded but attached nothing; say what makes it land.
			// The egress baseline is a governance write: the SDK sends the document without it and the
			// server keeps its own, so a baseline in this file that differs from the stored one did not land.
			if res.EgressBaselineIgnored {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: the egress baseline in this file was not applied — it is a governance write; set it with PUT /api/v1/governance/egress-baseline, and the stored one is left as it is\n")
			}
			// The recording level likewise: the SDK sends the document without it.
			if res.RecordingIgnored {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: the recording level in this file was not applied — it is a governance write; set it with PUT /api/v1/governance/recording, and the stored one is left as it is\n")
			}
			// The assistant settings likewise.
			if res.AssistantIgnored {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: the assistant settings in this file were not applied — set them with PUT /api/v1/assistant/settings; a provider this file changed or removed has lost its mark, and the other stored ones are left as they are\n")
			}
			if res.BrandingLogoPending {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: branding.logo_path was not attached — the console has no branding yet; save the Branding card (Admin view, Settings), then apply this file again\n")
			}
			for _, msg := range res.ModelProviderWarnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", msg)
			}
			return emitJSON(cmd.OutOrStdout(), out)
		},
	}
	cmd.Flags().StringSliceVar(&clearFields, "clear", nil, "clear a field the file cannot (upstream_proxy_no_proxy, internal_hosts, sign_in_help_text, sign_in_help_url); repeatable")
	return cmd
}

// emptyUnsentFields returns the clearable fields raw sets to their empty form
// and clearFields does not name. It refuses a --clear for a field the file
// also gives a value, since the two disagree about the intended result.
func emptyUnsentFields(raw []byte, clearFields []string) ([]string, error) {
	var present map[string]json.RawMessage
	if err := json.Unmarshal(raw, &present); err != nil {
		return nil, fmt.Errorf("parse site config JSON: %w", err)
	}
	for _, f := range clearFields {
		if _, ok := sdk.SiteConfigClearForms[f]; !ok {
			return nil, fmt.Errorf("--clear %q: not a clearable field (upstream_proxy_no_proxy, internal_hosts, sign_in_help_text, sign_in_help_url)", f)
		}
		if v, ok := present[f]; ok && !isEmptyJSON(v) && string(bytes.TrimSpace(v)) != "null" {
			return nil, fmt.Errorf("--clear %s conflicts with the value this file gives it; drop one", f)
		}
	}
	var unsent []string
	for _, f := range slices.Sorted(maps.Keys(sdk.SiteConfigClearForms)) {
		if v, ok := present[f]; ok && isEmptyJSON(v) && !slices.Contains(clearFields, f) {
			unsent = append(unsent, f)
		}
	}
	return unsent, nil
}

// isEmptyJSON reports whether v decodes to an empty list or an empty string, so
// `[ ]` and a multi-line empty list count the same as `[]`.
func isEmptyJSON(v json.RawMessage) bool {
	var d any
	if json.Unmarshal(v, &d) != nil {
		return false
	}
	switch x := d.(type) {
	case []any:
		return len(x) == 0
	case string:
		return x == ""
	}
	return false
}
