// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerspool

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/ackcursor"
	"github.com/cjohnstoniv/wardyn/internal/egress"
)

const testSpanID = "00f067aa0ba902b7"

func spanDecision(id uuid.UUID) egress.DecisionLog {
	d := decision(id)
	d.SpanID = testSpanID
	return d
}

func callDecision(id uuid.UUID) egress.DecisionLog {
	d := decision(id)
	d.Decision, d.SpanID = egress.CallEnded, testSpanID
	d.Call = &egress.CallEnd{SpanID: testSpanID, Context: egress.CallContextRun, Ending: egress.CallEndingError}
	return d
}

func appendAll(t *testing.T, s *Spool, logs ...egress.DecisionLog) {
	t.Helper()
	for _, d := range logs {
		if err := s.Append(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}
}

func manifestOf(t *testing.T, s *Spool) manifest {
	t.Helper()
	var m manifest
	if err := s.locked(context.Background(), func() (e error) { m, e = s.readManifest(); return }); err != nil {
		t.Fatal(err)
	}
	return m
}

// overwrite replaces record seq's file with b, as another writer would have left it.
func overwrite(t *testing.T, s *Spool, seq int64, b []byte) {
	t.Helper()
	if err := s.locked(context.Background(), func() error { return s.writeBytes(recordName(seq), b) }); err != nil {
		t.Fatal(err)
	}
}

// laterRecord is record seq as a later release would write it: the version after this build's, a top-level field and a decision field
// this build does not know, and a hash over those bytes, which this build's digest cannot reproduce.
func laterRecord(t *testing.T, spoolID, runID uuid.UUID, seq int64) []byte {
	t.Helper()
	rec := map[string]any{"spool_id": spoolID, "seq": seq, "hash": "", "v": RecordVersion + 1, "future": map[string]any{"x": 1},
		"decision": map[string]any{"request": map[string]any{"RunID": runID, "Host": "example.test", "Time": time.Now().UTC().Format(time.RFC3339)},
			"decision": "allow", "rule_source": "policy:allowed", "future_field": "FUTUREMARKER"}}
	return rehash(t, rec)
}

// rehash sets rec's hash to the SHA-256 of rec marshalled with an empty hash, and returns rec's bytes.
func rehash(t *testing.T, rec map[string]any) []byte {
	t.Helper()
	rec["hash"] = ""
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	rec["hash"] = hex.EncodeToString(sum[:])
	if b, err = json.Marshal(rec); err != nil {
		t.Fatal(err)
	}
	return b
}

// files is every file in dir by name, with its bytes.
func files(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = b
	}
	return out
}

// replaySeqs runs ReplayVersion at maxV and returns the seqs it delivered, in order.
func replaySeqs(s *Spool, maxV int) ([]int64, error) {
	var seqs []int64
	err := s.ReplayVersion(context.Background(), maxV, each(func(r Record) error {
		seqs = append(seqs, r.Seq)
		return nil
	}))
	return seqs, err
}

func seqRange(from, to int64) []int64 {
	var out []int64
	for n := from; n <= to; n++ {
		out = append(out, n)
	}
	return out
}

// The spool in testdata/v1 was written by Spool.Append at 6de21abeb7, before records had versions: a state.json
// and three records (an allow, a deny and a usage row). This build opens it, reads each record as version 1, and
// marshals each back to the bytes on disk, so its digest and every backlog written before it are unchanged.
func TestSpool_V1RecordBytesUnchanged(t *testing.T) {
	src := filepath.Join("testdata", "v1")
	dir := filepath.Join(t.TempDir(), "spool")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	want := files(t, src)
	for name, b := range want {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var m manifest
	if err := json.Unmarshal(want["state.json"], &m); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, m.RunID)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.After(context.Background(), 0, 10)
	if err != nil || len(rows) != 3 {
		t.Fatalf("After = %d rows, %v; want 3", len(rows), err)
	}
	for _, r := range rows {
		file := want[recordName(r.Seq)]
		if v, err := RecordVersionOfBytes(file); err != nil || v != 1 || r.V != 0 {
			t.Fatalf("seq %d: version %d %v, V %d; want 1 and V omitted", r.Seq, v, err, r.V)
		}
		if !r.ValidHash() {
			t.Fatalf("seq %d fails ValidHash", r.Seq)
		}
		b, err := json.Marshal(r)
		if err != nil || !bytes.Equal(b, file) {
			t.Fatalf("seq %d re-marshals to\n%s\nwant the file\n%s", r.Seq, b, file)
		}
	}
	if got := files(t, dir)[recordName(3)]; !bytes.Equal(got, want[recordName(3)]) {
		t.Fatal("opening the spool changed a record file")
	}
}

