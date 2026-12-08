// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
)

// gitTransferTicketKey holds the reservation a brokered git request makes, at admission, for the row that
// carries its byte counts (admitSpoolHTTP). The request's allow row is written before the answer moves, so it
// spends the request's own reservation and cannot hold the counts.
type gitTransferTicketKey struct{}

// spoolGitTransferFieldBytes is what a git transfer row holds beyond a plain decision record: its three fields
// (two counts and an ending), at their widest.
const spoolGitTransferFieldBytes = 256

// spoolGitTransferHostBytes is the longest host name a git transfer row names: the forge's, a DNS name.
const spoolGitTransferHostBytes = 253

// gitTransferRecordBytes is the room a git transfer row may take on a runner's spool. The row carries the request's
// path, so it is sized as spoolReservationBytes sizes a request with no findings (the target escaped twice over plus
// the envelope), plus its fields, and never more than the largest wire record. It is not a fixed few KiB: a repository
// path can be long. The row names the forge's host, not the request's own Host header, so a host name's longest
// length stands in for it.
func gitTransferRecordBytes(r *http.Request) int64 {
	return min(int64(2*6*(len(r.URL.String())+spoolGitTransferHostBytes+len(r.Method))+spoolRecordEnvelope+spoolGitTransferFieldBytes),
		runnerspool.MaxRecordBytes)
}

// reservesGitTransfer says whether r's admission also reserves room for its git transfer row: r is an origin-form
// request to one of the two brokered git routes, and the sink's reader keeps version 4 (takesV4). Another sink writes
// no such row, so it holds no room for one.
func (p *Proxy) reservesGitTransfer(r *http.Request, mitmHost string) bool {
	if mitmHost != "" || r.URL == nil || r.URL.Host != "" || !p.sink.takesV4() {
		return false
	}
	return strings.HasPrefix(r.URL.Path, routeGitBroker) || strings.HasPrefix(r.URL.Path, routePATBroker)
}

// releaseGitTransfer gives back a git transfer reservation its row did not spend.
func (p *Proxy) releaseGitTransfer(id uuid.UUID) {
	if id != uuid.Nil {
		p.sink.release(id)
	}
}

// gitTransfer counts the bytes of one brokered git request: the request-body bytes the proxy sent the forge
// (every attempt of the request, so a retried send counts twice) and the answer-body bytes it read back. It
// reads and counts; nothing about the bytes changes.
type gitTransfer struct {
	host     string
	out, in  atomic.Int64
	answered atomic.Bool // an answer was wrapped: the forge answered this request
	eof      atomic.Bool // the latest answer was read to its end
}

func newGitTransfer(host string) *gitTransfer { return &gitTransfer{host: host} }

// countedBody counts the bytes read through it into n.
type countedBody struct {
	io.ReadCloser
	n   *atomic.Int64
	eof *atomic.Bool // set at the end of the stream; nil for a request body
}

func (c *countedBody) Read(b []byte) (int, error) {
	n, err := c.ReadCloser.Read(b)
	c.n.Add(int64(n))
	if err == io.EOF && c.eof != nil {
		c.eof.Store(true)
	}
	return n, err
}

// answerWhole marks a counted answer as read to its end: a ref-scoped answer's filter read its closing flush, so the
// client has the whole answer whether or not the forge then ends its stream. Bytes read on after it still count.
func answerWhole(body io.Reader) {
	if c, ok := body.(*countedBody); ok && c.eof != nil {
		c.eof.Store(true)
	}
}

// sends counts the request body req sends upstream, and the copy of it GetBody hands out for a resend. A request
// with no body is left as it is.
func (t *gitTransfer) sends(req *http.Request) {
	t.eof.Store(false) // a new send has no answer read to its end yet, so a failed resend does not read as complete
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = &countedBody{ReadCloser: req.Body, n: &t.out}
	}
	if get := req.GetBody; get != nil {
		req.GetBody = func() (io.ReadCloser, error) {
			b, err := get()
			if err != nil || b == nil || b == http.NoBody {
				return b, err
			}
			return &countedBody{ReadCloser: b, n: &t.out}, nil
		}
	}
}

// answer counts the bytes the proxy reads from resp's body. A later answer to the same request (a retried send)
// takes over the ending; the bytes of both count.
func (t *gitTransfer) answer(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	t.answered.Store(true)
	t.eof.Store(false)
	resp.Body = &countedBody{ReadCloser: resp.Body, n: &t.in, eof: &t.eof}
}

// endGitTransfer writes the row that closes a brokered git request: its byte counts, once the answer's relay has
// ended. It writes nothing for a request the forge never answered, and nothing on a runner's sink the request's
// admission reserved no room on. allowSrc is the rule source of the request's own allow row.
func (p *Proxy) endGitTransfer(r *http.Request, t *gitTransfer, allowSrc string) {
	if p.sink == nil || !t.answered.Load() {
		return
	}
	ticket, _ := r.Context().Value(gitTransferTicketKey{}).(uuid.UUID)
	if (p.sink.local != nil || p.sink.remote != nil) && ticket == uuid.Nil {
		return
	}
	ending := egress.GitTransferCut
	if t.eof.Load() {
		ending = egress.GitTransferComplete
	}
	dl := decisionLog(p.reqOf(r, t.host, 443), egress.Allow, allowSrc)
	dl.Request.AuditReservation = ticket
	dl.GitTransfer = &egress.GitTransfer{BytesOut: t.out.Load(), BytesIn: t.in.Load(), Ending: ending}
	p.sink.emit(dl)
}
