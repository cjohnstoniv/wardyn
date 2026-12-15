// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The push side of a ref-scoped repository (Config.GitReadRefs): the receive-pack reference advertisement is
// filtered, a fetch that asks for an object the proxy has not yet seen as a tip is checked against a fresh read of
// the readable refs, and the GitHub CLI door refuses what would read the repository's code another way.

const (
	// ruleSourceGitRefScopeRead marks the run proxy's own read of a ref-scoped repository's branch and tag list.
	// It is made when a fetch asked for an object the proxy had not yet seen as a tip, for example after the proxy
	// restarted. Allow only. Its bytes are the proxy's own: they are not part of the transfer byte counts recorded
	// for the fetch it checked.
	ruleSourceGitRefScopeRead = "brokered:git:ref-scope-read"
	// maxRefScopeReread caps the ls-refs answer the proxy reads for itself.
	maxRefScopeReread = 32 << 20
	// receiveAdvertHold is how much of a filtered push advertisement is held back before the answer is committed.
	// While nothing has been sent, a line the filter does not know can still be answered with a refusal.
	receiveAdvertHold = 64 << 10
)

// heldAnswer is the filtered push advertisement on its way to the run. It is held until it passes receiveAdvertHold
// or ends, so that a line the filter does not know can still be refused with a status of its own; after that it
// streams.
type heldAnswer struct {
	p    *Proxy
	w    http.ResponseWriter
	resp *http.Response
	buf  []byte
	sent bool
	done func()
}

func (h *heldAnswer) write(b []byte) {
	if h.sent {
		_, _ = h.w.Write(b)
		return
	}
	h.buf = append(h.buf, b...)
	if len(h.buf) > receiveAdvertHold {
		h.commit()
	}
}

// commit writes the status and headers and then what was held.
func (h *heldAnswer) commit() {
	if h.sent {
		return
	}
	h.sent = true
	w, done := h.p.scrubbed(h.w, h.resp)
	h.w, h.done = w, done
	dst := w.Header()
	copyHeader(dst, h.resp.Header)
	removeHopByHop(dst)
	dst.Del("Content-Length")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(h.buf)
	h.buf = nil
}

// relayReceiveAdvert answers a push's reference advertisement from the forge's, keeping only the refs the run may
// read and the refs under its own branch namespace. A line it does not know is refused (nothing unfiltered goes
// on): with a 502 when nothing was sent yet, otherwise by ending the answer without its closing flush.
func (p *Proxy) relayReceiveAdvert(w http.ResponseWriter, resp *http.Response, s *refScopeReq, orgRepo string) {
	h := &heldAnswer{p: p, w: w, resp: resp}
	defer func() {
		if h.done != nil {
			h.done()
		}
	}()
	if !filterReceiveAdvert(resp.Body, h.write, p.gitReadRefs[orgRepo], BranchNSPrefix(p.runID), s.noThin) {
		if h.sent {
			p.emitGitDecision(s.r, egress.Deny, ruleSourceGitRefScope)
		} else {
			p.refScopeBadAnswer(w, s)
		}
		return
	}
	h.commit()
	if h.done != nil { // the scrubbing writer's last bytes go out before anything is read on
		h.done()
		h.done = nil
	}
	finishAnswer(w, resp.Body) // the client's answer is whole; the rest is read on, bounded, so the transfer count sees a complete answer
}

// readAdvertHead copies the optional service line, its flush and the optional version line to out, and
// returns the first packet after them. false: the service line is not followed by a flush.
func readAdvertHead(src io.Reader, out func([]byte)) (payload []byte, ok bool, err error) {
	raw, payload, err := readPkt(src)
	if err == nil && payload != nil && string(payload) == advertServiceLine {
		out(raw)
		if raw, payload, err = readPkt(src); err != nil || payload != nil {
			return nil, false, nil
		}
		out(raw) // the flush after the service line
		raw, payload, err = readPkt(src)
	}
	if err == nil && payload != nil && string(payload) == "version 1\n" {
		out(raw)
		_, payload, err = readPkt(src)
	}
	return payload, true, err
}

