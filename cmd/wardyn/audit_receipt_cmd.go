// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/auditreceipt"
	"github.com/cjohnstoniv/wardyn/internal/retryafter"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// Exit codes of `wardyn audit verify`. Everything else follows the CLI's own contract.
const (
	verifyExitFailed   = 1 // a check failed
	verifyExitUsage    = 2 // the bundle or the keys could not be read, a flag was wrong, or the report could not be written
	verifyExitWithheld = 3 // nothing failed, but an event's content was not checked at this tier
)

// receiptWaitDefault is how often --wait asks again when the server sends no Retry-After.
const receiptWaitDefault = 5 * time.Second

// receiptWaitFloor is the shortest pause --wait takes, whatever Retry-After says, so a zero never makes it
// ask again with no pause.
var receiptWaitFloor = time.Second

// receiptWait is the pause before --wait asks again: Retry-After as seconds or an HTTP date, or
// receiptWaitDefault when there is none or it cannot be read, and never under receiptWaitFloor.
func receiptWait(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	d := retryafter.Parse(v, now)
	if secs, err := strconv.Atoi(v); d == 0 && (err != nil || secs != 0) {
		d = receiptWaitDefault
	}
	return max(d, receiptWaitFloor)
}

// writeAudit writes data to path whole or not at all, or to w when path is empty.
func writeAudit(w io.Writer, path string, data []byte) error {
	if path == "" {
		_, err := w.Write(data)
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".wardyn-audit-*.part")
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return finalizePartFile(f.Name(), path, werr)
}

func marshalAudit(v any) ([]byte, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// auditReceiptCmd fetches a signed receipt: proof, checkable offline with `audit verify`, that audit rows are in
// the log unaltered.
func auditReceiptCmd(client clientFn) *cobra.Command {
	var runID, outPath string
	var afterSeq int64
	var limit int
	var wait bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "receipt <event-id>... | --run <run-id>",
		Short: "Fetch a signed receipt that audit events are in the log unaltered (security admin; stdout unless -o)",
		Long: "Fetch a receipt for the named audit events, or for the events of one run, and save it with -o.\n" +
			"An event is receiptable once the checkpoint covering it is signed, about a minute after it is\n" +
			"written; --wait asks again until then. A run's receipt is a page of at most 1000 events: when it\n" +
			"ends before the run does, the next --after-seq is named on stderr. Check the file with\n" +
			"`wardyn audit verify <file> --keys <keys.json>`.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			q := sdk.AuditReceiptQuery{AfterSeq: afterSeq, Limit: limit}
			for _, a := range args {
				id, err := uuid.Parse(a)
				if err != nil {
					return usageError(fmt.Errorf("event id %q is not a UUID", a))
				}
				q.EventIDs = append(q.EventIDs, id)
			}
			if runID != "" {
				id, err := uuid.Parse(runID)
				if err != nil {
					return usageError(fmt.Errorf("--run %q is not a UUID", runID))
				}
				q.RunID = id
			}
			switch {
			case (runID != "") == (len(args) > 0):
				return usageError(errors.New("name audit event ids, or one run with --run, not both and not neither"))
			case runID == "" && (afterSeq != 0 || limit != 0):
				return usageError(errors.New("--after-seq and --limit page a run's receipt: use them with --run"))
			}
			ctx := cmd.Context()
			if wait {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			c := client()
			var b sdk.AuditBundle
			for {
				var h http.Header
				var err error
				b, h, err = c.AuditReceipt(ctx, q)
				if err == nil {
					break
				}
				var apiErr *sdk.APIError
				if !errors.As(err, &apiErr) || apiErr.Reason != "audit_receipt_pending" {
					return err
				}
				if !wait {
					return fmt.Errorf("%w (the checkpoint covering it is not signed yet: retry with --wait)", err)
				}
				d := receiptWait(h, time.Now())
				fmt.Fprintf(cmd.ErrOrStderr(), "waiting %s for the next checkpoint...\n", d)
				select {
				case <-time.After(d):
				case <-ctx.Done():
					return fmt.Errorf("timed out waiting for the checkpoint that covers the events: %w", apiErr)
				}
			}
			raw, err := marshalAudit(b.Bundle)
			if err != nil {
				return err
			}
			if err := writeAudit(cmd.OutOrStdout(), outPath, raw); err != nil {
				return fmt.Errorf("audit receipt did not complete: %w", err)
			}
			events := 0
			for _, cp := range b.Checkpoints {
				events += len(cp.Events)
			}
			if outPath != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "wrote %s: %d event(s) in %d checkpoint(s)\n", outPath, events, len(b.Checkpoints))
			}
			if b.NextAfterSeq > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "this receipt ends at seq %d and the run has more events: run again with --after-seq %d for the next page\n", b.NextAfterSeq, b.NextAfterSeq)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&runID, "run", "", "receipt for every audit event of this run")
	cmd.Flags().Int64Var(&afterSeq, "after-seq", 0, "with --run: continue after this seq (the previous page named it)")
	cmd.Flags().IntVar(&limit, "limit", 0, "with --run: at most this many events (the server's cap, 1000, when 0)")
	cmd.Flags().StringVarP(&outPath, "output", "o", "", "write the receipt here instead of stdout")
	cmd.Flags().BoolVar(&wait, "wait", false, "when an event is newer than the last signed checkpoint, ask again until it is covered")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "with --wait: give up after this long")
	return cmd
}