// A record with nothing new is written without v; one with a span id, and a call record, are written at version 2.
// Each passes ValidHash.
func TestSpool_RecordVersion(t *testing.T) {
	s, dir, id := testSpool(t)
	appendAll(t, s, decision(id), spanDecision(id), callDecision(id))
	got := files(t, dir)
	for seq, want := range map[int64]int{1: 1, 2: 2, 3: 2} {
		b := got[recordName(seq)]
		if v, err := RecordVersionOfBytes(b); err != nil || v != want {
			t.Fatalf("seq %d is version %d %v, want %d", seq, v, err, want)
		}
		if has := bytes.Contains(b, []byte(`"v":`)); has != (want > 1) {
			t.Fatalf("seq %d: names v %v, want %v:\n%s", seq, has, want > 1, b)
		}
	}
	rows, err := s.After(context.Background(), 0, 10)
	if err != nil || len(rows) != 3 {
		t.Fatalf("After = %d rows, %v", len(rows), err)
	}
	for _, r := range rows {
		if !r.ValidHash() || r.V != map[int64]int{1: 0, 2: 2, 3: 2}[r.Seq] {
			t.Fatalf("seq %d: ValidHash %v, V %d", r.Seq, r.ValidHash(), r.V)
		}
	}
	if RecordVersionOf(decision(id)) != 1 || RecordVersionOf(spanDecision(id)) != 2 || RecordVersionOf(callDecision(id)) != 2 {
		t.Fatal("RecordVersionOf disagrees with the records written")
	}
}

// A git transfer's byte counts make a record version 4, written with its v and held from an organisation that stores less.
func TestRecordVersionOfGitTransfer(t *testing.T) {
	s, dir, id := testSpool(t)
	d := decision(id)
	d.GitTransfer = &egress.GitTransfer{BytesOut: 12, BytesIn: 3456, Ending: egress.GitTransferComplete}
	if RecordVersionOf(d) != 4 || RecordVersion != 4 {
		t.Fatalf("RecordVersionOf = %d, RecordVersion = %d, want 4", RecordVersionOf(d), RecordVersion)
	}
	appendAll(t, s, decision(id), d)
	if v, err := RecordVersionOfBytes(files(t, dir)[recordName(2)]); err != nil || v != 4 {
		t.Fatalf("seq 2 is version %d %v, want 4", v, err)
	}
	seqs, err := replaySeqs(s, 3)
	if !errors.Is(err, ErrRecordAhead) || !slices.Equal(seqs, []int64{1}) {
		t.Fatalf("ReplayVersion(3) = %v %v, want row 1 and ErrRecordAhead: an organisation at 3 is not sent it", seqs, err)
	}
	if seqs, err := replaySeqs(s, 4); err != nil || !slices.Equal(seqs, []int64{2}) {
		t.Fatalf("ReplayVersion(4) = %v %v, want row 2", seqs, err)
	}
}

