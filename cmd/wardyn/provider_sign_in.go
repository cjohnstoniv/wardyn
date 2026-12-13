// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/spf13/cobra"

	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// providerCmd returns `wardyn provider`: the caller's own model provider steps.
func providerCmd(client clientFn) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "provider",
		Short: "Sign in to a model provider",
	}
	cmd.AddCommand(providerSignInCmd(client))
	return subcommandGroup(cmd)
}

// providerSignInCmd returns `wardyn provider sign-in <provider-id>`: an AWS
// sign-in wardynd runs itself, from a shell.
func providerSignInCmd(client clientFn) *cobra.Command {
	var wait bool
	var account, role string
	cmd := &cobra.Command{
		Use:   "sign-in <provider-id>",
		Short: "Sign in to a bedrock_sso model provider and print AWS's link and code",
		Long: `Start your own AWS sign-in for a bedrock_sso model provider and print AWS's
verification page and code. Approve the code in your own browser: it is a
device-code sign-in, and whoever approves the code signs the session in.

With --wait, wait for the approval at the interval the server gives. If the
provider pins no account and role and the session reaches more than one, the
choices are printed; give --account and --role (with --wait) to choose one.
Works when the server runs AWS sign-ins itself (WARDYN_AWS_SIGNIN=server); a
server that runs them in a sign-in sandbox answers that sandbox's run id.
A refusal exits non-zero and names its reason.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if (account == "") != (role == "") || (account != "" && !wait) {
				return errors.New("--account and --role go together, with --wait")
			}
			c, out := client(), cmd.OutOrStdout()
			s, err := c.StartProviderSignIn(cmd.Context(), args[0])
			if err != nil {
				return withReason(err)
			}
			if s.Flow != "server" {
				_, err = fmt.Fprintf(out, "started a sign-in sandbox: run %s; finish it in the console or with `wardyn run sign-in %s`\n",
					escapeControls(s.RunID), escapeControls(s.RunID))
				return err
			}
			if _, err := fmt.Fprintf(out, "approve the sign-in in your browser\n  page: %s\n  code: %s\n",
				escapeControls(s.VerificationURL), escapeControls(s.UserCode)); err != nil || !wait {
				return err
			}
			return waitProviderSignIn(cmd, c, args[0], s, account, role)
		},
	}
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for the approval, asking at the server's interval")
	cmd.Flags().StringVar(&account, "account", "", "the AWS account id to choose when the session reaches several")
	cmd.Flags().StringVar(&role, "role", "", "the role name to choose in --account")
	return cmd
}

// waitProviderSignIn asks again at the server's interval until the sign-in
// ends, choosing account and role if it asks for a choice.
func waitProviderSignIn(cmd *cobra.Command, c *sdk.Client, providerID string, s sdk.ProviderSignIn, account, role string) error {
	out, id, interval := cmd.OutOrStdout(), s.SignInID, s.IntervalSeconds
	for {
		select {
		case <-cmd.Context().Done():
			return cmd.Context().Err()
		case <-time.After(time.Duration(max(interval, 1)) * time.Second):
		}
		next, err := c.ProviderSignIn(cmd.Context(), providerID, id)
		var apiErr *sdk.APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusServiceUnavailable {
			continue
		}
		if err != nil {
			return withReason(err)
		}
		interval = max(next.IntervalSeconds, interval)
		switch next.State {
		case sdk.ProviderSignInWaiting:
			continue
		case sdk.ProviderSignInDone:
			_, err = fmt.Fprintln(out, "signed in")
			return err
		case sdk.ProviderSignInChoose:
			return chooseProviderSignIn(cmd, c, providerID, next, account, role)
		}
		return fmt.Errorf("sign-in %s: %s", next.State, cmp.Or(next.Reason, next.State))
	}
}

// chooseProviderSignIn stores account and role, or prints the choices.
func chooseProviderSignIn(cmd *cobra.Command, c *sdk.Client, providerID string, s sdk.ProviderSignIn, account, role string) error {
	out := cmd.OutOrStdout()
	if account == "" {
		printProviderSignInChoices(out, s.Accounts)
		return errors.New("choose an account and role: sign in again with --wait --account <id> --role <name>")
	}
	done, err := c.ChooseProviderSignIn(cmd.Context(), providerID, s.SignInID, account, role)
	if err != nil {
		printProviderSignInChoices(out, s.Accounts)
		return withReason(err)
	}
	if done.State != sdk.ProviderSignInDone {
		return fmt.Errorf("sign-in %s: %s", done.State, cmp.Or(done.Reason, done.State))
	}
	_, err = fmt.Fprintln(out, "signed in")
	return err
}

func printProviderSignInChoices(out io.Writer, accounts []sdk.ProviderSignInAccount) {
	_, _ = fmt.Fprintln(out, "the session reaches these accounts and roles:")
	for _, a := range accounts {
		for _, r := range a.Roles {
			_, _ = fmt.Fprintf(out, "  --account %s --role %s  (%s)\n", escapeControls(a.AccountID), escapeControls(r), escapeControls(a.AccountName))
		}
	}
}

// withReason prefixes an API refusal with its reason.
func withReason(err error) error {
	var apiErr *sdk.APIError
	if errors.As(err, &apiErr) && apiErr.Reason != "" {
		return fmt.Errorf("%s: %w", apiErr.Reason, err)
	}
	return err
}