// auditCheckpointsCmd downloads signed checkpoints: signatures and links only, no row and no inclusion proof.
func auditCheckpointsCmd(client clientFn) *cobra.Command {
	var outPath string
	var afterSeq int64
	var limit int
	cmd := &cobra.Command{
		Use:   "checkpoints",
		Short: "Download signed audit checkpoints, to pin or compare heads (security admin; stdout unless -o)",
		Long: "Download the signed audit checkpoints covering rows above --after-seq, oldest first. The file proves\n" +
			"each checkpoint in it was signed and that none is missing between its first and last. It does not prove\n" +
			"that any row is in the log (a receipt does). `wardyn audit verify` says so: \"signature checked, inclusion not checked\".",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			b, err := client().AuditCheckpoints(cmd.Context(), afterSeq, limit)
			if err != nil {
				return err
			}
			raw, err := marshalAudit(b.Bundle)
			if err != nil {
				return err
			}
			if err := writeAudit(cmd.OutOrStdout(), outPath, raw); err != nil {
				return fmt.Errorf("audit checkpoints did not complete: %w", err)
			}
			if outPath != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "wrote %s: %d checkpoint(s)\n", outPath, len(b.Checkpoints))
			}
			if b.NextAfterSeq > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "more checkpoints follow: run again with --after-seq %d\n", b.NextAfterSeq)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&outPath, "output", "o", "", "write the export here instead of stdout")
	cmd.Flags().Int64Var(&afterSeq, "after-seq", 0, "only checkpoints covering rows above this seq")
	cmd.Flags().IntVar(&limit, "limit", 0, "at most this many checkpoints (the server's cap, 1000, when 0)")
	return cmd
}

// auditKeysCmd downloads the public keys checkpoints are signed with.
func auditKeysCmd(client clientFn) *cobra.Command {
	var outPath, pinnedPath string
	cmd := &cobra.Command{
		Use:   "keys",
		Short: "Download the public keys audit checkpoints are signed with (security admin; stdout unless -o)",
		Long: "Download the public keys, current and previous. Save the file now, somewhere the control plane cannot\n" +
			"change: `wardyn audit verify --keys` trusts only what this file lists, and a file fetched after an\n" +
			"incident is only as good as the control plane that served it. With --pinned, the download is written\n" +
			"only if it extends that earlier file: every pinned key unchanged, and every new key a hybrid key the\n" +
			"pinned file's key endorsed (or that key's Ed25519 half). Otherwise exit 1 names each problem.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var pinned auditreceipt.Keys
			if pinnedPath != "" {
				if err := readKeysFile(pinnedPath, &pinned); err != nil {
					return usageError(fmt.Errorf("pinned keys file: %w", err))
				}
			}
			keys, err := client().AuditReceiptKeys(cmd.Context())
			if err != nil {
				return err
			}
			if pinnedPath != "" {
				if problems := auditreceipt.CheckKeysExtend(pinned, keys); len(problems) > 0 {
					for _, p := range problems {
						fmt.Fprintf(cmd.ErrOrStderr(), "FAIL %s\n", termLine(p))
					}
					return &exitError{code: verifyExitFailed, err: fmt.Errorf("audit keys: the downloaded keys do not extend %s (%d problem(s)); nothing was written", pinnedPath, len(problems))}
				}
			}
			raw, err := marshalAudit(keys)
			if err != nil {
				return err
			}
			if err := writeAudit(cmd.OutOrStdout(), outPath, raw); err != nil {
				return fmt.Errorf("audit keys did not complete: %w", err)
			}
			if outPath != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "wrote %s: %d key(s)\n", outPath, len(keys.Keys))
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&outPath, "output", "o", "", "write the keys here instead of stdout")
	cmd.Flags().StringVar(&pinnedPath, "pinned", "", "a keys file saved earlier: write the download only if it extends that file")
	return cmd
}

