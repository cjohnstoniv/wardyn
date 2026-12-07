// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

func runPauseCmd(client clientFn) *cobra.Command {
	var stop, asJSON bool
	cmd := &cobra.Command{
		Use:   "pause <run-id>",
		Short: "Pause a run: frozen in place, or with --stop its agent stopped and its files kept; only resume resumes it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("run", args[0])
			if err != nil {
				return err
			}
			res, err := client().PauseRun(cmd.Context(), id, stop)
			if err != nil {
				return err
			}
			if asJSON {
				return emitJSON(cmd.OutOrStdout(), res)
			}
			how := "frozen in place"
			if res.Method == "stop" {
				how = "agent stopped, files kept"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Paused (%s)\n", how)
			return nil
		},
	}
	cmd.Flags().BoolVar(&stop, "stop", false, "stop the agent and keep its files, even where the runtime can freeze it")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit the pause's result as JSON")
	return cmd
}

func runResumeCmd(client clientFn) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "resume <run-id>",
		Short: "Resume a paused run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("run", args[0])
			if err != nil {
				return err
			}
			res, err := client().ResumeRunResult(cmd.Context(), id)
			if err != nil {
				return err
			}
			if asJSON {
				return emitJSON(cmd.OutOrStdout(), map[string]any{"id": id, "paused": res.Paused})
			}
			switch {
			case res.Paused == nil:
				fmt.Fprintf(cmd.OutOrStdout(), "Resume of run %s was accepted, but its paused state could not be confirmed; check wardyn run get %s\n", id, id)
			case *res.Paused:
				fmt.Fprintf(cmd.OutOrStdout(), "Resumed run %s, but it is paused again\n", id)
			default:
				fmt.Fprintf(cmd.OutOrStdout(), "Resumed run %s\n", id)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit the resume's result as JSON")
	return cmd
}