// A policy version makes a record version 3, written with its v and held from an organisation that stores less.
func TestSpool_PolicyVersionIsRecordVersion3(t *testing.T) {
	s, dir, id := testSpool(t)
	d := decision(id)
	d.PolicyVersion = "opa:wardyn-egress/1+0123456789ab"
	if RecordVersionOf(d) != 3 || RecordVersion < 3 {
		t.Fatalf("RecordVersionOf = %d, RecordVersion = %d, want 3", RecordVersionOf(d), RecordVersion)
	}
	appendAll(t, s, decision(id), d)
	if v, err := RecordVersionOfBytes(files(t, dir)[recordName(2)]); err != nil || v != 3 {
		t.Fatalf("seq 2 is version %d %v, want 3", v, err)
	}
	seqs, err := replaySeqs(s, 2)
	if !errors.Is(err, ErrRecordAhead) || !slices.Equal(seqs, []int64{1}) {
		t.Fatalf("ReplayVersion(2) = %v %v, want row 1 and ErrRecordAhead: an organisation at 2 is not sent it", seqs, err)
	}
	if seqs, err := replaySeqs(s, 3); err != nil || !slices.Equal(seqs, []int64{2}) {
		t.Fatalf("ReplayVersion(3) = %v %v, want row 2", seqs, err)
	}
}

// A TLS group on either leg makes a record version 3 and survives the write: the fields ride the version that
// carries them, and a record with only a group is held from an organisation that stores less.
func TestSpool_TLSGroupsAreRecordVersion3(t *testing.T) {
	s, dir, id := testSpool(t)
	agent, origin := decision(id), decision(id)
	agent.AgentTLSGroup, origin.OriginTLSGroup = "X25519MLKEM768", egress.TLSGroupPlaintext
	if RecordVersionOf(agent) != 3 || RecordVersionOf(origin) != 3 || RecordVersionOf(decision(id)) != 1 {
		t.Fatalf("RecordVersionOf = %d/%d/%d, want 3/3/1", RecordVersionOf(agent), RecordVersionOf(origin), RecordVersionOf(decision(id)))
	}
	both := decision(id)
	both.AgentTLSGroup, both.OriginTLSGroup = "X25519", "SecP256r1MLKEM768"
	appendAll(t, s, both)
	b := files(t, dir)[recordName(1)]
	if v, err := RecordVersionOfBytes(b); err != nil || v != 3 {
		t.Fatalf("record is version %d %v, want 3", v, err)
	}
	rows, err := s.After(context.Background(), 0, 10)
	if err != nil || len(rows) != 1 || !rows[0].ValidHash() || rows[0].V != 3 ||
		rows[0].Decision.AgentTLSGroup != "X25519" || rows[0].Decision.OriginTLSGroup != "SecP256r1MLKEM768" {
		t.Fatalf("round trip = %+v, %v", rows, err)
	}
	if _, err := replaySeqs(s, 2); !errors.Is(err, ErrRecordAhead) {
		t.Fatalf("ReplayVersion(2) = %v, want ErrRecordAhead", err)
	}
	if seqs, err := replaySeqs(s, 3); err != nil || !slices.Equal(seqs, []int64{1}) {
		t.Fatalf("ReplayVersion(3) = %v %v, want row 1: held across the reconnect until the organisation stores version 3", seqs, err)
	}
}

// A version-3 record already spooled keeps its place when the organisation drops to version 2: the replay delivers the
// rows before it and holds there, the records written afterwards keep their sequence, and once the organisation
// stores version 3 again everything from the held record on is delivered in order.
func TestSpool_V3BacklogHoldsAcrossOrgRollover(t *testing.T) {
	s, dir, id := testSpool(t)
	held := decision(id)
	held.AgentTLSGroup = "X25519MLKEM768"
	appendAll(t, s, decision(id), held, spanDecision(id), decision(id)) // seq 2 was written while the organisation stored 3
	for pass := range 2 {
		seqs, err := replaySeqs(s, 2)
		want := []int64{1}
		if pass == 1 {
			want = nil // row 1 is acknowledged: nothing moves until the organisation can take row 2
		}
		if !errors.Is(err, ErrRecordAhead) || !slices.Equal(seqs, want) {
			t.Fatalf("pass %d: ReplayVersion(2) = %v %v, want %v and ErrRecordAhead", pass, seqs, err, want)
		}
	}
	got := files(t, dir)
	for seq, v := range map[int64]int{2: 3, 3: 2} {
		if rv, err := RecordVersionOfBytes(got[recordName(seq)]); err != nil || rv != v {
			t.Fatalf("seq %d is version %d %v, want %d: the records after the held one keep their own sequence", seq, rv, err, v)
		}
	}
	if got[recordName(4)] == nil {
		t.Fatal("a record written after the rollover is missing")
	}
	if seqs, err := replaySeqs(s, 3); err != nil || !slices.Equal(seqs, []int64{2, 3, 4}) {
		t.Fatalf("ReplayVersion(3) = %v %v, want 2, 3 and 4 in order", seqs, err)
	}
}

