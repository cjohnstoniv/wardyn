// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// BudgetHold stops a run's model calls for a budget outside the run's own: the control plane pushes it through
// live narrowing. A zero Until holds for the run's life. A hold only narrows: a later one can lengthen it, never
// end it early.
type BudgetHold struct {
	Cause string    `json:"cause"`
	Until time.Time `json:"until"`
}

// BudgetHoldTree is the cause of a hold for a tree of child runs that has used its first run's token budget.
const BudgetHoldTree = "tree_budget"

// budgetHoldFile keeps the hold beside the live deny list, so a proxy restarted in place keeps it.
const budgetHoldFile = "budget-hold.json"

const budgetTreeCause = "this run's tree of child runs has used its first run's model token budget"

var errNoBudgetToHold = errors.New("this proxy has no model token budget to hold")

// validBudgetHold refuses a hold whose cause this proxy does not know.
func validBudgetHold(h BudgetHold) error {
	if h.Cause != BudgetHoldTree {
		return fmt.Errorf("unknown budget hold cause %q", h.Cause)
	}
	return nil
}

// longerHold is the hold that results from next on top of cur: the later end wins, and a zero end (the run's
// life) beats any other.
func longerHold(cur *BudgetHold, next BudgetHold) BudgetHold {
	switch {
	case cur == nil:
		return next
	case cur.Until.IsZero() || next.Until.IsZero():
		return BudgetHold{Cause: next.Cause}
	case cur.Until.After(next.Until):
		return *cur
	}
	return next
}

// ReadBudgetHoldFile reads and checks the hold kept in dir. A missing file is no hold.
func ReadBudgetHoldFile(dir string) (*BudgetHold, error) {
	b, err := os.ReadFile(filepath.Join(dir, budgetHoldFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var h BudgetHold
	if err := json.Unmarshal(b, &h); err != nil {
		return nil, fmt.Errorf("%s: %w", budgetHoldFile, err)
	}
	if err := validBudgetHold(h); err != nil {
		return nil, fmt.Errorf("%s: %w", budgetHoldFile, err)
	}
	return &h, nil
}

// persistBudgetHold writes h to dir with the same tmp, fsync, rename, fsync sequence as the live deny list.
func persistBudgetHold(dir string, h BudgetHold) (renamed bool, err error) {
	body, err := json.Marshal(h)
	if err != nil {
		return false, err
	}
	return persistNarrowFile(dir, budgetHoldFile, body)
}

// canHold reports whether this budget has a token budget a hold can stop.
func (b *modelBudget) canHold() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.max > 0
}

// setHold keeps h as the hold in force.
func (b *modelBudget) setHold(h BudgetHold) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hold = &h
}

// held is a copy of the hold in force: nil when there is none, or when its end is not after now.
func (b *modelBudget) held() *BudgetHold {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.hold == nil || (!b.hold.Until.IsZero() && !b.now().Before(b.hold.Until)) {
		return nil
	}
	h := *b.hold
	return &h
}
