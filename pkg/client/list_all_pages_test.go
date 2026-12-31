// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// rowID is the distinct, deterministic UUID of row i; rows without one would all decode to the zero UUID.
func rowID(i int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1) }

// pagedServer serves total rows of one named list, 1000 at a time as the daemon's largest page, with
// X-Wardyn-Truncated while more follow, and records each offset it was asked for.
func pagedServer(t *testing.T, key string, total int, row func(i int) any, extra map[string]any) (*client.Client, *[]int) {
	t.Helper()
	var offsets []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		offsets = append(offsets, offset)
		if limit != 1000 {
			t.Errorf("limit = %d, want the largest page, 1000", limit)
		}
		end := min(offset+limit, total)
		rows := []any{}
		for i := offset; i < end; i++ {
			rows = append(rows, row(i))
		}
		if end < total {
			w.Header().Set("X-Wardyn-Truncated", "true")
		}
		body := map[string]any{key: rows}
		for k, v := range extra {
			body[k] = v
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return client.New(srv.URL, "token"), &offsets
}

// TestListTemplatesReadsEveryPage: the reader follows X-Wardyn-Truncated, so the CLI lists the same
// templates whatever the server's page size, and where the caller may publish comes from the first page.
func TestListTemplatesReadsEveryPage(t *testing.T) {
	c, offsets := pagedServer(t, "templates", 2300,
		func(i int) any { return map[string]any{"id": rowID(i), "name": fmt.Sprintf("t%04d", i)} },
		map[string]any{"publish": map[string]any{"org": true, "groups": []string{}}})
	list, err := c.ListTemplates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Templates) != 2300 || list.Templates[0].Name != "t0000" || list.Templates[2299].Name != "t2299" {
		t.Fatalf("read %d templates, want all 2300 in order", len(list.Templates))
	}
	if !list.Publish.Org {
		t.Error("the publish block of the first page was lost")
	}
	if fmt.Sprint(*offsets) != "[0 1000 2000]" {
		t.Errorf("offsets asked = %v, want [0 1000 2000]", *offsets)
	}
}

// TestListGovernanceRequestsReadsEveryPage: the same for the member request inbox; the offers come from the
// first page.
func TestListGovernanceRequestsReadsEveryPage(t *testing.T) {
	c, offsets := pagedServer(t, "requests", 1001,
		func(i int) any {
			return map[string]any{"id": rowID(i), "kind": "elevation", "unit_name": strconv.Itoa(i)}
		},
		map[string]any{"offered": []any{map[string]any{"unit_name": "eng"}}, "image_offered": true})
	list, err := c.ListGovernanceRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Requests) != 1001 {
		t.Fatalf("read %d requests, want all 1001", len(list.Requests))
	}
	if len(list.Offered) != 1 || !list.ImageOffered {
		t.Errorf("offered = %+v, image_offered = %v; want the first page's", list.Offered, list.ImageOffered)
	}
	if fmt.Sprint(*offsets) != "[0 1000]" {
		t.Errorf("offsets asked = %v, want [0 1000]", *offsets)
	}
}

// TestListGovernanceRequestsSaysOlderOnesMayBeMissing: whichever page says so, and with no request at all.
func TestListGovernanceRequestsSaysOlderOnesMayBeMissing(t *testing.T) {
	for _, total := range []int{0, 1} {
		c, _ := pagedServer(t, "requests", total, func(i int) any { return map[string]any{"id": rowID(i)} },
			map[string]any{"recent_truncated": true})
		list, err := c.ListGovernanceRequests(context.Background())
		if err != nil || len(list.Requests) != total || !list.RecentTruncated {
			t.Errorf("of %d requests: %d read, truncated %v, err %v; want all and true", total, len(list.Requests), list.RecentTruncated, err)
		}
	}
}

// TestListTemplatesRefusesAPageThatSaysMoreAndHoldsNothing: a server that keeps saying another page follows
// while sending none cannot loop the reader.
func TestListTemplatesRefusesAPageThatSaysMoreAndHoldsNothing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Wardyn-Truncated", "true")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"templates":[],"publish":{"org":false,"groups":[]}}`))
	}))
	defer srv.Close()
	if _, err := client.New(srv.URL, "token").ListTemplates(context.Background()); err == nil {
		t.Fatal("ListTemplates returned no error for a page that holds no row and says more follow")
	}
}

// overlapServer serves two pages of one list whose second page repeats the first page's last row, as a row
// inserted between the reads would shift it, and records the offsets asked.
func overlapServer(t *testing.T, key string, rows func(ids ...int) []any) (*client.Client, *[]int) {
	t.Helper()
	var offsets []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		offsets = append(offsets, offset)
		body := map[string]any{key: rows(1, 2)}
		if offset > 0 {
			body = map[string]any{key: rows(2, 3)}
		} else {
			w.Header().Set("X-Wardyn-Truncated", "true")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return client.New(srv.URL, "token"), &offsets
}

func overlapRows(ids ...int) []any {
	out := []any{}
	for _, id := range ids {
		out = append(out, map[string]any{"id": rowID(id - 1)})
	}
	return out
}

// TestListTemplatesKeepsARowOnceAcrossOverlappingPages: a template shifted onto the next page is listed once, in order.
func TestListTemplatesKeepsARowOnceAcrossOverlappingPages(t *testing.T) {
	c, offsets := overlapServer(t, "templates", overlapRows)
	list, err := c.ListTemplates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, tpl := range list.Templates {
		got = append(got, tpl.ID.String()[len(tpl.ID.String())-1:])
	}
	if fmt.Sprint(got) != "[1 2 3]" {
		t.Errorf("template ids = %v, want [1 2 3]", got)
	}
	if fmt.Sprint(*offsets) != "[0 1000]" {
		t.Errorf("offsets asked = %v, want [0 1000]", *offsets)
	}
}

// TestListGovernanceRequestsKeepsARowOnceAcrossOverlappingPages: the same for the request inbox.
func TestListGovernanceRequestsKeepsARowOnceAcrossOverlappingPages(t *testing.T) {
	c, _ := overlapServer(t, "requests", overlapRows)
	list, err := c.ListGovernanceRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range list.Requests {
		got = append(got, r.ID.String()[len(r.ID.String())-1:])
	}
	if fmt.Sprint(got) != "[1 2 3]" {
		t.Errorf("request ids = %v, want [1 2 3]", got)
	}
}
