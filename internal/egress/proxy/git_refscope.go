// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A ref-scoped repository (Config.GitReadRefs) is fetched only over git protocol version 2, and only from the
// tips of refs the run may read. The proxy rewrites the capability advertisement to a safe subset, parses every
// upload-pack command itself, filters every ls-refs answer to the readable refs, and forwards a fetch only when
// every `want` is an object id it let through in such an answer. It does not read the pack: it relies on the
// forge sending only objects reachable from the wanted tips, which is git's own rule. An unscoped repository is
// served as before.

const (
	// ruleSourceGitRefScope marks a brokered git request refused because its repository is ref-scoped.
	ruleSourceGitRefScope = "brokered:git:ref-scope"
	// maxRefScopeRequest caps the decoded upload-pack body: a stateless fetch resends its wants and haves each round.
	maxRefScopeRequest = 8 << 20
	// maxRefScopeAdvert caps the capability advertisement the proxy rewrites.
	maxRefScopeAdvert = 64 << 10
	// maxRefTipsPerRepo caps the object ids remembered as tips for one repository.
	maxRefTipsPerRepo = 65536

	advertUploadServiceLine = "# service=git-upload-pack\n"
	// maxDeepen is the largest `deepen` a ref-scoped fetch may send. 2147483647 is what `git fetch --unshallow`
	// sends: with it upload-pack un-shallows every commit the client claims shallow and adds their parents to the
	// wanted set with no reachability check.
	maxDeepen = 2147483646
)

type refScopeKind int

const (
	refScopeAdvert refScopeKind = iota + 1
	refScopeLsRefs
	refScopeFetch
	// refScopeReceiveAdvert is the receive-pack (push) reference advertisement, which lists every ref.
	refScopeReceiveAdvert
)

// refScopeReq is a request the ref-scope gate cleared: its kind and, for a POST, the body to send on, re-encoded
// from the lines that were validated.
type refScopeReq struct {
	kind refScopeKind
	r    *http.Request
	body []byte
	// wants is a fetch's object ids; reread is set when one of them is not a tip the proxy has seen, so the
	// readable refs are read from the forge once before the fetch is judged (refScopeReread).
	wants  []string
	reread bool
	// noThin is whether the push advertisement must carry no-thin (the run has push content rules).
	noThin bool
}

// refScopeRefusal is a refused request: the status and the sentence the sandbox is shown.
type refScopeRefusal struct {
	status int
	msg    string
}

func (e *refScopeRefusal) Error() string { return e.msg }

func refusal(status int, format string, a ...any) *refScopeRefusal {
	return &refScopeRefusal{status: status, msg: fmt.Sprintf("wardyn: "+format, a...)}
}

// canonicalGitReadRefs lower-cases the keys of the ref-scoped repositories. It keeps EVERY key whatever its list
// (nil and empty both mean nothing readable): dropping such a key would leave the repository unscoped. Two keys
// that fold to one are met, never overwritten.
func canonicalGitReadRefs(in map[string][]string) map[string][]string {
	out := make(map[string][]string, len(in))
	for k, refs := range in {
		k = strings.ToLower(strings.TrimSpace(k))
		cur := append([]string{}, refs...)
		if prev, ok := out[k]; ok {
			cur = *types.MeetGitHubReadRefs(&prev, &cur)
		}
		out[k] = cur
	}
	return out
}

