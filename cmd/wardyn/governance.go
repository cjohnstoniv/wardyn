// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// governance.go — read/replace the admin-authored governance profiles and
// their subject assignments (migration 0052), the same get-then-set shape
// drive.go established for the drive family: `subcommandGroup`, `emitJSON`,
// strict decoding, and `-` meaning stdin.
//
// Why this exists as a CLI: pkg/client/client.go's Coverage census named
// /api/v1/governance as SDK-uncovered — an admin who rebuilds an install, or
// runs one whose database is disposable, had no way to script or version
// control a profile and its assignments, even though the console's whole
// Governance screen is one GET away (#1108).
//
//	wardyn governance get > governance.json      # a snapshot, or before a reset
//	wardyn governance set governance.json      # restore, or hand-authored additions
//
// `set` UPSERTS every profile and assignment the file names, over the
// existing POST/PUT /governance/units and POST /governance/memberships
// routes — there is no bulk-write route, and this command adds none. A
// PROFILE is upserted BY NAME (its unique human handle), not by id — see
// ApplyGovernance's doc comment for why that, not id-routing, is what makes a
// hand-maintained, version-controlled file re-apply as a no-op. An
// MEMBERSHIP is upserted by its own natural key (its unit's name, subject_type,
// subject), so one subject can be a member of several units.
// Nothing the file omits is touched, and nothing is deleted, unless --prune is
// passed — so `get` immediately followed by `set` is a no-op, the same round
// trip drive get/set's pair promises.
//
// Where the deployment requires a second approver for governance writes, a
// write is held as a pending change rather than applied: `set` prints the
// pending and deferred lists on stderr (stdout stays the document) and exits
// 0, because pending is the expected outcome there. `changes list|approve|
// reject` is the second approver's side.
func governanceCmd(client clientFn) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "governance",
		Short: "Get or replace the governance profiles and their subject assignments",
		Long: "Read or upsert the governance profiles (named, assignable ceilings) and the\n" +
			"assignments binding them to a user, a group, or everyone:\n\n" +
			"    wardyn governance get > governance.json\n" +
			"    wardyn governance set governance.json\n\n" +
			"`set` upserts every profile and assignment the file names — a profile is\n" +
			"upserted BY NAME (its unique handle), a membership by its own natural key\n" +
			"(its unit's name, subject_type, subject); a unit's `mode` and a membership's\n" +
			"`home` are written, the Default unit never is. A profile in the file but absent server-side is\n" +
			"created; one present server-side but absent from the file is left alone unless\n" +
			"--prune is passed, which also deletes any server-side assignment the file omits.\n" +
			"`wardyn governance get > f && wardyn governance set f` is a no-op.\n\n" +
			"`wardyn governance plan f` previews what `set` would change, without writing.\n\n" +
			"Where governance writes need a second approver, `set` holds them as pending\n" +
			"changes (it exits 0 and lists them); a second human then runs\n" +
			"`wardyn governance changes approve <id>`.",
	}
	cmd.AddCommand(governanceGetCmd(client), governancePlanCmd(client), governanceSetCmd(client), governanceChangesCmd(client),
		governanceCheckCmd(client), governanceDryRunCmd(client), governanceAdminsCmd(client), governanceDecidersCmd(client),
		governanceApprovalsNeededCmd(client))
	return subcommandGroup(cmd)
}

func governanceGetCmd(client clientFn) *cobra.Command {
	var under string
	cmd := &cobra.Command{
		Use:   "get",
		Short: "Print every governance profile and assignment as JSON",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			doc, err := governanceDocFor(cmd, client(), under)
			if err != nil {
				return err
			}
			return emitJSON(cmd.OutOrStdout(), doc)
		},
	}
	cmd.Flags().StringVar(&under, "under", "", "only this unit (a name or an id) and the units below it; refuses document entries outside them, and --prune never reaches past them")
	return cmd
}

// governanceDocFor is the document `get` prints: all of it, or with under set, that unit's subtree.
func governanceDocFor(cmd *cobra.Command, c *sdk.Client, under string) (sdk.GovernanceDocument, error) {
	if under != "" {
		return c.GetGovernanceUnder(cmd.Context(), under)
	}
	return c.GetGovernance(cmd.Context())
}

