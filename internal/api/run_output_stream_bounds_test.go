// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// cloneBuf copies a line buffer so a feed can be tried on it.
func cloneBuf(b lineBuf) lineBuf {
	b.items, b.part = slices.Clone(b.items), slices.Clone(b.part)
	return b
}

// held is how many events the buffer will have queued once its partial line goes out.
func (b *lineBuf) held() int { return len(b.items) + slot(len(b.part)) }

// fit follows feed exactly: whatever state the buffer is in (a pending restart, a gap that flushes a partial line,
// a long line that splits, a split that holds back part of a character, a replayed prefix), the prefix it returns never takes the buffer past the event bound
// and is the longest that does not.
func TestLineBuf_FitCountsEveryEventFeedQueues(t *testing.T) {
	rnd := rand.New(rand.NewPCG(7, 11))
	now := time.Now()
	for n := range 3000 {
		var b lineBuf
		var rest string // the bytes that complete a character the partial line ends part-way into
		switch rnd.IntN(6) {
		case 0, 1: // a partial line about to split
			b.feed(0, slices.Repeat([]byte("x"), runOutputStreamMaxLine-1-rnd.IntN(4)), now, true, "trimmed")
		case 2: // the same, ending part-way into a character that may straddle the split
			cut := 1 + rnd.IntN(3)
			seed := slices.Repeat([]byte("x"), runOutputStreamMaxLine-1-cut-rnd.IntN(3))
			b.feed(0, append(seed, "😀"[:cut]...), now, true, "trimmed")
			rest = "😀"[cut:]
		default:
			seed := make([]byte, rnd.IntN(40))
			for i := range seed {
				seed[i] = "ab\n"[rnd.IntN(3)]
			}
			b.feed(0, seed, now, true, "trimmed")
		}
		if rnd.IntN(4) == 0 {
			b.discard()
			b.restarts = true
		}
		b.items = append(b.items, make([]streamItem, max(0, runOutputStreamEvents-b.held()-rnd.IntN(30)))...)
		start := max(0, b.next+int64([]int{-5, 0, 0, 7}[rnd.IntN(4)]))
		size := 1 + rnd.IntN(3000)
		var p []byte
		if rnd.IntN(2) == 0 {
			p = []byte(rest)
		}
		for len(p) < size {
			p = append(p, []string{"a", "b", "c", "\n", "é", "€", "😀"}[rnd.IntN(7)]...)
		}
		p = p[:size]
		switch rnd.IntN(6) {
		case 0:
			p = slices.Repeat([]byte("x"), 2*runOutputStreamMaxLine+rnd.IntN(50)) // splits
		case 1: // splits that fall inside characters
			p = append(slices.Repeat([]byte("x"), rnd.IntN(3)), slices.Repeat([]byte("€😀"), runOutputStreamMaxLine/3)...)
		}
		got := b.fit(start, p)
		before := cloneBuf(b)
		if len(got) > 0 { // an empty fit feeds nothing
			b.feed(start, got, now, true, "trimmed")
		}
		if b.held() > runOutputStreamEvents {
			t.Fatalf("case %d: %d events held after feeding %d of %d bytes, bound %d", n, b.held(), len(got), len(p), runOutputStreamEvents)
		}
		if len(got) < len(p) {
			before.feed(start, p[:len(got)+1], now, true, "trimmed")
			if before.held() <= runOutputStreamEvents {
				t.Fatalf("case %d: fit stopped at %d of %d bytes though one more fits (%d events held)", n, len(got), len(p), before.held())
			}
		}
	}
}

// An empty capture's transitions are not a fit's: it starts the buffer at its total, and with a restart pending it
// queues the one gap that says so.
func TestLineBuf_EmptyFeedStartsAtItsTotal(t *testing.T) {
	var b lineBuf
	b.feed(7, nil, time.Now(), true, "trimmed")
	if !b.started || b.next != 7 || b.first != 7 || len(b.items) != 0 {
		t.Fatalf("a fresh buffer fed nothing at 7: started %v next %d first %d items %d", b.started, b.next, b.first, len(b.items))
	}
	var r lineBuf
	r.restarts = true
	r.feed(7, nil, time.Now(), true, "trimmed")
	if !r.started || r.next != 7 || len(r.items) != 1 || r.items[0].reason != "restarted" || !r.gaps || r.restarts {
		t.Fatalf("a pending restart fed nothing at 7: %+v", r)
	}
}