// At version 1 the replay delivers and acknowledges the rows before the first version-2 row, then holds; a second
// call delivers nothing new. At version 2 the held row and the one after it go, in order.
func TestSpool_ReplayVersionHolds(t *testing.T) {
	s, dir, id := testSpool(t)
	appendAll(t, s, decision(id), decision(id), spanDecision(id), decision(id))
	for pass, want := range [][]int64{{1, 2}, nil} {
		seqs, err := replaySeqs(s, 1)
		if !errors.Is(err, ErrRecordAhead) {
			t.Fatalf("ReplayVersion(1) = %v, want ErrRecordAhead", err)
		}
		if pos, _ := s.Get(context.Background()); pos.Seq != 2 {
			t.Fatalf("ack at %d, want 2", pos.Seq)
		}
		if !slices.Equal(seqs, want) {
			t.Fatalf("pass %d delivered %v, want %v", pass, seqs, want)
		}
		on := files(t, dir)
		if on[recordName(3)] == nil || on[recordName(4)] == nil {
			t.Fatal("a held row was reclaimed")
		}
	}
	seqs, err := replaySeqs(s, 2)
	if err != nil || !slices.Equal(seqs, []int64{3, 4}) {
		t.Fatalf("ReplayVersion(2) = %v %v, want 3 and 4", seqs, err)
	}
}

// The version-2 row is the 10th of a 64-row batch: the nine before it are delivered and acknowledged, and the
// batch is cut there, not held whole.
func TestSpool_ReplayVersionHoldsMidBatch(t *testing.T) {
	s, _, id := testSpool(t)
	for n := 1; n <= ReplayBatch; n++ {
		d := decision(id)
		if n == 10 {
			d = spanDecision(id)
		}
		appendAll(t, s, d)
	}
	seqs, err := replaySeqs(s, 1)
	if !errors.Is(err, ErrRecordAhead) || !slices.Equal(seqs, seqRange(1, 9)) {
		t.Fatalf("ReplayVersion(1) = %v %v, want rows 1-9 and ErrRecordAhead", seqs, err)
	}
	if pos, _ := s.Get(context.Background()); pos.Seq != 9 {
		t.Fatalf("ack at %d, want 9", pos.Seq)
	}
}

