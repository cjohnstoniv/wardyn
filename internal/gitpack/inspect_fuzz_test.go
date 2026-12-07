// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package gitpack

import (
	"strings"
	"testing"
)

// FuzzInspect: Inspect reads the bytes an agent pushes, so no input may panic it. The seeds are the empty body, a
// flush, an empty pack behind a command line, and cut and lying versions of it; the real-git packs the other tests
// build are the seeds of TestPackInspect_ReportsEveryPathGitLists. Run as a test it runs the seeds only.
func FuzzInspect(f *testing.F) {
	zero := "0000000000000000000000000000000000000000"
	pkt := func(s string) []byte { return append([]byte(hex4(len(s)+4)), s...) }
	pack := append([]byte("PACK\x00\x00\x00\x02\x00\x00\x00\x00"), make([]byte, 20)...)
	body := append(append(pkt(zero+" "+zero+" refs/heads/main\x00report-status"), "0000"...), pack...)
	f.Add([]byte{})
	f.Add([]byte("0000"))
	f.Add(body)
	f.Add(body[:len(body)-7])
	f.Add(append(append(pkt(zero+" "+zero+" refs/heads/main\x00object-format=sha256"), "0000"...), pack...))
	f.Add(append(append(pkt(zero+" "+zero+" refs/heads/main"), "0000"...), []byte("PACK\x00\x00\x00\x02\xff\xff\xff\xff")...))
	f.Fuzz(func(t *testing.T, in []byte) { _, _ = Inspect(in) })
}

func hex4(n int) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[n>>12&15], digits[n>>8&15], digits[n>>4&15], digits[n&15]})
}

// For a real push, every path git lists for the pushed commit is among the paths Inspect reports.
func TestPackInspect_ReportsEveryPathGitLists(t *testing.T) {
	r := newRepo(t)
	r.write("a.txt", "a\n", 0o644)
	r.write("dir/b.txt", "b\n", 0o644)
	r.write("dir/sub/c.txt", "c\n", 0o755)
	r.write("keep/u.txt", "untouched\n", 0o644)
	r.commit("one")
	first := r.push("HEAD:refs/heads/main", "--no-thin")
	r.write("dir/b.txt", "b2\n", 0o644)
	r.write("new/d.txt", "d\n", 0o644)
	r.commit("two")
	second := r.push("HEAD:refs/heads/main")

	for name, c := range map[string]struct {
		body []byte
		rev  string
	}{"first push": {first, "HEAD~1"}, "second push": {second, "HEAD"}} {
		res, err := Inspect(c.body)
		if err != nil {
			t.Fatalf("%s: Inspect: %v", name, err)
		}
		got := map[string]bool{}
		for _, ch := range res.Changes {
			got[ch.Path] = true
		}
		for _, p := range strings.Fields(r.git("ls-tree", "-r", "--name-only", c.rev)) {
			if name == "second push" && (p == "a.txt" || p == "keep/u.txt" || p == "dir/sub/c.txt") {
				continue // unchanged by the second push: Inspect reports only what a push introduces
			}
			if !got[p] {
				t.Errorf("%s: git lists %s, Inspect reports %v", name, p, paths(res.Changes))
			}
		}
	}
}