// auditVerifyCmd checks a receipt or a checkpoint export against pinned public keys. It takes no client, makes
// no request and reads no configuration: the bundle and the keys file are the whole input, so the verdict does
// not depend on the control plane being honest or reachable.
func auditVerifyCmd() *cobra.Command {
	var keysPath string
	var asJSON bool
	var requireHybridFrom int64
	cmd := &cobra.Command{
		Use:   "verify <bundle>",
		Short: "Check a receipt or checkpoint export offline against pinned keys",
		Long: "Check a file from `wardyn audit receipt` or `wardyn audit checkpoints` with the public keys in --keys,\n" +
			"from `wardyn audit keys`. Nothing is fetched. Exit 0: every receipted row is what was signed. Exit 1:\n" +
			"a check failed (the line names the seq and the reason). Exit 2: bad usage, the bundle or keys could not be read, or the report could not be written.\n" +
			"Exit 3: nothing failed, but some events were served without host detail for your role, so they are\n" +
			"linked into the signed list and their content was not checked: the first line says how many.\n" +
			"--require-hybrid-from <seq> fails, as hybrid_required, every Ed25519-only checkpoint (checkpoint/2)\n" +
			"covering that seq or later, and every one after a hybrid checkpoint (checkpoint/3) in the file: a\n" +
			"downgrade. Pass the first seq of the first checkpoint/3 you saved off-box.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return usageError(errors.New("verify takes one bundle file"))
			}
			if keysPath == "" {
				return usageError(errors.New("--keys is required: the public keys pinned from `wardyn audit keys`; a bundle never vouches for its own key"))
			}
			if requireHybridFrom < 0 {
				return usageError(errors.New("--require-hybrid-from is a seq, 1 or more (0 is off)"))
			}
			var keys auditreceipt.Keys
			if err := readKeysFile(keysPath, &keys); err != nil {
				return usageError(fmt.Errorf("keys file: %w", err))
			}
			var b auditreceipt.Bundle
			if err := readJSONFile(args[0], &b); err != nil {
				return usageError(fmt.Errorf("bundle: %w", err))
			}
			rep := auditreceipt.VerifyBundleWith(b, keys, auditreceipt.VerifyOptions{RequireHybridFrom: requireHybridFrom})
			var writeErr error
			if asJSON {
				writeErr = emitJSON(cmd.OutOrStdout(), rep)
			} else {
				writeErr = printVerifyReport(cmd.OutOrStdout(), rep)
			}
			// A verdict keeps its own code whether or not the report reached its destination; the write failure
			// is added to its message. A verified report that was not written is not a success.
			var verdict *exitError
			switch {
			case !rep.OK():
				verdict = &exitError{code: verifyExitFailed, err: fmt.Errorf("audit verify: %d check(s) failed", len(rep.Failures))}
			case !rep.Complete():
				verdict = &exitError{code: verifyExitWithheld, err: fmt.Errorf("audit verify: %d event(s) were not checked at your role", rep.Withheld())}
			}
			switch {
			case writeErr == nil && verdict == nil:
				return nil
			case writeErr == nil:
				return verdict
			case verdict == nil:
				return &exitError{code: verifyExitUsage, err: fmt.Errorf("audit verify: the report was not written: %w", writeErr)}
			}
			verdict.err = fmt.Errorf("%w; the report was not fully written: %v", verdict.err, writeErr)
			return verdict
		},
	}
	cmd.Flags().StringVar(&keysPath, "keys", "", "public keys file from `wardyn audit keys`, saved where the control plane cannot change it")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit the full report as JSON")
	cmd.Flags().Int64Var(&requireHybridFrom, "require-hybrid-from", 0, "fail every Ed25519-only checkpoint covering this seq or later, or after a hybrid one (0: off)")
	usageExitsTwo(cmd)
	return cmd
}

