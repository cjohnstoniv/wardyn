// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// sessionCmd is D16's admin surface for "revoke a human now" — see
// pkg/client's RevokeSessions doc comment and internal/api/sessions.go's
// handleRevokeSessions for what actually happens server-side (a stateless
// OIDC session cookie has no row to delete, so this stamps a cutoff the
// server checks on every authenticated request going forward).
func sessionCmd(client clientFn) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "session",
		Short: "Manage active OIDC/console sessions",
	}

	var sub string
	var all, sessionsOnly bool
	revoke := &cobra.Command{
		Use:   "revoke",
		Short: "Revoke active sessions — logout-all for one principal (--sub) or everyone (--all)",
		Long: "Revoke active OIDC console sessions. A session cookie is stateless (no server-side\n" +
			"row to delete), so this stamps a cutoff time: any session for the target issued\n" +
			"at or before that moment stops authenticating on its VERY NEXT request, rather\n" +
			"than lingering until the cookie's own expiry.\n\n" +
			"Both arms ALSO revoke API tokens: --sub revokes every unrevoked wdn_ token that\n" +
			"principal holds; --all revokes EVERY unrevoked token in the deployment — the\n" +
			"calling admin's own included (a token is a human's session in another form).\n\n" +
			"--sessions-only (with --sub) ends only the person's browser and CLI sign-ins, with the tokens\n" +
			"the CLI sign-ins hold: their personal API tokens and SSH keys, and the service identities they\n" +
			"sponsor, keep working. To stop a service identity too, run `wardyn service-identity update <name> --suspend`.\n\n" +
			"Requires an OIDC deployment with the session-revocation store wired (404 otherwise).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			switch {
			case all && sub != "":
				return fmt.Errorf("pass exactly one of --sub or --all, not both")
			case sessionsOnly && sub == "":
				return fmt.Errorf("--sessions-only goes with --sub")
			case all:
				if err := client().RevokeSessions(cmd.Context(), "", true); err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), "revoked every active session and every API token in the deployment, yours included")
			case sub != "" && sessionsOnly:
				if err := client().RevokeSessionsOnly(cmd.Context(), sub); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "ended the browser and CLI sign-ins of %q; their API tokens, SSH keys and sponsored service identities keep working\n", sub)
			case sub != "":
				if err := client().RevokeSessions(cmd.Context(), sub, false); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "revoked the active sessions and API tokens of %q\n", sub)
			default:
				return fmt.Errorf("pass --sub <principal> or --all")
			}
			return nil
		},
	}
	revoke.Flags().StringVar(&sub, "sub", "", "revoke this principal's active sessions and API tokens (the OIDC sub/email)")
	revoke.Flags().BoolVar(&all, "all", false, "revoke every active session and every API token in the deployment, yours included")
	revoke.Flags().BoolVar(&sessionsOnly, "sessions-only", false, "with --sub: end only their browser and CLI sign-ins, keeping their API tokens and SSH keys")

	cmd.AddCommand(revoke, sessionListCmd(client))
	return subcommandGroup(cmd)
}

// sessionListCmd lists every API token in the deployment — the nearest
// enumerable stand-in for "active sessions" that exists: an OIDC session
// cookie is a stateless signed value with no server-side row (see this file's
// own doc comment), so there is nothing to list there, but `revoke`'s own
// --all already treats a token as "a human's session in another form" and
// GET /api/v1/tokens is the one place that population is actually listable.
//
// Raw HTTP, not the SDK: pkg/client's own package doc (client.go) lists
// /api/v1/tokens among the admin-tier families it deliberately does not
// wrap. attach.go's mintAttachTicket follows the same pattern for its own
// deliberately-unwrapped family.
func sessionListCmd(client clientFn) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List every API token in the deployment (the nearest enumerable analog to a session)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			toks, err := listAllAPITokens(cmd.Context(), client())
			if err != nil {
				return err
			}
			if asJSON {
				if toks == nil {
					toks = []types.APIToken{}
				}
				return emitJSON(cmd.OutOrStdout(), toks)
			}
			tw := newTab(cmd.OutOrStdout())
			// ID prints in FULL, not short() — it is the id DELETE
			// /api/v1/tokens/{id} (an admin's own revoke door) takes, so
			// truncating it here would break the obvious list -> copy -> revoke
			// flow the same way short()'s own doc warns against for run/policy ids.
			fmt.Fprintln(tw, "ID\tPRINCIPAL\tROLE\tNAME\tCREATED\tLAST_USED\tSTATE\tKIND")
			for _, t := range toks {
				state := tokenState(t, time.Now())
				lastUsed := "-"
				if t.LastUsedAt != nil {
					lastUsed = t.LastUsedAt.Format(time.RFC3339)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					t.ID, t.Principal, t.Role, t.Name, t.CreatedAt.Format(time.RFC3339), lastUsed, state, tokenKind(t))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit raw JSON")
	return cmd
}

// tokenState is a token's state in the listing: revoked first, then expired (the server refuses an expired token at
// authentication, so it is not active), else active.
func tokenState(t types.APIToken, now time.Time) string {
	switch {
	case t.RevokedAt != nil:
		return "revoked"
	case t.ExpiresAt != nil && !t.ExpiresAt.After(now):
		return "expired"
	}
	return "active"
}

// listAllAPITokens fetches GET /api/v1/tokens directly — see sessionListCmd's
// doc comment for why this bypasses the SDK. Mirrors mintAttachTicket's own
// direct-request shape (attach.go), but a non-2xx here is always decisive
// (this route exists on every deployment new enough to have `session`), so
// it is always returned as an *sdk.APIError rather than treated as
// inconclusive.
func listAllAPITokens(ctx context.Context, c *sdk.Client) ([]types.APIToken, error) {
	var all []types.APIToken
	seen := map[uuid.UUID]bool{}
	// The window is over stored rows, so a page can be short: the next one starts a whole page on. The pages
	// are not a snapshot, so a token that moved between reads is listed once.
	for offset := 0; ; offset += tokenPageLimit {
		page, more, err := listAPITokensPage(ctx, c, offset)
		if err != nil {
			return nil, err
		}
		for _, t := range page {
			if !seen[t.ID] {
				seen[t.ID] = true
				all = append(all, t)
			}
		}
		if !more {
			return all, nil
		}
	}
}

// listAPITokensPage reads one page of GET /api/v1/tokens, starting at offset, and reports whether the
// server marked it truncated (a further page exists).
func listAPITokensPage(ctx context.Context, c *sdk.Client, offset int) ([]types.APIToken, bool, error) {
	target := fmt.Sprintf("%s/api/v1/tokens?limit=%d&offset=%d", strings.TrimRight(c.BaseURL, "/"), tokenPageLimit, offset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, false, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := rawHTTPClient(c).Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// Same 2 KiB error-body cap pkg/client's own maxErrBody uses (unexported,
		// so mirrored here — see mintAttachTicket's identical local constant in
		// attach.go): an error body is diagnostic display, never the payload, so
		// a hostile or oversized one must not be read in full.
		const maxSessionsErrBody = 2048
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxSessionsErrBody))
		return nil, false, sdk.NewAPIError(resp.StatusCode, body)
	}
	var toks []types.APIToken
	if err := json.NewDecoder(resp.Body).Decode(&toks); err != nil {
		return nil, false, fmt.Errorf("decode /api/v1/tokens response: %w", err)
	}
	return toks, resp.Header.Get("X-Wardyn-Truncated") == "true", nil
}

// tokenPageLimit is the page size the token inventory reads ask for; the server's own cap is the same.
const tokenPageLimit = 1000
