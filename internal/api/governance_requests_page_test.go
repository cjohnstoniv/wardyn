// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// requestFeed is a store.GovernanceRequestReader over a fixed, ordered candidate set that applies the
// page it is given, and counts what it handed out.
type requestFeed struct {
	rows []types.GovernanceChange
	read int
}

func (f *requestFeed) ListGovernanceRequests(_ context.Context, _ []string, _ time.Time, p store.Page) ([]types.GovernanceChange, error) {
	rows := f.rows[min(p.Offset, len(f.rows)):]
	if p.Limit > 0 && p.Limit < len(rows) {
		rows = rows[:p.Limit]
	}
	f.read += len(rows)
	return rows, nil
}

// TestVisibleRequestPageCutsAfterTheVisibilityTest: the inbox page is cut over the requests the caller may
// see, so a candidate the caller may not see never takes a slot, a visible request deep in the candidates
// is reached on a later page, and walking the pages reads each visible request once. Visible requests sit
// past the first store chunk, so a page cut before the test would be empty.
func TestVisibleRequestPageCutsAfterTheVisibilityTest(t *testing.T) {
	feed := &requestFeed{}
	var want []string
	for i := range 1300 {
		ch := types.GovernanceChange{ID: uuid.New(), TargetKey: fmt.Sprintf("k%04d", i), ProposedBy: "someone-else"}
		if i >= 600 && i%100 == 0 {
			ch.ProposedBy = "me"
			want = append(want, ch.TargetKey)
		}
		feed.rows = append(feed.rows, ch)
	}
	mine := func(ch types.GovernanceChange) bool { return ch.ProposedBy == "me" }

	var got []string
	for offset := 0; ; offset += 3 {
		page, more, err := visibleRequestPage(context.Background(), feed, nil, time.Time{}, store.Page{Limit: 3, Offset: offset}, mine)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) > 3 {
			t.Fatalf("offset %d: a page of 3 holds %d requests", offset, len(page))
		}
		for _, ch := range page {
			got = append(got, ch.TargetKey)
		}
		if more != (len(got) < len(want)) {
			t.Fatalf("offset %d: truncated = %v after %d of %d visible requests", offset, more, len(got), len(want))
		}
		if !more {
			break
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the pages read %v, want each visible request once, in order: %v", got, want)
	}
}

// TestVisibleRequestPageStopsReadingOnceThePageIsFound: an admin who sees every candidate reads one chunk
// for a first page, not the whole candidate set.
func TestVisibleRequestPageStopsReadingOnceThePageIsFound(t *testing.T) {
	feed := &requestFeed{}
	for range 5000 {
		feed.rows = append(feed.rows, types.GovernanceChange{ID: uuid.New()})
	}
	page, more, err := visibleRequestPage(context.Background(), feed, nil, time.Time{}, store.Page{Limit: 10}, func(types.GovernanceChange) bool { return true })
	if err != nil || len(page) != 10 || !more {
		t.Fatalf("page = %d requests, more %v, err %v; want 10 and more", len(page), more, err)
	}
	if feed.read != requestScanChunk {
		t.Errorf("the store handed out %d candidates, want one chunk of %d", feed.read, requestScanChunk)
	}
}

// TestVisibleRequestPageMarksACutCandidateSet: a person's decided request behind more decisions than one read
// used to keep is still served, and a candidate set the store cut is marked, on no empty later page.
func TestVisibleRequestPageMarksACutCandidateSet(t *testing.T) {
	feed := &requestFeed{}
	decided := func(by string) {
		feed.rows = append(feed.rows, types.GovernanceChange{ID: uuid.New(), ProposedBy: by, State: types.GovernanceChangeApplied})
	}
	for range 600 {
		decided("someone-else")
	}
	decided("me")
	mine := func(ch types.GovernanceChange) bool { return ch.ProposedBy == "me" }
	read := func(offset int) (int, bool) {
		t.Helper()
		page, more, err := visibleRequestPage(context.Background(), feed, nil, time.Time{}, store.Page{Limit: 3, Offset: offset}, mine)
		if err != nil {
			t.Fatal(err)
		}
		return len(page), more
	}
	if n, more := read(0); n != 1 || more {
		t.Errorf("under the bound = %d rows, truncated %v; want 1, false", n, more)
	}
	for len(feed.rows) <= store.GovernanceRecentRequestsMax {
		decided("someone-else")
	}
	if n, more := read(0); n != 1 || !more {
		t.Errorf("past the bound = %d rows, truncated %v; want 1, true", n, more)
	}
	if n, more := read(1); n != 0 || more {
		t.Errorf("an empty later page = %d rows, truncated %v; want 0, false", n, more)
	}
}