// refScope gates one brokered request to a ref-scoped repository. It returns nil, true for a repository that is
// not ref-scoped and for a receive-pack POST (confinePush holds every pushed ref to the run's own branches).
// Otherwise a refusal is answered here (and false returned), before any token is minted. A fetch that asks for an
// object the proxy has not seen as a tip is not refused here: refScopeReread reads the readable refs first.
func (p *Proxy) refScope(w http.ResponseWriter, r *http.Request, orgRepo, rest string) (*refScopeReq, bool) {
	if _, scoped := p.gitReadRefs[orgRepo]; !scoped {
		return nil, true
	}
	var kind refScopeKind
	switch {
	case rest == "info/refs" && r.URL.Query().Get("service") == "git-upload-pack":
		kind = refScopeAdvert
	case rest == "git-upload-pack":
	case rest == "git-receive-pack", rest == "info/refs" && r.URL.Query().Get("service") == "git-receive-pack":
		kind = refScopeReceiveAdvert // the advertisement, or the push itself (below)
	default:
		return nil, true
	}
	s := &refScopeReq{kind: kind, r: r}
	deny := func(e *refScopeRefusal) (*refScopeReq, bool) {
		p.emitGitDecision(r, egress.Deny, ruleSourceGitRefScope)
		p.denyAttributed(w, e.msg, e.status)
		return nil, false
	}
	if kind == refScopeReceiveAdvert {
		// A push can set any ref to an object id the forge already holds without sending that object, so an
		// unconfined push could point a readable ref at a commit the run may not read and then fetch it.
		if !BranchNSEnforced() || p.policy.GitPushAnyBranch() {
			return deny(refusal(http.StatusForbidden, "%s is ref-scoped, and this run's pushes are not confined to its own "+
				"branches, so pushing to it is refused", orgRepo))
		}
		if rest == "git-receive-pack" {
			return nil, true
		}
		s.noThin = p.noThinAdvert(r, rest)
		return s, true
	}
	if !gitProtocolV2(r.Header) {
		return deny(refusal(http.StatusForbidden,
			"%s is ref-scoped and is read only over git protocol version 2; run git with -c protocol.version=2", orgRepo))
	}
	if kind == refScopeAdvert {
		return s, true
	}
	data, e := readRefScopeBody(r)
	if e != nil {
		return deny(e)
	}
	cmd, body, wants, e := parseRefScopeRequest(data)
	if e != nil {
		return deny(e)
	}
	s.body = body
	if cmd == "ls-refs" {
		s.kind = refScopeLsRefs
		return s, true
	}
	s.kind = refScopeFetch
	s.wants = wants
	for _, oid := range wants {
		if p.refTips.has(orgRepo, oid) {
			continue
		}
		if len(p.gitReadRefs[orgRepo]) == 0 {
			return deny(refScopeNonTip()) // nothing is readable, so a re-read cannot find a tip
		}
		s.reread = true
		break
	}
	return s, true
}

// refScopeNonTip is the refusal of a fetch that asks for an object that is not the tip of a readable ref.
func refScopeNonTip() *refScopeRefusal {
	return refusal(http.StatusForbidden, "this fetch asks for an object that is not the tip of a branch or tag "+
		"this run may read. Fetch a branch or tag by name; fetching a commit by id is refused.")
}

// gitProtocolV2 reports whether the Git-Protocol header carries the element version=2.
func gitProtocolV2(h http.Header) bool {
	for _, v := range h.Values("Git-Protocol") {
		for _, el := range strings.Split(v, ":") {
			if el == "version=2" {
				return true
			}
		}
	}
	return false
}

// readRefScopeBody reads the decoded upload-pack request body, at most maxRefScopeRequest bytes.
func readRefScopeBody(r *http.Request) ([]byte, *refScopeRefusal) {
	var src io.Reader = r.Body
	if enc, coded := nonIdentityEncoding(r.Header); coded {
		if !strings.EqualFold(enc, "gzip") {
			return nil, refusal(http.StatusUnsupportedMediaType,
				"cannot read a %s-encoded git request for a ref-scoped repository", printable(enc))
		}
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, refusal(http.StatusBadRequest, "malformed gzip git request for a ref-scoped repository")
		}
		defer func() { _ = zr.Close() }()
		src = zr
	}
	data, err := io.ReadAll(io.LimitReader(src, maxRefScopeRequest+1))
	if err != nil {
		return nil, refusal(http.StatusBadRequest, "could not read the git request for a ref-scoped repository")
	}
	if len(data) > maxRefScopeRequest {
		return nil, refusal(http.StatusRequestEntityTooLarge, "the git request is too large for a ref-scoped repository")
	}
	return data, nil
}

// printable is s cut to 48 bytes with every byte outside printable ASCII replaced, for a refusal sentence.
func printable(s string) string {
	if len(s) > 48 {
		s = s[:48]
	}
	b := []byte(s)
	for i, c := range b {
		if c < 0x21 || c > 0x7e {
			b[i] = '?'
		}
	}
	return string(b)
}

// pktKind is the kind of one protocol version 2 packet.
type pktKind int

const (
	pktData  pktKind = iota
	pktFlush         // 0000
	pktDelim         // 0001
	pktEnd           // 0002 (response-end)
)

