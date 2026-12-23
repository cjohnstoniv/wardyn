// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// assistantTokenEnv is the one environment variable `wardyn assistant` reads its bearer from.
const assistantTokenEnv = "WARDYN_ASSISTANT_TOKEN"

// assistantBearerHint is the one line printed when neither source of the bearer is set.
const assistantBearerHint = "set " + assistantTokenEnv + " to an assistant token, or pass --token (it shows in the process list; prefer the variable)" // PROPOSED

// assistantCmd is the assistant's read-only tools for a person's own agent: `tools` lists them and `call` runs
// one on a target. It takes its bearer from --token or WARDYN_ASSISTANT_TOKEN and from nowhere else: an assistant
// token reaches these two routes and nothing more, and a person's own sign-in or an admin credential in the
// agent's shell must never be sent by it. The command declares its own --token, which stands in for the root's
// for these commands, and builds its own client for that reason.
func assistantCmd() *cobra.Command {
	var token string
	cmd := subcommandGroup(&cobra.Command{
		Use:   "assistant",
		Short: "Run the assistant's read-only tools, as your own agent would",
		Long: "The assistant's tools check a change or a draft against Wardyn's rules and explain the answer.\n" +
			"They read and propose; they never approve, reject or save. Both commands take their bearer from\n" +
			"--token or " + assistantTokenEnv + " only, an assistant token a person minted in the console\n" +
			"(Settings, API tokens, use: assistant). They never use your sign-in or an admin token.",
	})
	cmd.PersistentFlags().StringVar(&token, "token", "",
		"assistant token (env "+assistantTokenEnv+"; --token is visible in the process list, prefer the env var)")

	var listPurpose string
	tools := &cobra.Command{
		Use:   "tools [--purpose compose|review]",
		Short: "Print the tools, as JSON",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if listPurpose != "" && !types.AssistantPurpose(listPurpose).Valid() {
				return assistantUsage(cmd, "--purpose must be compose or review")
			}
			c, err := assistantClient(cmd, token)
			if err != nil {
				return err
			}
			out, err := c.AssistantTools(cmd.Context(), listPurpose)
			if err != nil {
				return err
			}
			return printAssistantJSON(cmd.OutOrStdout(), out)
		},
	}
	tools.Flags().StringVar(&listPurpose, "purpose", "", "compose or review (default compose)")

	var (
		target, purpose, input string
	)
	call := &cobra.Command{
		Use:   "call <tool> --target <kind>:<id|new> [--purpose compose|review] [--input <file>|-]",
		Short: "Run one tool on a target and print its JSON answer",
		Long: "Run one tool on a target: run, unit, template or change, as kind:id. A new run or template draft\n" +
			"is run:new or template:new. The target is read as you may read it. --input is the tool's\n" +
			"arguments as JSON, from a file or '-' for stdin. --purpose defaults to review for a change and\n" +
			"compose for anything else.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, err := parseAssistantTarget(target)
			if err != nil {
				return assistantUsage(cmd, err.Error())
			}
			if purpose == "" {
				purpose = string(types.AssistantCompose)
				if t.Kind == types.AssistantTargetChange {
					purpose = string(types.AssistantReview)
				}
			}
			if !types.AssistantPurpose(purpose).Valid() {
				return assistantUsage(cmd, "--purpose must be compose or review")
			}
			in, err := readAssistantInput(cmd.InOrStdin(), input)
			if err != nil {
				return assistantUsage(cmd, err.Error())
			}
			c, err := assistantClient(cmd, token)
			if err != nil {
				return err
			}
			out, err := c.AssistantCall(cmd.Context(), args[0], purpose, t, in)
			if err != nil {
				return err
			}
			return printAssistantJSON(cmd.OutOrStdout(), out)
		},
	}
	call.Flags().StringVar(&target, "target", "", "required: the target, kind:id (kind is run, unit, template or change; id may be new for a run or template)")
	call.Flags().StringVar(&purpose, "purpose", "", "compose or review (default review for a change, else compose)")
	call.Flags().StringVar(&input, "input", "", "the tool's arguments as JSON: a file, or '-' for stdin")

	cmd.AddCommand(tools, call)
	return cmd
}

// assistantUsage is a malformed command line: exit 2, with the command's usage line under the message.
func assistantUsage(cmd *cobra.Command, msg string) error {
	return &exitError{code: 2, err: fmt.Errorf("%s\nusage: %s", msg, cmd.UseLine())}
}

// assistantClient is the SDK client for one assistant command: the control plane's URL as the root resolved it,
// and the bearer from --token, else WARDYN_ASSISTANT_TOKEN. With neither it exits 2 before any request.
func assistantClient(cmd *cobra.Command, flagToken string) (*sdk.Client, error) {
	bearer, from := flagToken, "--token"
	if bearer == "" {
		bearer, from = os.Getenv(assistantTokenEnv), assistantTokenEnv
	}
	if bearer == "" {
		return nil, &exitError{code: 2, err: errors.New(assistantBearerHint)}
	}
	// A 401 names where this command's bearer came from, not the root's.
	authHintFor.tokenFrom, authHintFor.session = from, nil
	serverURL, err := cmd.Flags().GetString("url")
	if err != nil {
		return nil, err
	}
	warnPlaintextToken(cmd.ErrOrStderr(), serverURL, bearer)
	return &sdk.Client{BaseURL: serverURL, Token: bearer, HTTPClient: orgClient(serverURL, 30*time.Second)}, nil
}

// parseAssistantTarget reads kind:id. The kind is one a tool reads and "new" stands for a draft that has no id.
func parseAssistantTarget(raw string) (sdk.AssistantTarget, error) {
	kind, id, ok := strings.Cut(raw, ":")
	bad := fmt.Errorf("--target must be kind:id with kind run, unit, template or change, as in change:<id> or run:new")
	if !ok || id == "" {
		return sdk.AssistantTarget{}, bad
	}
	switch kind {
	case types.AssistantTargetRun, types.AssistantTargetTemplate:
	case types.AssistantTargetUnit, types.AssistantTargetChange:
		if id == "new" {
			return sdk.AssistantTarget{}, bad
		}
	default:
		return sdk.AssistantTarget{}, bad
	}
	return sdk.AssistantTarget{Kind: kind, ID: id}, nil
}

// readAssistantInput is --input: the tool's arguments, from a file or from stdin for "-"; nil when none is
// named. It must be one JSON value.
func readAssistantInput(stdin io.Reader, src string) (json.RawMessage, error) {
	if src == "" {
		return nil, nil
	}
	var (
		raw []byte
		err error
	)
	if src == "-" {
		raw, err = io.ReadAll(stdin)
	} else {
		raw, err = os.ReadFile(src)
	}
	if err != nil {
		return nil, fmt.Errorf("--input: %w", err)
	}
	if !json.Valid(raw) {
		return nil, errors.New("--input is not valid JSON")
	}
	return json.RawMessage(raw), nil
}

func printAssistantJSON(w io.Writer, raw json.RawMessage) error {
	_, err := fmt.Fprintln(w, string(raw))
	return err
}
