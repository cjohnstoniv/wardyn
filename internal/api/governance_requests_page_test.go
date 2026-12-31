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

func (f *requestFeed) ListGovernanceRequests(_ context.Context, _ []string, _ time.Time, _ store.GovernanceRequestCaller, p store.Page) ([]types.GovernanceChange, error) {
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
		page, more, _, err := visibleRequestPage(context.Background(), feed, nil, time.Time{}, store.GovernanceRequestCaller{}, store.Page{Limit: 3, Offset: offset}, mine)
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
	page, more, _, err := visibleRequestPage(context.Background(), feed, nil, time.Time{}, store.GovernanceRequestCaller{}, store.Page{Limit: 10}, func(types.GovernanceChange) bool { return true })
	if err != nil || len(page) != 10 || !more {
		t.Fatalf("page = %d requests, more %v, err %v; want 10 and more", len(page), more, err)
	}
	if feed.read != requestScanChunk {
		t.Errorf("the store handed out %d candidates, want one chunk of %d", feed.read, requestScanChunk)
	}
}

// TestVisibleRequestPageMarksACutCandidateSet: a last day that fills what one read goes through is always told as cut,
// and marked in the header only on a page with requests: a client that pages on the header refuses an empty page with it.
func TestVisibleRequestPageMarksACutCandidateSet(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		recent, visible        int
		offset, rows           int
		wantTruncated, wantCut bool
	}{
		{"under the bound", store.GovernanceRecentRequestsMax - 1, 1, 0, 1, false, false},
		{"one request", store.GovernanceRecentRequestsMax, 1, 0, 1, true, true},
		{"an empty later page", store.GovernanceRecentRequestsMax, 1, 1, 0, false, true},
		{"no request", store.GovernanceRecentRequestsMax, 0, 0, 0, false, true},
	} {
		feed := &requestFeed{}
		for i := range tc.recent {
			ch := types.GovernanceChange{ID: uuid.New(), ProposedBy: "someone-else", State: types.GovernanceChangeApplied}
			if i >= tc.recent-tc.visible {
				ch.ProposedBy = "me"
			}
			feed.rows = append(feed.rows, ch)
		}
		page, truncated, cut, err := visibleRequestPage(context.Background(), feed, nil, time.Time{}, store.GovernanceRequestCaller{}, store.Page{Limit: 3, Offset: tc.offset},
			func(ch types.GovernanceChange) bool { return ch.ProposedBy == "me" })
		if err != nil || len(page) != tc.rows || truncated != tc.wantTruncated || cut != tc.wantCut {
			t.Errorf("%s: %d requests, truncated %v, cut %v, err %v; want %d, %v, %v",
				tc.name, len(page), truncated, cut, err, tc.rows, tc.wantTruncated, tc.wantCut)
		}
	}
}