// readPktV2 reads one pkt-line, returning 0001 (delim) and 0002 (response-end) as kinds of their own. It is
// separate from readPkt, which refuses lengths 1-3 and which the push path relies on.
func readPktV2(r io.Reader) (pktKind, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n, err := strconv.ParseUint(string(hdr[:]), 16, 32)
	if err != nil {
		return 0, nil, fmt.Errorf("malformed pkt-line length %q", hdr[:])
	}
	switch {
	case n == 0:
		return pktFlush, nil, nil
	case n == 1:
		return pktDelim, nil, nil
	case n == 2:
		return pktEnd, nil, nil
	case n == 3 || n > maxPktLine:
		return 0, nil, fmt.Errorf("unexpected pkt-line length %d", n)
	}
	payload := make([]byte, n-4)
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return pktData, payload, nil
}

// pktLine frames payload as one pkt-line.
func refScopePkt(payload []byte) []byte {
	return append([]byte(fmt.Sprintf("%04x", len(payload)+4)), payload...)
}

// refScopeLine is a request line's text: one trailing LF is the line's own, and a NUL or any other LF is refused,
// so the forge sees exactly what was checked.
func refScopeLine(payload []byte) (string, bool) {
	if bytes.IndexByte(payload, 0) >= 0 {
		return "", false
	}
	line := string(bytes.TrimSuffix(payload, []byte("\n")))
	if strings.Contains(line, "\n") {
		return "", false
	}
	return line, true
}

func isOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// parseRefScopeRequest validates one protocol version 2 command request (ls-refs or fetch, nothing after the
// flush) and returns the command, the body to send on (the validated lines, include-tag dropped) and the fetch's
// wants.
func parseRefScopeRequest(data []byte) (cmd string, body []byte, wants []string, _ *refScopeRefusal) {
	malformed := func() *refScopeRefusal {
		return refusal(http.StatusBadRequest, "malformed git request for a ref-scoped repository")
	}
	rd := bytes.NewReader(data)
	kind, payload, err := readPktV2(rd)
	if err != nil || kind != pktData {
		return "", nil, nil, malformed()
	}
	line, ok := refScopeLine(payload)
	name, found := strings.CutPrefix(line, "command=")
	if !ok || !found {
		return "", nil, nil, malformed()
	}
	if name != "ls-refs" && name != "fetch" {
		return "", nil, nil, refusal(http.StatusForbidden,
			"the git command %s is not served for a ref-scoped repository", printable(name))
	}
	out := refScopePkt(payload)
	inArgs := false
	for {
		kind, payload, err = readPktV2(rd)
		if err != nil {
			return "", nil, nil, malformed()
		}
		switch kind {
		case pktEnd:
			return "", nil, nil, malformed()
		case pktFlush:
			if rd.Len() != 0 {
				return "", nil, nil, refusal(http.StatusBadRequest,
					"unexpected data after the end of a git request for a ref-scoped repository")
			}
			return name, append(out, "0000"...), wants, nil
		case pktDelim:
			if inArgs {
				return "", nil, nil, malformed()
			}
			inArgs = true
			out = append(out, "0001"...)
			continue
		}
		line, ok = refScopeLine(payload)
		if !ok {
			return "", nil, nil, malformed()
		}
		if !inArgs {
			if !strings.HasPrefix(line, "agent=") && !strings.HasPrefix(line, "object-format=") {
				return "", nil, nil, refusal(http.StatusForbidden,
					"the git capability %s is not available for a ref-scoped repository", printable(strings.SplitN(line, "=", 2)[0]))
			}
			out = append(out, refScopePkt(payload)...)
			continue
		}
		keep, want, e := refScopeArg(name, line)
		if e != nil {
			return "", nil, nil, e
		}
		if want != "" {
			wants = append(wants, want)
		}
		if keep {
			out = append(out, refScopePkt(payload)...)
		}
	}
}