// planFor and applyFor are the plan and the apply of doc: the whole document, or with under set, that
// unit's subtree.
func planFor(cmd *cobra.Command, c *sdk.Client, doc sdk.GovernanceDocument, under string, prune bool) (sdk.GovernancePlan, error) {
	if under != "" {
		return c.PlanGovernanceUnder(cmd.Context(), doc, under, prune)
	}
	return c.PlanGovernance(cmd.Context(), doc, prune)
}

func applyFor(cmd *cobra.Command, c *sdk.Client, doc sdk.GovernanceDocument, under string, prune bool) (sdk.GovernanceApplyResult, error) {
	if under != "" {
		return c.ApplyGovernanceResultUnder(cmd.Context(), doc, under, prune)
	}
	return c.ApplyGovernanceResult(cmd.Context(), doc, prune)
}

// readGovernanceDocument reads the document args names (stdin for "-" or no
// argument) and strict-decodes it.
func readGovernanceDocument(cmd *cobra.Command, args []string) (sdk.GovernanceDocument, error) {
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
		return sdk.GovernanceDocument{}, fmt.Errorf("read governance document: %w", err)
	}
	// Strict decode, the same shape drive set and site-config set
	// both take: a key this file mistypes must surface as a parse
	// error, not silently vanish from what ApplyGovernance then sends.
	var doc sdk.GovernanceDocument
	if err := decodeOneJSONStrict(bytes.NewReader(raw), &doc); err != nil {
		return sdk.GovernanceDocument{}, fmt.Errorf("parse governance document JSON: %w%s", err, renamedKeyHint(err))
	}
	return doc, nil
}

func governancePlanCmd(client clientFn) *cobra.Command {
	var prune bool
	var under string
	cmd := &cobra.Command{
		Use:   "plan [file]",
		Short: "Print the creates, updates and deletes a set would make, without writing",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			doc, err := readGovernanceDocument(cmd, args)
			if err != nil {
				return err
			}
			plan, err := planFor(cmd, client(), doc, under, prune)
			if err != nil {
				return err
			}
			printGovernancePlanSummary(cmd.ErrOrStderr(), plan)
			return emitJSON(cmd.OutOrStdout(), plan)
		},
	}
	cmd.Flags().BoolVar(&prune, "prune", false,
		"also delete every server-side profile and assignment the file omits, and what a present admins, deciders or restrictions section omits (default: leave them alone)")
	cmd.Flags().StringVar(&under, "under", "", "only this unit (a name or an id) and the units below it; refuses document entries outside them, and --prune never reaches past them")
	return cmd
}

// printGovernancePlanSummary writes the plan's counts to w. A plan with deletes
// also names each one, so a prune is never a surprise.
func printGovernancePlanSummary(w io.Writer, plan sdk.GovernancePlan) {
	var creates, updates, deletes int
	for _, s := range plan.Steps {
		switch s.Op {
		case "create":
			creates++
		case "update":
			updates++
		case "delete":
			deletes++
		}
	}
	fmt.Fprintf(w, "plan: %d create, %d update, %d delete, %d unchanged\n", creates, updates, deletes, plan.Unchanged)
	if !plan.Destructive {
		return
	}
	fmt.Fprintln(w, "deletes:")
	for _, s := range plan.Steps {
		if s.Op != "delete" {
			continue
		}
		switch s.Kind {
		case "unit":
			fmt.Fprintf(w, "  profile %q\n", s.Name)
		case "unit_admin":
			fmt.Fprintf(w, "  unit admin %s %q on %q\n", s.SubjectType, s.Subject, s.Unit)
		case "deciders":
			fmt.Fprintf(w, "  deciders of %q\n", s.Name)
		case "restriction":
			fmt.Fprintf(w, "  restriction %q\n", s.Name)
		default:
			fmt.Fprintf(w, "  assignment %s %q\n", s.SubjectType, s.Subject)
		}
	}
}