// A restart queued and then dropped unsent, as the final row replaces what was buffered from the live output, still
// opens what the row feeds; one already sent is not said again; and a cursor the row's capture issued needs none.
func TestLineBuf_ARewindKeepsAnUnsentRestart(t *testing.T) {
	now := time.Now()
	b := lineBuf{gen: 2, restarts: true}
	b.feed(0, []byte("new\n"), now, true, "trimmed")
	b.rewind(false, 0)
	b.feed(0, []byte("new\nlast\n"), now, false, "trimmed")
	if len(b.items) != 3 || b.items[0].reason != "restarted" || b.items[1].text != "new\n" || !b.gaps {
		t.Fatalf("after the rewind: %+v, gaps %v; want a restarted gap, then the row's lines", b.items, b.gaps)
	}

	for _, it := range b.items {
		b.released(it)
	}
	b.items = nil
	b.rewind(false, 0)
	b.feed(b.next, []byte("more\n"), now, false, "trimmed")
	if len(b.items) != 1 || b.items[0].text != "more\n" || !b.gaps {
		t.Fatalf("after a sent restart: %+v, gaps %v; want only the new line of a stream with a gap", b.items, b.gaps)
	}

	c := lineBuf{gen: 2, restarts: true}
	c.rewind(true, 4)
	c.feed(4, []byte("last\n"), now, false, "trimmed")
	if len(c.items) != 1 || c.items[0].text != "last\n" || c.gaps {
		t.Fatalf("a resumed cursor: %+v, gaps %v; want only the line after it", c.items, c.gaps)
	}
}

// outputTexts checks the queued items are contiguous output events and returns their texts.
func outputTexts(t *testing.T, b *lineBuf, from int64) []string {
	t.Helper()
	var texts []string
	for _, it := range b.items {
		if !it.output || it.offset != from || it.end != it.offset+int64(len(it.text)) {
			t.Fatalf("item %+v does not follow offset %d", it, from)
		}
		texts, from = append(texts, it.text), it.end
	}
	return texts
}

// A line split at its size never cuts a character: the bytes of one that has not arrived whole stay the partial line,
// counted as pending and unreleased, and start the next event. Every event is valid UTF-8 and the offsets run on.
func TestLineBuf_SizeSplitHoldsAPartCharacter(t *testing.T) {
	now := time.Now()
	for _, ch := range []string{"é", "€", "😀"} {
		for lead := 1; lead < len(ch); lead++ { // the boundary falls after lead bytes of ch
			var b lineBuf
			in := append(slices.Repeat([]byte("x"), runOutputStreamMaxLine-lead), ch+"\n"...)
			b.feed(0, in[:runOutputStreamMaxLine], now, true, "trimmed")
			if len(b.items) != 1 || len(b.part) != lead || b.pendB != runOutputStreamMaxLine || b.next != int64(runOutputStreamMaxLine) {
				t.Fatalf("%q after %d: items %d, part %d bytes, pending %d, next %d; want the split line queued and %d bytes held",
					ch, lead, len(b.items), len(b.part), b.pendB, b.next, lead)
			}
			b.feed(int64(runOutputStreamMaxLine), in[runOutputStreamMaxLine:], now, true, "trimmed")
			texts := outputTexts(t, &b, 0)
			if len(texts) != 2 || texts[1] != ch+"\n" || strings.Join(texts, "") != string(in) {
				t.Fatalf("%q after %d: texts %q", ch, lead, texts)
			}
			for _, x := range texts {
				if !utf8.ValidString(x) {
					t.Fatalf("%q after %d: event %q is not valid UTF-8", ch, lead, x)
				}
			}
			if r := b.room(); r != runOutputStreamPend-len(in) {
				t.Fatalf("%q after %d: room %d, want every fed byte counted", ch, lead, r)
			}
		}
	}
}

// The linger releases a partial line without the bytes of a character still arriving; a partial line that is only such
// bytes waits. At the end of the capture a sequence that never became a character goes out as it is, and its JSON
// carries each such byte as U+FFFD, as GET /output does for the same stored bytes.
func TestLineBuf_LingerHoldsAPartCharacter(t *testing.T) {
	start := time.Now()
	late := start.Add(runOutputStreamLinger)
	var b lineBuf
	b.feed(0, []byte("ab\xe2\x82"), start, true, "trimmed")
	b.lingered(late)
	if texts := outputTexts(t, &b, 0); len(texts) != 1 || texts[0] != "ab" || !bytes.Equal(b.part, []byte("\xe2\x82")) || b.pendB != 4 {
		t.Fatalf("after the linger: texts %q, part %q, pending %d; want \"ab\" out and the euro's two bytes held", texts, b.part, b.pendB)
	}
	b.lingered(late.Add(time.Hour))
	if len(b.items) != 1 || len(b.part) != 2 {
		t.Fatalf("a part character alone went out on the linger: items %d, part %q", len(b.items), b.part)
	}
	b.feed(4, []byte("\xacc"), late, true, "trimmed")
	b.lingered(late.Add(time.Hour))
	if texts := outputTexts(t, &b, 0); len(texts) != 2 || texts[1] != "€c" {
		t.Fatalf("after the character completed: texts %q", texts)
	}
	b.feed(6, []byte("z\xf0\x9f"), late, true, "trimmed")
	b.emitPart() // the end of the capture
	last := b.items[len(b.items)-1]
	if last.offset != 6 || last.end != 9 || last.text != "z\xf0\x9f" {
		t.Fatalf("the end's event = %+v, want the dangling bytes sent as they are", last)
	}
	data, _ := json.Marshal(map[string]any{"text": last.text})
	var sent struct{ Text string }
	if err := json.Unmarshal(data, &sent); err != nil || sent.Text != string([]rune{'z', utf8.RuneError, utf8.RuneError}) {
		t.Fatalf("the end's JSON = %s, want each dangling byte sent as U+FFFD", data) // escaped or not, as the Go release encodes it
	}
}
