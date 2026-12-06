// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package macvm

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

// installCLT installs the Command Line Tools through softwareupdate, the
// non-interactive route Homebrew's installer takes, and checks git runs. A base
// whose Tools' git already runs needs no offer: nothing is installed, and its
// harnesses stay. Every command it issues is one the guest agent's tools mode
// allows as root (guestagent.ToolsExecAllowed); the trigger file is the one
// softwareupdate looks for before it offers the Tools to a non-interactive
// caller, which Apple does not document (P2b).
func installCLT(ctx context.Context, g ToolsGuest) error {
	run := func(argv ...string) (string, error) {
		out, exit, err := g.Run(ctx, argv)
		if err == nil && exit != 0 {
			err = fmt.Errorf("%s exited %d", argv[0], exit)
		}
		return out, err
	}
	if _, err := run(guestagent.CLTGitArgv...); err == nil || ctx.Err() != nil {
		return ctx.Err()
	}
	if _, err := run("/usr/bin/touch", guestagent.MacCLTTrigger); err != nil {
		return err
	}
	defer func() {
		_, _, _ = g.Run(context.WithoutCancel(ctx), []string{"/bin/rm", "-f", guestagent.MacCLTTrigger})
	}()
	list, err := run("/usr/sbin/softwareupdate", "-l")
	if err != nil {
		return err
	}
	label := pickCLTLabel(list)
	if label == "" {
		return errors.New("softwareupdate offered no Command Line Tools")
	}
	if _, err := run("/usr/sbin/softwareupdate", "-i", label); err != nil {
		return err
	}
	_, err = run(guestagent.CLTGitArgv...)
	return err
}

// pickCLTLabel is the newest Command Line Tools label in `softwareupdate -l`.
func pickCLTLabel(list string) string {
	var labels []string
	for _, line := range strings.Split(list, "\n") {
		l, ok := strings.CutPrefix(strings.TrimSpace(line), "* ")
		if !ok {
			continue
		}
		l = strings.TrimSpace(strings.TrimPrefix(l, "Label:"))
		if strings.Contains(l, "Command Line Tools") {
			labels = append(labels, l)
		}
	}
	if len(labels) == 0 {
		return ""
	}
	slices.SortStableFunc(labels, cmpVersionLabel)
	return labels[len(labels)-1]
}

var digits = regexp.MustCompile(`[0-9]+`)

// cmpVersionLabel orders labels by the numbers in them, so 16.10 > 16.4.
func cmpVersionLabel(a, b string) int {
	x, y := digits.FindAllString(a, -1), digits.FindAllString(b, -1)
	for i := 0; i < len(x) && i < len(y); i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m - n
		}
	}
	return len(x) - len(y)
}