// refScopeArg judges one command argument: whether it is forwarded, and the object id when it is a want.
func refScopeArg(cmd, line string) (keep bool, want string, _ *refScopeRefusal) {
	arg, val, hasVal := strings.Cut(line, " ")
	if cmd == "ls-refs" {
		switch {
		case !hasVal && (arg == "symrefs" || arg == "peel" || arg == "unborn"):
			return true, "", nil
		case arg == "ref-prefix" && hasVal && val != "":
			return true, "", nil
		}
		return false, "", refusal(http.StatusForbidden,
			"the ls-refs argument %s is not available for a ref-scoped repository", printable(arg))
	}
	unavailable := func(suffix string) *refScopeRefusal {
		return refusal(http.StatusForbidden,
			"the fetch argument %s is not available for a ref-scoped repository%s", printable(arg), suffix)
	}
	if !hasVal {
		switch arg {
		case "done", "thin-pack", "no-progress", "ofs-delta", "wait-for-done", "sideband-all":
			return true, "", nil
		case "include-tag":
			return false, "", nil
		case "deepen-relative":
			return false, "", unavailable("; use --depth instead of --deepen")
		}
		return false, "", unavailable("")
	}
	switch arg {
	case "want", "have", "shallow":
		if !isOID(val) {
			return false, "", refusal(http.StatusBadRequest, "malformed git request for a ref-scoped repository")
		}
		if arg == "want" {
			return true, val, nil
		}
		return true, "", nil
	case "deepen":
		if val == "2147483647" {
			return false, "", refusal(http.StatusForbidden, "the fetch argument deepen 2147483647 is not available "+
				"for a ref-scoped repository; use --depth")
		}
		if n, err := strconv.ParseUint(val, 10, 32); err != nil || n < 1 || n > maxDeepen || val[0] == '0' || !allDigits(val) {
			return false, "", refusal(http.StatusForbidden, "the fetch argument deepen needs a depth from 1 to %d "+
				"for a ref-scoped repository", maxDeepen)
		}
		return true, "", nil
	case "deepen-since":
		if !allDigits(val) || len(val) > 18 {
			return false, "", unavailable("")
		}
		return true, "", nil
	}
	return false, "", unavailable("")
}

// refListAskHeaders are the agent's headers that can make a forge, or a cache in front of it, answer a ref list
// with a part or a stored copy instead of a 200 the proxy filters; a ref-list request drops them.
var refListAskHeaders = []string{"Range", "If-Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"}

// outbound sets the headers the forge sees: protocol version 2 (none for the push advertisement), an
// identity-coded answer and, for a POST, the length of the re-encoded body (which is sent identity-coded). A
// ref list (an advertisement or ls-refs) goes without the agent's range and conditional headers.
func (s *refScopeReq) outbound(out *http.Request) {
	if s.kind != refScopeFetch {
		for _, h := range refListAskHeaders {
			out.Header.Del(h)
		}
	}
	if s.kind == refScopeReceiveAdvert {
		// git pushes over the original protocol even when version 2 is configured, so the forge answers with
		// the plain ref list the proxy filters.
		out.Header.Del("Git-Protocol")
	} else {
		out.Header.Set("Git-Protocol", "version=2")
	}
	out.Header.Set("Accept-Encoding", "identity")
	if s.body != nil {
		out.ContentLength = int64(len(s.body))
		out.Header.Del("Content-Encoding")
		out.Header.Del("Content-Length")
	}
}

// relayRefScoped answers a cleared request from the forge's response, rewriting the advertisement and filtering
// ls-refs. It returns false when the response is to be relayed unchanged: a fetch (the pack is not read) or a
// forge answer that is not a 2xx. A 2xx other than 200 to a ref list (a 206, a 203) is a bad answer: its body may
// hold ref lines, and only a 200 is filtered.
func (p *Proxy) relayRefScoped(w http.ResponseWriter, resp *http.Response, s *refScopeReq, orgRepo string) bool {
	if s.kind == refScopeFetch || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	if resp.StatusCode != http.StatusOK {
		p.refScopeBadAnswer(w, s)
		return true
	}
	if _, coded := nonIdentityEncoding(resp.Header); coded {
		p.refScopeBadAnswer(w, s)
		return true
	}
	if s.kind == refScopeReceiveAdvert {
		p.relayReceiveAdvert(w, resp, s, orgRepo)
		return true
	}
	if s.kind == refScopeLsRefs {
		p.relayLsRefs(w, resp, orgRepo)
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRefScopeAdvert+1))
	var out []byte
	ok := err == nil && len(raw) <= maxRefScopeAdvert
	if ok {
		out, ok = rewriteV2Advert(raw)
	}
	if !ok {
		p.refScopeBadAnswer(w, s)
		return true
	}
	w, done := p.scrubbed(w, resp)
	defer done()
	dst := w.Header()
	copyHeader(dst, resp.Header)
	removeHopByHop(dst)
	dst.Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
	return true
}