// writeAdvertCapLine writes the ref line that carries the capabilities, with no-thin added when noThin is set.
// false: the line is too long for a packet.
func writeAdvertCapLine(out func([]byte), noThin bool, oid, name, caps string) bool {
	line := []byte(oid + " " + name + "\x00" + caps + "\n")
	if noThin {
		if l, ok := capLineWithNoThin(line); ok {
			out(l)
			return true
		}
	}
	if len(line)+4 > maxPktLine {
		return false
	}
	out(refScopePkt(line))
	return true
}

// filterReceiveAdvert copies a receive-pack advertisement to out, keeping a ref that is readable (refs) or under
// ownNS, its peeled line right after it, and dropping `.have` lines. The first kept line carries the forge's
// capabilities (with no-thin added when noThin is set); with no ref kept, a zero-object `capabilities^{}` line
// carries them. false: the answer has a line of a shape this does not know, or ends early.
func filterReceiveAdvert(src io.Reader, out func([]byte), refs []string, ownNS string, noThin bool) bool {
	payload, ok, err := readAdvertHead(src, out)
	if !ok {
		return false
	}
	capLine := func(oid, name, caps string) bool { return writeAdvertCapLine(out, noThin, oid, name, caps) }
	var (
		caps     string
		oidLen   int
		seen     bool   // a first line was read, and with it the capabilities
		empty    bool   // that first line was `capabilities^{}`: no other line may follow
		wroteRef bool   // a ref line, which carried the capabilities, went out
		prevKept string // the ref the previous line kept, so a peeled line may follow it
	)
	for ; err == nil; _, payload, err = readPkt(src) {
		if payload == nil { // the flush ends the list
			if !seen {
				return false
			}
			if !wroteRef && !capLine(strings.Repeat("0", oidLen), "capabilities^{}", caps) {
				return false
			}
			out([]byte("0000"))
			return true
		}
		if empty {
			return false
		}
		line := strings.TrimSuffix(string(payload), "\n")
		if !seen {
			var ok bool
			if line, caps, ok = strings.Cut(line, "\x00"); !ok {
				return false
			}
		} else if strings.Contains(line, "\x00") {
			return false
		}
		oid, name, ok := strings.Cut(line, " ")
		if !ok || !isOID(oid) || name == "" || strings.Contains(name, "\n") {
			return false
		}
		first := !seen
		seen = true
		if first {
			oidLen = len(oid)
		}
		keep := false
		switch {
		case name == "capabilities^{}":
			if !first {
				return false
			}
			empty = true
		case name == ".have":
			prevKept = ""
		case strings.HasPrefix(name, "refs/"):
			base, peeled := strings.CutSuffix(name, "^{}")
			if peeled {
				keep = prevKept == base
			} else {
				keep = types.GitHubReadRefAllowed(refs, name) || strings.HasPrefix(name, ownNS)
			}
			prevKept = ""
			if keep && !peeled {
				prevKept = name
			}
		default:
			return false
		}
		if !keep {
			continue
		}
		if wroteRef {
			out(refScopePkt([]byte(oid + " " + name + "\n")))
			continue
		}
		if !capLine(oid, name, caps) {
			return false
		}
		wroteRef = true
	}
	return false
}