// readKeysFile reads a keys file from `wardyn audit keys`: keys/1 (Ed25519 keys) or keys/2 (each key naming its
// algorithm set, hybrid keys included).
func readKeysFile(path string, keys *auditreceipt.Keys) error {
	if err := readJSONFile(path, keys); err != nil {
		return err
	}
	if keys.Format != auditreceipt.KeysFormat && keys.Format != auditreceipt.KeysFormatHybrid {
		return fmt.Errorf("format %q is neither %q nor %q", keys.Format, auditreceipt.KeysFormat, auditreceipt.KeysFormatHybrid)
	}
	return nil
}

func readJSONFile(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s is not valid JSON: %w", path, err)
	}
	return nil
}

// printVerifyReport writes the verdict: the withheld count first when there is one, then each checkpoint, event
// and policy line, every failure with its seq and reason, and the bottom line. It returns the first write error,
// after which it writes nothing more.
func printVerifyReport(out io.Writer, rep auditreceipt.Report) error {
	w := &firstErrWriter{w: out}
	if n := rep.Withheld(); n > 0 {
		fmt.Fprintf(w, "%d event(s) withheld: linked into the signed list, content not re-hashed at your role\n", n)
	}
	fmt.Fprintf(w, "%s: %d checkpoint(s), %d event(s)\n", termLine(rep.Format), len(rep.Checkpoints), len(rep.Events))
	for i, c := range rep.Checkpoints {
		state := "signature checked, inclusion not checked"
		switch {
		case !c.Signed:
			state = "signature NOT verified"
		case c.Inclusion:
			state = "signature and hash list checked"
		}
		alg := ""
		if c.AlgSet == auditreceipt.AlgHybrid {
			alg = " (" + c.AlgSet + ")"
		}
		fmt.Fprintf(w, "checkpoint %d seq %d-%d kid %.8s%s: %s\n", i, c.SeqLo, c.SeqHi, termLine(c.Kid), alg, state)
	}
	for _, e := range rep.Events {
		state := "FAILED"
		switch {
		case e.Withheld:
			state = "WITHHELD (linked, content not re-hashed at your role)"
		case e.OK:
			state = "verified"
		}
		fmt.Fprintf(w, "event seq %d %s %s: %s\n", e.Seq, e.ID, termLine(e.Action), state)
	}
	for _, p := range rep.Policies {
		switch p.Status {
		case auditreceipt.PolicyLinked:
			fmt.Fprintf(w, "policy seq %d %s: matching policy content at seq %d\n", p.Seq, termLine(p.Action), p.Resolve)
		case auditreceipt.PolicyUnlinked:
			fmt.Fprintf(w, "policy seq %d %s: stamped %.12s, no matching policy content in this bundle\n", p.Seq, termLine(p.Action), termLine(p.Digest))
		default:
			fmt.Fprintf(w, "policy seq %d %s: %s\n", p.Seq, termLine(p.Action), termLine(p.Status))
		}
	}
	for _, f := range rep.Failures {
		where := "bundle"
		if f.Checkpoint >= 0 {
			where = fmt.Sprintf("checkpoint %d", f.Checkpoint)
		}
		if f.Seq > 0 {
			where += fmt.Sprintf(" seq %d", f.Seq)
		}
		fmt.Fprintf(w, "FAIL %s %s: %s\n", where, f.Reason, termLine(f.Detail))
	}
	switch {
	case !rep.OK():
		fmt.Fprintf(w, "FAILED: %d check(s) failed\n", len(rep.Failures))
	case !rep.Complete():
		fmt.Fprintf(w, "INCOMPLETE: nothing failed, but %d event(s) were not checked\n", rep.Withheld())
	default:
		fmt.Fprintln(w, "OK")
	}
	return w.err
}

// firstErrWriter remembers the first error of w and swallows every write after it.
type firstErrWriter struct {
	w   io.Writer
	err error
}

func (f *firstErrWriter) Write(p []byte) (int, error) {
	if f.err != nil {
		return len(p), nil
	}
	n, err := f.w.Write(p)
	f.err = err
	return n, err
}