// refScopeBadAnswer refuses a forge answer a ref-scoped repository cannot use.
func (p *Proxy) refScopeBadAnswer(w http.ResponseWriter, s *refScopeReq) {
	p.emitGitDecision(s.r, egress.Deny, ruleSourceGitRefScope)
	msg := "wardyn: the forge did not answer with git protocol version 2, which a ref-scoped repository needs"
	if s.kind == refScopeReceiveAdvert {
		msg = "wardyn: could not read the forge's list of refs for a push to a ref-scoped repository"
	}
	p.denyAttributed(w, msg, http.StatusBadGateway)
}

// rewriteV2Advert keeps a version 2 capability advertisement to the safe subset: version, agent, object-format,
// ls-refs (with unborn) and fetch (with shallow, wait-for-done and sideband-all). The optional smart-HTTP service
// line is kept. ok=false: the answer is not a version 2 advertisement.
func rewriteV2Advert(raw []byte) ([]byte, bool) {
	rd := bytes.NewReader(raw)
	var out []byte
	kind, payload, err := readPktV2(rd)
	if err != nil {
		return nil, false
	}
	if kind == pktData && string(payload) == advertUploadServiceLine {
		out = append(refScopePkt(payload), "0000"...)
		if k, _, err := readPktV2(rd); err != nil || k != pktFlush {
			return nil, false
		}
		kind, payload, err = readPktV2(rd)
		if err != nil {
			return nil, false
		}
	}
	if line, ok := refScopeLine(payload); kind != pktData || !ok || line != "version 2" {
		return nil, false
	}
	out = append(out, refScopePkt([]byte("version 2\n"))...)
	for {
		kind, payload, err = readPktV2(rd)
		if err != nil {
			return nil, false
		}
		switch kind {
		case pktFlush:
			return append(out, "0000"...), true
		case pktData:
			if line, ok := refScopeLine(payload); ok {
				if kept, ok := keepAdvertLine(line); ok {
					out = append(out, refScopePkt([]byte(kept+"\n"))...)
				}
			}
		default:
			return nil, false
		}
	}
}

// keepAdvertLine is the safe form of one capability line, or false when the line is dropped.
func keepAdvertLine(line string) (string, bool) {
	name, val, _ := strings.Cut(line, "=")
	keepValues := func(allowed ...string) string {
		kept := []string{}
		for _, f := range strings.Fields(val) {
			for _, a := range allowed {
				if f == a {
					kept = append(kept, f)
				}
			}
		}
		if len(kept) == 0 {
			return name
		}
		return name + "=" + strings.Join(kept, " ")
	}
	switch name {
	case "agent", "object-format":
		return line, true
	case "ls-refs":
		return keepValues("unborn"), true
	case "fetch":
		return keepValues("shallow", "wait-for-done", "sideband-all"), true
	}
	return "", false
}

// relayLsRefs streams the forge's ls-refs answer, keeping only the refs the run may read and recording their
// object ids as tips before the answer ends.
func (p *Proxy) relayLsRefs(w http.ResponseWriter, resp *http.Response, orgRepo string) {
	sw, done := p.scrubbed(w, resp)
	dst := sw.Header()
	copyHeader(dst, resp.Header)
	removeHopByHop(dst)
	dst.Del("Content-Length")
	sw.WriteHeader(http.StatusOK)
	complete := p.filterLsRefs(sw, resp.Body, orgRepo)
	done()
	if complete {
		finishAnswer(w, resp.Body) // the client's answer is whole; what is read on from here waits on nothing it sees
	}
}

// refScopeDrainWait is how long a filtered answer's body is read on after the client's answer is written: a forge that
// ends its answer at the flush has nothing left to read, and one that keeps its stream open must not hold the client,
// whose answer ends only when its handler returns.
const refScopeDrainWait = 500 * time.Millisecond