// A 64-row backlog whose 10th row a later release wrote: the nine before it go, and it and every row after it stay
// on disk byte for byte, unacknowledged, unreclaimed and not counted as lost, through ReplayVersion and Replay alike.
func TestSpool_FutureRecordHeldMidBatch(t *testing.T) {
	for _, viaReplay := range []bool{false, true} {
		s, dir, id := testSpool(t)
		for range ReplayBatch {
			appendAll(t, s, decision(id))
		}
		overwrite(t, s, 10, laterRecord(t, manifestOf(t, s).SpoolID, id, 10))
		before := files(t, dir)
		run := func() ([]int64, error) {
			if !viaReplay {
				return replaySeqs(s, RecordVersion)
			}
			var seqs []int64
			err := s.Replay(context.Background(), each(func(r Record) error { seqs = append(seqs, r.Seq); return nil }))
			return seqs, err
		}
		seqs, err := run()
		if !errors.Is(err, ErrRecordAhead) || !slices.Equal(seqs, seqRange(1, 9)) {
			t.Fatalf("replay %v: %v %v, want rows 1-9 and ErrRecordAhead", viaReplay, seqs, err)
		}
		if seqs, err := run(); !errors.Is(err, ErrRecordAhead) || len(seqs) != 0 {
			t.Fatalf("second replay %v: %v %v, want nothing and ErrRecordAhead", viaReplay, seqs, err)
		}
		m := manifestOf(t, s)
		if m.Ack.Seq != 9 || m.Last != ReplayBatch || m.PendingLoss != nil || m.Drops != 0 {
			t.Fatalf("manifest ack %d last %d loss %v drops %d; want 9, %d, none, 0", m.Ack.Seq, m.Last, m.PendingLoss, m.Drops, ReplayBatch)
		}
		after := files(t, dir)
		for n := int64(10); n <= ReplayBatch; n++ {
			if !bytes.Equal(after[recordName(n)], before[recordName(n)]) {
				t.Fatalf("row %d changed or went", n)
			}
		}
		if after[recordName(ReplayBatch+1)] != nil {
			t.Fatal("a record past the backlog was written")
		}
		if !bytes.Contains(after[recordName(10)], []byte("FUTUREMARKER")) {
			t.Fatal("the later record lost its field")
		}
	}
}

// A malformed record at a version this build reads is today's mismatch, never a hold, and stays on disk.
func TestSpool_MalformedSupportedRecordFails(t *testing.T) {
	type mutate func(t *testing.T, real []byte) []byte
	asMap := func(t *testing.T, b []byte) map[string]any {
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	setV := func(v any) mutate {
		return func(t *testing.T, real []byte) []byte {
			m := asMap(t, real)
			m["v"] = v
			return rehash(t, m)
		}
	}
	cases := map[string]mutate{
		"v2 with one byte of its decision changed": func(t *testing.T, real []byte) []byte {
			return bytes.Replace(real, []byte("example.test"), []byte("examplf.test"), 1)
		},
		"v2 with an extra field": func(t *testing.T, real []byte) []byte {
			m := asMap(t, real)
			m["decision"].(map[string]any)["extra"] = 1
			return rehash(t, m)
		},
		"no v and a wrong hash": func(t *testing.T, real []byte) []byte {
			m := asMap(t, real)
			delete(m, "v")
			b, _ := json.Marshal(m)
			return b
		},
		`v "2"`:  setV("2"),
		"v -1":   setV(-1),
		"v 1.5":  setV(1.5),
		"v null": setV(nil),
		"top-level V": func(t *testing.T, real []byte) []byte {
			m := asMap(t, real)
			delete(m, "v")
			m["V"] = 2
			return rehash(t, m)
		},
		"not an object": func(*testing.T, []byte) []byte { return []byte(`[1]`) },
		"only null":     func(*testing.T, []byte) []byte { return []byte(`null`) },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			s, dir, id := testSpool(t)
			appendAll(t, s, spanDecision(id))
			real := files(t, dir)[recordName(1)]
			b := mut(t, real)
			overwrite(t, s, 1, b)
			seqs, err := replaySeqs(s, RecordVersion)
			if err == nil || errors.Is(err, ErrRecordAhead) || !strings.Contains(err.Error(), "spool row identity or hash mismatch") || len(seqs) != 0 {
				t.Fatalf("replay = %v %v, want the mismatch and nothing delivered", seqs, err)
			}
			if got := files(t, dir)[recordName(1)]; !bytes.Equal(got, b) {
				t.Fatal("the malformed record changed or went")
			}
		})
	}
}