func governanceSetCmd(client clientFn) *cobra.Command {
	var prune bool
	var reason, ticket, under string
	cmd := &cobra.Command{
		Use:   "set [file]",
		Short: "Upsert the governance profiles and assignments in a JSON file (or stdin with '-')",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The note is written after the apply, so a note the server would refuse is refused before it.
			note, err := types.ValidateChangeNote(reason, ticket, false)
			if err != nil {
				return usageError(fmt.Errorf("--%w", err))
			}
			doc, err := readGovernanceDocument(cmd, args)
			if err != nil {
				return err
			}
			res, err := applyFor(cmd, client(), doc, under, prune)
			printApplyWarnings(cmd.ErrOrStderr(), res.Steps)
			if err != nil {
				if len(res.Steps) > 0 {
					printApplySteps(cmd.ErrOrStderr(), res.Steps)
				}
				return err
			}
			printGovernancePending(cmd.ErrOrStderr(), res)
			if noteErr := noteHeldChanges(cmd, client(), res.Pending, note.Reason, note.Ticket); noteErr != nil {
				return noteErr
			}
			return emitJSON(cmd.OutOrStdout(), res.Document)
		},
	}
	cmd.Flags().BoolVar(&prune, "prune", false,
		"also delete every server-side profile and assignment the file omits, and what a present admins, deciders or restrictions section omits (default: leave them alone)")
	cmd.Flags().StringVar(&reason, "reason", "", "why the change is wanted, written on every change `set` holds (at most 500 characters)")
	cmd.Flags().StringVar(&ticket, "ticket", "", "a ticket reference, written on every change `set` holds (one line, at most 128 characters)")
	cmd.Flags().StringVar(&under, "under", "", "only this unit (a name or an id) and the units below it; refuses document entries outside them, and --prune never reaches past them")
	return cmd
}

// noteHeldChanges writes the --reason and --ticket of `governance set` on each change the apply held,
// so the people who decide read why. Nothing is sent when neither flag is set; when the apply held
// nothing, a line on stderr says the flags went unused.
func noteHeldChanges(cmd *cobra.Command, c *sdk.Client, held []sdk.GovernanceChange, reason, ticket string) error {
	if reason == "" && ticket == "" {
		return nil
	}
	if len(held) == 0 {
		fmt.Fprintln(cmd.ErrOrStderr(), "no change was held for approval, so --reason and --ticket were not sent")
		return nil
	}
	for _, ch := range held {
		if _, err := c.NoteGovernanceChange(cmd.Context(), ch.ID, reason, ticket); err != nil {
			return fmt.Errorf("write the note on change %s: %w", ch.ID, err)
		}
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "note written on %d held change(s)\n", len(held))
	return nil
}

// printGovernancePending writes what an apply held for approval to w, nothing
// when nothing is pending. It goes to stderr so stdout stays a document that
// `governance set` can strict-decode again.
func printGovernancePending(w io.Writer, res sdk.GovernanceApplyResult) {
	if len(res.Pending) == 0 {
		return
	}
	fmt.Fprintf(w, "pending approval: %d change(s) stored, not applied; a second approver runs `wardyn governance changes approve <id>`\n", len(res.Pending))
	for _, ch := range res.Pending {
		fmt.Fprintf(w, "  %s  %s %s %s  proposed by %s  expires %s\n", ch.ID, ch.Op, ch.TargetKind, ch.TargetKey, ch.ProposedBy, ch.ExpiresAt.Format(time.RFC3339))
		for _, warning := range ch.Warnings {
			fmt.Fprintf(w, "    warning: %s\n", warning)
		}
	}
	var profiles, assignments, deciders []sdk.GovernanceDeferredWrite
	for _, d := range res.Deferred {
		switch {
		case d.Kind == "deciders":
			deciders = append(deciders, d)
		case d.Base != "":
			profiles = append(profiles, d)
		default:
			assignments = append(assignments, d)
		}
	}
	if len(profiles) > 0 {
		fmt.Fprintf(w, "deferred: %d profile(s) not sent, the profile they compose on is pending; apply again once it is approved\n", len(profiles))
		for _, d := range profiles {
			fmt.Fprintf(w, "  profile %q -> base %q\n", d.Unit, d.Base)
		}
	}
	if len(assignments) > 0 {
		fmt.Fprintf(w, "deferred: %d assignment(s) not sent, their profile is pending; apply again once it is approved\n", len(assignments))
		for _, d := range assignments {
			fmt.Fprintf(w, "  %s %q -> profile %q\n", d.SubjectType, d.Subject, d.Unit)
		}
	}
	if len(deciders) > 0 {
		fmt.Fprintf(w, "deferred: %d deciders write(s) not sent; run set again once the change they wait for is approved\n", len(deciders))
		for _, d := range deciders {
			if d.Base != "" {
				fmt.Fprintf(w, "  deciders of %q -> waits for %q's held change\n", d.Unit, d.Base)
			} else {
				fmt.Fprintf(w, "  deciders of %q -> the unit's own write is pending\n", d.Unit)
			}
		}
	}
	if res.PruneSkipped {
		fmt.Fprintln(w, "prune skipped: a write is pending; apply again with --prune once it is decided")
	}
}

