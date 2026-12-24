// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/macvm"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

// syncGuest asks the guest to write the drive to disk, and says whether it confirmed.
func (j driveOpenJob) syncGuest() error {
	ctx, cancel := context.WithTimeout(j.hard, driveOpenSyncWait)
	defer cancel()
	return j.run(ctx, nil, "/bin/sync")
}

// syncOnReturn is deferred by driveOpenWork: a guest that has the drive is synced before the caller ends
// the VM, unless a write back already tried to (*tried), whose failure was returned to the person.
func (j driveOpenJob) syncOnReturn(tried *bool) {
	if *tried {
		return
	}
	if err := j.syncGuest(); err != nil {
		fmt.Fprintf(j.out, "The throwaway VM did not confirm it had written the drive (%s).\n", driveOpenSafe(err.Error()))
	}
}

// confirmWriteBack syncs the guest after a write back sent its changes, so that "written back" is only said
// once the guest confirmed them. A failed sync is an error, which names what was sent: the folder holds the only
// confirmed copy.
func (j driveOpenJob) confirmWriteBack(tried *bool, back driveOpenBack) error {
	*tried = true
	err := j.syncGuest()
	if err == nil {
		return nil
	}
	err = fmt.Errorf("the throwaway VM did not confirm it had written the changes: %w", err)
	if names := slices.Concat(back.known, back.fresh, back.dirs, back.gone); len(names) > 0 {
		err = fmt.Errorf("%w. These changes were sent but are not confirmed: %s", err, driveOpenNames(names))
	}
	return err
}

// driveOpenUnsentExit is drive open's exit code when the write back worked but left items in the folder that did not
// go to the drive.
const driveOpenUnsentExit = 6

// driveOpenWroteBack is the session's result and error after a confirmed write back of written changed files that
// left unsent items in the folder.
func driveOpenWroteBack(written, unsent int) (string, error) {
	if unsent == 0 {
		return driveOpenWrittenBack, nil
	}
	left := driveOpenCount(unsent, "item", "items")
	return fmt.Sprintf("not all written back: %s written, %s not", driveOpenCount(written, "changed file", "changed files"), left),
		containExit{code: driveOpenUnsentExit, msg: left + " in the folder did not go back to the drive"}
}

// driveOpenTakenScript answers the NUL-ended names on its stdin that are in the folder $1, a dangling link included.
// A name that ends in / is a new folder: a folder there is no conflict, and anything else, a link to one too, is.
const driveOpenTakenScript = `cd "$1" && exec /usr/bin/xargs -0 /bin/sh -c 'for n; do p=${n%/}; if [ "$p" != "$n" ] && [ -d "$p" ] && [ ! -L "$p" ]; then continue; fi; if [ -e "$p" ] || [ -L "$p" ]; then printf "%s\0" "$n"; fi; done' sh`

// leaveOutTaken leaves out of back the new files and folders the drive has something else at, with all that is in
// such a folder. The guest's answer only picks from the names asked.
func (j driveOpenJob) leaveOutTaken(ctx context.Context, back *driveOpenBack) error {
	asked := slices.Clone(back.fresh)
	for _, d := range back.dirs {
		asked = append(asked, d+"/")
	}
	if len(asked) == 0 {
		return nil
	}
	names := "./" + strings.Join(asked, "\x00./") + "\x00"
	held, err := j.runOut(ctx, strings.NewReader(names), int64(len(names)), "/bin/sh", "-c", driveOpenTakenScript, "sh", macvm.DriveOpenTarget)
	if err != nil {
		return err
	}
	answered := map[string]bool{}
	for n := range strings.SplitSeq(string(held), "\x00") {
		answered[n] = true
	}
	taken := map[string]bool{}
	for _, n := range asked {
		if answered["./"+n] {
			taken[strings.TrimSuffix(n, "/")] = true
		}
	}
	back.leaveOut(func(p string) bool {
		for ; p != "."; p = path.Dir(p) {
			if taken[p] {
				return true
			}
		}
		return false
	})
	return nil
}

// run is one command in the guest as the agent user, with stdin from in (nil: none), and its failure
// carrying the end of its stderr.
func (j driveOpenJob) run(ctx context.Context, in io.Reader, argv ...string) error {
	_, err := j.runOut(ctx, in, 0, argv...)
	return err
}

// runOut is run with up to limit bytes of the command's stdout.
func (j driveOpenJob) runOut(ctx context.Context, in io.Reader, limit int64, argv ...string) ([]byte, error) {
	s, err := j.agent.Exec(ctx, guestagent.ExecRequest{Argv: argv})
	if err != nil {
		return nil, err
	}
	defer s.Close()
	// A cancel closes the session, which wakes a copy parked on a guest that reads none of its input.
	defer context.AfterFunc(ctx, func() { _ = s.Close() })()
	stderr := driveOpenDrain(s.Stderr)
	stdout := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(io.LimitReader(s.Stdout, limit))
		_, _ = io.Copy(io.Discard, s.Stdout)
		stdout <- b
	}()
	var sendErr error
	if in != nil {
		_, sendErr = io.Copy(s.Stdin, in)
	}
	// The end-of-input frame can lose a race with the exit it causes (the pipe closes under its empty
	// payload), so its error says nothing; the exit code does.
	_ = s.Stdin.Close()
	code, err := s.Wait()
	if err != nil || code != 0 {
		return nil, fmt.Errorf("%w%s", cmp.Or(err, fmt.Errorf("%s ended with code %d", argv[0], code)), (<-stderr).msg())
	}
	return <-stdout, sendErr
}