func TestRecordVersionOfBytes(t *testing.T) {
	for in, want := range map[string]int{
		`{"seq":1}`: 1, `{"v":0}`: 1, `{"v":2}`: 2, `{"v":3,"future":{"x":1}}`: 3,
		`null`: -1, `{"v":null}`: -1, `{"v": null }`: -1, `{"v":"2"}`: -1, `{"v":1.5}`: -1, `{"v":1e3}`: -1,
		`{"v":-1}`: -1, `{"v":99999999999999999999}`: -1, `{"V":3}`: -1, `[1]`: -1, `"x"`: -1, `7`: -1, ``: -1, `{`: -1,
		// Two top-level versions, in either order, are ambiguous; so is one spelled with an escape.
		`{"v":null,"v":2}`: -1, `{"v":2,"v":null}`: -1, `{"v":3,"v":2}`: -1, `{"v":2,"v":3}`: -1, `{"v":2,"v":2}`: -1,
		`{"\u0076":3,"v":2}`: -1, `{"v":2} {}`: -1,
		// A v inside another field is not the record's version.
		`{"decision":{"v":5},"v":2}`: 2, `{"decision":{"v":null,"V":9},"x":[{"v":1}]}`: 1,
	} {
		v, err := RecordVersionOfBytes([]byte(in))
		if want < 0 {
			if err == nil {
				t.Errorf("%q = %d, want an error", in, v)
			}
			continue
		}
		if err != nil || v != want {
			t.Errorf("%q = %d %v, want %d", in, v, err, want)
		}
	}
}

// Set naming a record this build cannot read refuses and changes nothing: no acknowledgement can name one, since it
// is never sent.
func TestSpool_SetRefusesUnreadableRecord(t *testing.T) {
	s, dir, id := testSpool(t)
	appendAll(t, s, decision(id), decision(id))
	b := laterRecord(t, manifestOf(t, s).SpoolID, id, 2)
	overwrite(t, s, 2, b)
	var rec struct{ Hash string }
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	before := files(t, dir)
	err := s.Set(context.Background(), ackcursor.Pos{Seq: 2, Hash: rec.Hash})
	if err == nil || err.Error() != "acknowledgement names a record this build cannot read" {
		t.Fatalf("Set = %v, want the refusal", err)
	}
	if after := files(t, dir); !maps.EqualFunc(before, after, bytes.Equal) {
		t.Fatal("a refused Set changed the spool")
	}
}

// A record file over MaxRecordBytes is refused by the file checks, so its version is never read from unbounded bytes.
func TestSpool_OversizedRecordRefusedBeforeDecode(t *testing.T) {
	s, _, id := testSpool(t)
	appendAll(t, s, decision(id))
	overwrite(t, s, 1, append([]byte(`{"v":3,"pad":"`), append(bytes.Repeat([]byte("a"), MaxRecordBytes), '"', '}')...))
	if _, err := s.After(context.Background(), 0, 10); err == nil || err.Error() != "unsafe or oversized spool file" {
		t.Fatalf("After = %v, want the oversized refusal", err)
	}
	if _, err := replaySeqs(s, RecordVersion); err == nil || errors.Is(err, ErrRecordAhead) {
		t.Fatalf("replay = %v, want the oversized refusal, not a hold", err)
	}
}

// declared is record b re-declared at version v with a hash this build's digest accepts: "absent" drops v, "0"
// writes an explicit "v":0 (which the typed digest omits, as it omits an absent v), "1" writes "v":1.
func declared(t *testing.T, b []byte, v string) []byte {
	t.Helper()
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	r.V = map[string]int{"absent": 0, "0": 0, "1": 1}[v]
	r.Hash = r.digest()
	out, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if v == "0" {
		out = append([]byte(`{"v":0,`), out[1:]...)
	}
	if !r.ValidHash() {
		t.Fatal("the re-declared record's hash is not valid")
	}
	return out
}