// refScopeReread is the one re-read of a ref-scoped repository's readable refs, for a fetch that asked for an
// object the proxy has not yet seen as a tip (the cache is per process and empty after a restart). It runs after the
// token is minted and the upstream is vetted, and reports whether the fetch may go on; when it does not, the
// refusal is already answered. After the read every want must be a tip.
func (p *Proxy) refScopeReread(w http.ResponseWriter, r *http.Request, s *refScopeReq, orgRepo, target, token string) bool {
	if !s.reread {
		return true
	}
	refuse := func(e *refScopeRefusal) bool {
		p.emitGitDecision(r, egress.Deny, ruleSourceGitRefScope)
		p.denyAttributed(w, e.msg, e.status)
		return false
	}
	if !p.rereadRefTips(r, orgRepo, target, token) {
		return refuse(refusal(http.StatusBadGateway, "could not read %s's branches and tags to check this fetch", orgRepo))
	}
	for _, oid := range s.wants {
		if !p.refTips.has(orgRepo, oid) {
			return refuse(refScopeNonTip())
		}
	}
	return true
}

// rereadRefTips asks the forge for the refs the run may read (a protocol version 2 ls-refs for their prefixes) and
// records the tips that survive the ls-refs filter. It writes the allow row when the answer was read to its end.
func (p *Proxy) rereadRefTips(r *http.Request, orgRepo, target, token string) bool {
	var body bytes.Buffer
	body.Write(refScopePkt([]byte("command=ls-refs\n")))
	body.WriteString("0001")
	body.Write(refScopePkt([]byte("peel\n")))
	body.Write(refScopePkt([]byte("symrefs\n")))
	for _, prefix := range types.GitHubReadRefPrefixes(p.gitReadRefs[orgRepo]) {
		body.Write(refScopePkt([]byte("ref-prefix " + prefix + "\n")))
	}
	body.WriteString("0000")
	req, err := http.NewRequestWithContext(context.WithValue(r.Context(), vettedIPKey{}, target),
		http.MethodPost, "https://"+githubHost+"/"+orgRepo+".git/git-upload-pack", bytes.NewReader(body.Bytes()))
	if err != nil {
		return false
	}
	req.Header.Set("Git-Protocol", "version=2")
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	req.Header.Set("Accept", "application/x-git-upload-pack-result")
	req.Header.Set("Accept-Encoding", "identity")
	req.SetBasicAuth(gitBrokerUsername, token)
	req.Host = githubHost
	resp, err := p.roundTripUpstream(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if _, coded := nonIdentityEncoding(resp.Header); coded || resp.StatusCode != http.StatusOK {
		return false
	}
	if !p.filterLsRefs(io.Discard, io.LimitReader(resp.Body, maxRefScopeReread), orgRepo) {
		return false
	}
	p.emitDialledAllow(decisionLog(p.reqOf(r, githubHost, 443), egress.Allow, ruleSourceGitRefScopeRead), githubHost)
	return true
}

// refScopedAPIRefusal is the refusal sentence the GitHub CLI door gives a request that would read a ref-scoped
// repository's code another way, or "". Files, commits, pull request contents and Actions output are built from
// every branch, and dispatching or re-running a workflow can run any ref. A route that names no repository is
// refused too while the run has any ref-scoped one. Packages belong to an owner, not a repository, and one can be
// built from any branch, so they are refused for the whole run.
func (p *Proxy) refScopedAPIRefusal(v ghscope.Verdict) string {
	if len(p.gitReadRefs) == 0 {
		return ""
	}
	switch v.Capability {
	case ghscope.CapCodeRead, ghscope.CapActionsRead, ghscope.CapActionsExecute, ghscope.CapActionsAdmin:
		repo := strings.ToLower(v.Repo)
		if _, scoped := p.gitReadRefs[repo]; scoped || repo == "" {
			if repo == "" {
				repo = "a repository of this run"
			}
			return gitHubAPIRefusedPrefix + repo + " is ref-scoped for this run: its files, commits, pull request contents and " +
				"Actions are not available through the GitHub CLI. Read the branches and tags this run may read with git."
		}
	case ghscope.CapPackagesRead:
		return gitHubAPIRefusedPrefix + "a repository of this run is ref-scoped, so packages are not available through the GitHub CLI: " +
			"a package can be built from any branch. Read the branches and tags this run may read with git."
	}
	return ""
}