func governanceChangesCmd(client clientFn) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "changes",
		Short: "List, show, approve, take back or reject governance changes held for approval",
	}
	var state string
	var asJSON bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List governance changes (optionally filtered by --state)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			changes, truncated, err := client().ListGovernanceChangesPage(cmd.Context(), state)
			if err != nil {
				return err
			}
			if truncated {
				// The server caps a history list before it filters it for the caller, so a cut one can hold any
				// number of changes, none included.
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: governance change list truncated: the server capped the list, so older changes may be missing (%d returned)\n", len(changes))
			}
			if asJSON {
				return emitJSON(cmd.OutOrStdout(), changes)
			}
			tw := newTab(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ID\tSTATE\tOP\tKIND\tTARGET\tPROPOSED BY\tEXPIRES")
			for _, ch := range changes {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					ch.ID, ch.State, ch.Op, ch.TargetKind, ch.TargetKey, ch.ProposedBy, ch.ExpiresAt.Format(time.RFC3339))
			}
			return tw.Flush()
		},
	}
	list.Flags().StringVar(&state, "state", "", "filter by state: pending, applied, rejected, expired or stale (default: the server's)")
	list.Flags().BoolVar(&asJSON, "json", false, "emit raw JSON")

	var approveReason string
	approve := &cobra.Command{
		Use:   "approve <change-id>",
		Short: "Approve a pending governance change; it applies once enough people have approved",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return approveChange(cmd, client(), args[0], approveReason)
		},
	}
	approve.Flags().StringVar(&approveReason, "reason", "", "reason recorded with your approval")

	var reason string
	reject := &cobra.Command{
		Use:   "reject <change-id>",
		Short: "Reject a pending governance change; nothing is applied",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := parseID("governance change", args[0])
			if err != nil {
				return err
			}
			if err := checkReasonLength(reason); err != nil {
				return err
			}
			ch, err := client().RejectGovernanceChange(cmd.Context(), id, reason)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "governance change %s -> %s\n", ch.ID, ch.State)
			return nil
		},
	}
	reject.Flags().StringVar(&reason, "reason", "", "reason recorded with the rejection")
	cmd.AddCommand(list, changeShowCmd(client), approve, reject, changeTakeBackCmd(client))
	return subcommandGroup(cmd)
}

// governanceCheckCmd prints which units a person may run in and the walls of one (POST
// /governance/check).
func governanceCheckCmd(client clientFn) *cobra.Command {
	var user, runIn string
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Print the units a person may run in, their dormant memberships and the walls of one, as JSON",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := client().CheckGovernance(cmd.Context(), sdk.GovernanceCheckRequest{UserSubjects: []string{user}, RunIn: runIn})
			if err != nil {
				return err
			}
			return emitJSON(cmd.OutOrStdout(), res)
		},
	}
	cmd.Flags().StringVar(&user, "user", "", "the person's sign-in subject or email")
	cmd.Flags().StringVar(&runIn, "run-in", "", "one of the person's units, by name or id, to show the walls of (default: their home unit)")
	_ = cmd.MarkFlagRequired("user")
	return cmd
}

// governanceDryRunCmd prints what a drafted boundary, unit write or membership move would change
// (POST /governance/dry-run).
func governanceDryRunCmd(client clientFn) *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "dry-run",
		Short: "Print what a drafted write would change, writing nothing: the file's target is boundary, unit or membership_move",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var raw []byte
			var err error
			if file == "-" {
				raw, err = io.ReadAll(cmd.InOrStdin())
			} else {
				raw, err = os.ReadFile(file)
			}
			if err != nil {
				return fmt.Errorf("read dry-run body: %w", err)
			}
			report, err := client().GovernanceDryRun(cmd.Context(), raw)
			if err != nil {
				return err
			}
			return emitJSON(cmd.OutOrStdout(), report)
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "", "the JSON body to dry-run (- for stdin)")
	_ = cmd.MarkFlagRequired("file")
	return cmd
}