// A record whose declared version (absent, 0 or 1) is below what it holds (a call record or a span id) is malformed,
// though its hash is valid: never delivered, at the organisation's version 1 or this build's, and kept on disk. A
// genuine version-1 record declared the same ways is delivered.
func TestSpool_UnderDeclaredVersionFails(t *testing.T) {
	for _, v := range []string{"absent", "0", "1"} {
		for kind, d := range map[string]func(uuid.UUID) egress.DecisionLog{"call record": callDecision, "span id": spanDecision} {
			t.Run("v "+v+" "+kind, func(t *testing.T) {
				s, dir, id := testSpool(t)
				appendAll(t, s, d(id))
				b := declared(t, files(t, dir)[recordName(1)], v)
				overwrite(t, s, 1, b)
				for _, maxV := range []int{1, RecordVersion} {
					seqs, err := replaySeqs(s, maxV)
					if err == nil || errors.Is(err, ErrRecordAhead) || !strings.Contains(err.Error(), "spool row identity or hash mismatch") || len(seqs) != 0 {
						t.Fatalf("replay at %d = %v %v, want the mismatch and nothing delivered", maxV, seqs, err)
					}
				}
				if got := files(t, dir)[recordName(1)]; !bytes.Equal(got, b) {
					t.Fatal("the record changed or went")
				}
			})
		}
		t.Run("v "+v+" genuine version 1", func(t *testing.T) {
			s, dir, id := testSpool(t)
			appendAll(t, s, decision(id))
			overwrite(t, s, 1, declared(t, files(t, dir)[recordName(1)], v))
			// After, not a whole replay: the rewritten file's size no longer matches the manifest's byte count,
			// which only Set's reclaim checks.
			if rows, held, err := s.afterVersion(context.Background(), 0, 10, 1); err != nil || held != 0 || len(rows) != 1 {
				t.Fatalf("read at version 1 = %d rows, held at %d, %v; want seq 1", len(rows), held, err)
			}
		})
	}
}

// ReplayVersion never reads above this build's own version, whatever its caller asks: a record of the version after it is held.
func TestSpool_ReplayVersionBoundedByBuild(t *testing.T) {
	s, dir, id := testSpool(t)
	appendAll(t, s, decision(id), decision(id))
	b := laterRecord(t, manifestOf(t, s).SpoolID, id, 2)
	overwrite(t, s, 2, b)
	seqs, err := replaySeqs(s, RecordVersion+1)
	if !errors.Is(err, ErrRecordAhead) || !slices.Equal(seqs, []int64{1}) {
		t.Fatalf("replay above this build's version = %v %v, want seq 1 then the hold", seqs, err)
	}
	if got := files(t, dir)[recordName(2)]; !bytes.Equal(got, b) {
		t.Fatal("the held record changed or went")
	}
}

// Set checks every record its acknowledgement covers, not only the one it names: an unreadable or newer record in
// the middle refuses it, and the ack and every file stay as they were.
func TestSpool_SetChecksTheWholeInterval(t *testing.T) {
	for name, middle := range map[string]func(t *testing.T, spoolID, runID uuid.UUID) []byte{
		"unreadable": func(*testing.T, uuid.UUID, uuid.UUID) []byte { return []byte(`{"v":null}`) },
		"future":     func(t *testing.T, spoolID, runID uuid.UUID) []byte { return laterRecord(t, spoolID, runID, 2) },
	} {
		t.Run(name, func(t *testing.T) {
			s, dir, id := testSpool(t)
			appendAll(t, s, decision(id), decision(id), decision(id))
			rows, err := s.After(context.Background(), 0, 10)
			if err != nil || len(rows) != 3 {
				t.Fatalf("After = %d rows %v", len(rows), err)
			}
			overwrite(t, s, 2, middle(t, manifestOf(t, s).SpoolID, id))
			before, ack := files(t, dir), manifestOf(t, s).Ack
			if err := s.Set(context.Background(), rows[2].Position()); err == nil {
				t.Fatal("Set over the middle record succeeded")
			}
			if after := files(t, dir); !maps.EqualFunc(before, after, bytes.Equal) || manifestOf(t, s).Ack != ack {
				t.Fatal("a refused Set changed the spool")
			}
		})
	}
}