// finishAnswer flushes what the client was sent, marks the counted answer whole (answerWhole), then reads on what is
// left of an answer body the filter has already finished with, so the bytes the forge still sends are counted
// (drainRest). An upstream that keeps its stream open past the read-on is closed, and its transfer stays complete.
func finishAnswer(w http.ResponseWriter, body io.ReadCloser) {
	_ = http.NewResponseController(w).Flush()
	answerWhole(body)
	drainRest(body)
}

// drainRest reads what is left of an answer body the filter has already finished with, up to 64 KiB and for no longer
// than refScopeDrainWait: closing the body ends a read an upstream that stays open has held.
func drainRest(body io.ReadCloser) {
	stop := time.AfterFunc(refScopeDrainWait, func() { _ = body.Close() })
	defer stop.Stop()
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
}

// filterLsRefs copies an ls-refs answer from src to dst, keeping only the refs the run may read, and records
// their object ids as tips. It reports whether the answer ended with its flush.
func (p *Proxy) filterLsRefs(dst io.Writer, src io.Reader, orgRepo string) (complete bool) {
	refs := p.gitReadRefs[orgRepo]
	var tips []string
	defer func() { p.refTips.add(orgRepo, tips) }()
	for {
		kind, payload, err := readPktV2(src)
		if err != nil {
			return false
		}
		switch kind {
		case pktFlush:
			p.refTips.add(orgRepo, tips)
			tips = nil
			_, _ = dst.Write([]byte("0000"))
			return true
		case pktDelim:
			_, _ = dst.Write([]byte("0001"))
		case pktEnd:
			_, _ = dst.Write([]byte("0002"))
		default:
			if bytes.HasPrefix(payload, []byte("ERR ")) {
				_, _ = dst.Write(refScopePkt(payload))
				continue
			}
			oids, keep := refScopeLsRefsLine(refs, payload)
			if !keep || len(tips)+len(oids) > maxRefTipsPerRepo {
				continue
			}
			tips = append(tips, oids...)
			_, _ = dst.Write(refScopePkt(payload))
		}
	}
}

// refScopeLsRefsLine judges one ls-refs answer line, `<oid|unborn> <refname> [symref-target:<t>] [peeled:<oid>]`:
// kept only when the ref, and any symref target, may be read. HEAD is kept only with an allowed symref target; a
// line with any other attribute is dropped. It returns the object ids to remember as tips.
func refScopeLsRefsLine(refs []string, payload []byte) (oids []string, keep bool) {
	line, ok := refScopeLine(payload)
	if !ok {
		return nil, false
	}
	f := strings.Split(line, " ")
	if len(f) < 2 {
		return nil, false
	}
	oid, name := f[0], f[1]
	var target, peeled string
	for _, a := range f[2:] {
		if v, ok := strings.CutPrefix(a, "symref-target:"); ok && target == "" && v != "" {
			target = v
		} else if v, ok := strings.CutPrefix(a, "peeled:"); ok && peeled == "" && isOID(v) {
			peeled = v
		} else {
			return nil, false
		}
	}
	if oid != "unborn" && !isOID(oid) {
		return nil, false
	}
	if name == "HEAD" {
		if target == "" || !types.GitHubReadRefAllowed(refs, target) {
			return nil, false
		}
	} else if oid == "unborn" || !types.GitHubReadRefAllowed(refs, name) ||
		(target != "" && !types.GitHubReadRefAllowed(refs, target)) {
		return nil, false
	}
	if oid != "unborn" {
		oids = append(oids, oid)
	}
	if peeled != "" {
		oids = append(oids, peeled)
	}
	return oids, true
}

// refTipCache remembers, per repository, the object ids the proxy let through in a filtered ls-refs answer.
type refTipCache struct {
	mu   sync.Mutex
	tips map[string]map[string]struct{}
}

// add remembers oids for repo. When the repository would pass maxRefTipsPerRepo it starts again from these oids.
func (c *refTipCache) add(repo string, oids []string) {
	if len(oids) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tips == nil {
		c.tips = map[string]map[string]struct{}{}
	}
	m := c.tips[repo]
	if m == nil || len(m)+len(oids) > maxRefTipsPerRepo {
		m = make(map[string]struct{}, len(oids))
		c.tips[repo] = m
	}
	for _, oid := range oids {
		m[oid] = struct{}{}
	}
}

func (c *refTipCache) has(repo, oid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.tips[repo][oid]
	return ok
}
