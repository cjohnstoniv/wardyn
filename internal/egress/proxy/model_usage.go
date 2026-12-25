// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"cmp"
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/modelusage"
)

// ruleSourceLLMUsage marks the row carrying one metered model call's token counts.
const ruleSourceLLMUsage = "llm:usage"

// usageFieldBytes and usagePathBytes cut a usage row's strings, so the row has a fixed size bound
// however long the request target, and spoolUsageRecordBytes is that bound
// (TestUsageRecordFitsItsReservation).
const (
	usageFieldBytes       = 256
	usagePathBytes        = 512
	spoolUsageRecordBytes = 12 << 10
)

// usageTicketKey holds a metered request's second spool reservation, for its usage row.
type usageTicketKey struct{}

// reserveUsageRow reserves a metered request's usage row before the request is forwarded, beside the
// reservation its allow row spends: the allow row is sent before the answer, so without its own
// reservation the usage row could find the sink's last credit spent. No room refuses the request, as
// a request the sink has no room for is refused, so a forwarded call never loses its usage row.
func (p *Proxy) reserveUsageRow(ctx context.Context, r *http.Request, mitmHost string, mitmPort int) (uuid.UUID, error) {
	host, port, path, brokered := p.usageTargetAtAdmission(r, mitmHost, mitmPort)
	if _, _, kind := p.usagePlan(r, host, port, path, brokered); kind == usageNone {
		return uuid.Nil, nil
	}
	return p.sink.reserve(ctx, spoolUsageRecordBytes)
}

// usageTargetAtAdmission is the upstream host, port and full forwarded path of r, and whether it is a brokered
// call, computed before the forward as the forward will: the brokered route's (llmUpstream plus joinLLMPath, as
// handleLLMAnthropic and handleLLMOpenAI feed forwardInspectedLLM), or a terminated tunnel's own host and path
// (an Azure gate's admitted pin is brokered, as azure_gate.go matches it). Any other local route reads as the
// host-less target, which only a built-in parser can make eligible.
func (p *Proxy) usageTargetAtAdmission(r *http.Request, mitmHost string, mitmPort int) (host string, port int, upstreamPath string, brokered bool) {
	if r.URL == nil {
		return "", 0, "", false
	}
	if mitmHost != "" {
		return mitmHost, mitmPort, r.URL.Path, p.azure.match(mitmHost, r.Method, adoRawPath(r)) != nil
	}
	if r.URL.Host != "" { // an absolute-form request is the forward proxy's, never a local route
		return "", 0, r.URL.Path, false
	}
	for _, route := range [...]struct{ prefix, vendor string }{{llmAnthropicPrefix, anthropicHost}, {llmOpenAIPrefix, openaiHost}} {
		if strings.HasPrefix(r.URL.Path, route.prefix) {
			host, port, gwPrefix := p.llmUpstream(route.vendor)
			return host, port, "/" + joinLLMPath(gwPrefix, strings.TrimPrefix(r.URL.Path, route.prefix)), true
		}
	}
	return "", 0, r.URL.Path, false
}

// releaseUsageRow gives back a usage reservation its row did not spend (an answer that was not
// metered, or a request that ended before one).
func (p *Proxy) releaseUsageRow(id uuid.UUID) {
	if id != uuid.Nil {
		p.sink.release(id)
	}
}

// maxDecodedUsageBytes bounds how much a compressed answer is inflated for the meter. Past it the
// meter stops reading (the answer still relays whole) and the call is uncounted, body_oversize.
const maxDecodedUsageBytes = 256 << 20

// usageKind is what the meter does with one request: nothing, parse its answer, or record it unparsed.
type usageKind int

const (
	usageNone usageKind = iota
	usageParsed
	usageUnparsed
)

// usagePlan decides metering for a POST to upstream host:port at upstreamPath (the full path the proxy
// forwards), on a proxy that meters and a sink whose reader replays usage rows. brokered is true for the
// brokered route and an Azure gate's admitted calls. Admission and the answer both ask it, with the same
// inputs, so a call reserves a usage row exactly when it can emit one.
func (p *Proxy) usagePlan(r *http.Request, host string, port int, upstreamPath string, brokered bool) (modelusage.Shape, string, usageKind) {
	if p.meterOff || !p.sink.takesUsage() {
		return "", "", usageNone
	}
	return p.usageClass(r, host, port, upstreamPath, brokered)
}

// usageClass is how a POST to host:port at upstreamPath would be metered, whether or not this proxy
// meters: usagePlan's answer on a proxy that does. A request that is not a POST is usageNone.
func (p *Proxy) usageClass(r *http.Request, host string, port int, upstreamPath string, brokered bool) (modelusage.Shape, string, usageKind) {
	if r.Method != http.MethodPost || r.URL == nil {
		return "", "", usageNone
	}
	// A deployment route the provider declared (provider_deployments.go): metered in its shape with no
	// inference_paths entry, the same path and config the resolver admitted it on.
	if shape, model, ok := p.deploymentRouteUsage(r, host, port, upstreamPath); ok {
		return shape, model, usageParsed
	}
	// A route the provider declared on this host and port: its own shape, ahead of the built-in parsers and
	// the not-billed exclusions (inference_paths.go).
	if shape, ok := p.inferencePaths.match(p.originHost(host), port, upstreamPath); ok {
		return shape, "", usageParsed
	}
	if shape, pathModel, ok := modelusage.Classify(r.URL.EscapedPath()); ok {
		return shape, pathModel, usageParsed
	}
	// The classifier reads the escaped form of the path as forwarded: upstreamPath is decoded, so a literal ? or #
	// in a segment would otherwise read as the start of a query and cut the path short.
	if brokered && !modelusage.NotBilledPerCall((&url.URL{Path: upstreamPath}).EscapedPath()) {
		return "", "", usageUnparsed
	}
	return "", "", usageNone
}

// takesUsage reports whether the sink's reader replays usage rows. A runner's spool is replayed by
// wardyn-runnerd, which may predate them: its spool hash would refuse the row and stop replay. So the
// remote sink meters only while the connected runner's accept says it replays them, and a local spool
// never does: only a runner from before usage rows still has its proxy write the spool itself
// (preparedSpool). The control plane's own endpoint upgrades before proxies do.
func (s *decisionSink) takesUsage() bool {
	switch {
	case s == nil || s.local != nil:
		return false
	case s.remote != nil:
		return s.remote.usage.Load()
	}
	return true
}

// meteredSource is the rule source of a model call forwardInspectedLLM meters: the brokered route
// (hosted providers, gateways, local model servers), a terminated model host, and an Azure Foundry
// host's gated inference calls. Artifact hosts, Azure DevOps and the rest are never metered.
func meteredSource(ruleSource string) bool {
	return ruleSource == ruleSourceLLM || ruleSource == ruleSourceLLMMITM || ruleSource == ruleSourceAzure
}

// meterUsage wraps a 2xx answer to a metered call so one usage row is sent once it has been
// relayed (at EOF, or at Close for a cut stream). The bytes pass through unchanged; nothing about
// the request or the answer's headers changes. A brokered call whose path no parser reads sends its row
// at once, uncounted, with only its url.template. upstreamPath is the full path forwarded to host:port.
// gatewayCallID is the attempt's gateway id, if any.
func (p *Proxy) meterUsage(r *http.Request, host string, port int, upstreamPath string, brokered bool, resp *http.Response, gatewayCallID string) {
	shape, pathModel, kind := p.usagePlan(r, host, port, upstreamPath, brokered)
	answered := resp.StatusCode >= 200 && resp.StatusCode <= 299
	if kind == usageNone {
		// Metering stopped after the budget admitted this call (the sink no longer takes usage): its answer goes uncounted.
		if _, _, class := p.usageClass(r, host, port, upstreamPath, brokered); class != usageNone && answered {
			p.budget.charge("", modelusage.Usage{State: modelusage.StateUncounted, Reason: modelusage.ReasonMeterError})
		}
		return
	}
	if p.sink == nil || !answered || resp.Body == nil {
		return
	}
	// On a runner's sink a call meters only if its admission reserved the usage row: the runner's
	// answer can change on a reconnect while the call waits, and a row with no reservation could be
	// dropped. usagePlan above still turns metering off for a runner that stopped taking the rows.
	// Such a call was admitted by the budget and is never charged, so it ends the token budget.
	ticket, _ := r.Context().Value(usageTicketKey{}).(uuid.UUID)
	if (p.sink.local != nil || p.sink.remote != nil) && ticket == uuid.Nil {
		p.budget.charge("", modelusage.Usage{State: modelusage.StateUncounted, Reason: modelusage.ReasonMeterError})
		return
	}
	var req modelusage.Request
	if body, held := heldBodyOf(r.Context()); held {
		req = modelusage.ReadRequest(body) // only bytes the proxy already holds; never read again for this
	}
	row := func(vendor string, u modelusage.Usage, path string) {
		if !p.sink.takesUsage() { // the runner reconnected as one that cannot read the row
			return
		}
		dl := decisionLog(p.reqOf(r, host, port), egress.Allow, ruleSourceLLMUsage)
		dl.Request.AuditReservation = ticket
		dl.Request.Host = p.maskThenCut(dl.Request.Host, usageFieldBytes)
		dl.Request.Path = p.maskThenCut(cmp.Or(path, dl.Request.Path), usagePathBytes)
		dl.GatewayCallID = gatewayCallID
		dl.Usage = &egress.ModelUsage{
			CallID: uuid.New(), Vendor: vendor, Host: dl.Request.Host,
			Model: p.maskThenCut(u.Model, usageFieldBytes),
			Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Reasoning: u.Reasoning,
			State: string(u.State), Reason: string(u.Reason),
		}
		p.sink.emit(dl)
	}
	if kind == usageUnparsed {
		// The path the app called, as a url.template: never the raw path, which can carry an id or a key.
		row(usageRouteVendor(p.shapeOf(r, host)), modelusage.Usage{Model: req.Model, State: modelusage.StateUncounted, Reason: modelusage.ReasonUnknownShape},
			modelusage.URLTemplate(r.URL.EscapedPath()))
		return
	}
	parser := modelusage.NewParser(shape, modelusage.Options{
		Stream:       req.Stream || eventStream(resp.Header),
		IncludeUsage: req.IncludeUsage,
		RequestModel: p.maskThenCut(cmp.Or(deploymentModelOf(r), req.Model, pathModel), usageFieldBytes),
		Header:       resp.Header,
	})
	callOf(r.Context()).NoteModel(p.maskThenCut(cmp.Or(deploymentModelOf(r), req.Model, pathModel), usageFieldBytes), req.Stream)
	m := &usageMeter{body: resp.Body, parser: parser, feed: parser}
	m.emit = func(u modelusage.Usage) { p.budget.charge(usageVendor(shape), u); row(usageVendor(shape), u, "") }
	m.decodeFrom(resp.Header)
	resp.Body = m
}

// sentSignal notes that the transport wrote a whole request to the upstream. It is set per attempt by the
// transport's own trace, so a request the transport sent again on a new connection counts once it was written
// in full, and a request held, declined, or never dialled counts never.
type sentSignal struct{ wrote atomic.Bool }

type sentSignalKey struct{}

// markSent returns out carrying a signal that withSentTrace later turns into a trace on the send itself, and
// the signal. Use the returned request for the send.
func markSent(out *http.Request) (*http.Request, *sentSignal) {
	s := &sentSignal{}
	return out.WithContext(context.WithValue(out.Context(), sentSignalKey{}, s)), s
}

// withSentTrace is req with a trace that sets its signal when an attempt has written the request in full, and
// clears it as each new attempt begins: net/http reports a write before it flushes, so an attempt that fails at
// the flush has already set it. A request net/http may send again after a full write (an idempotent method, or
// one with an idempotency key) keeps what an earlier attempt set. It is applied at the send, after any hold or
// reserve: a trace on the request's context from the start would also fire for the control-plane calls those
// make on that context.
func withSentTrace(req *http.Request) *http.Request {
	s, _ := req.Context().Value(sentSignalKey{}).(*sentSignal)
	if s == nil {
		return req
	}
	again := resentAfterWrite(req)
	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
			if !again {
				s.wrote.Store(false)
			}
		},
		// Two edges are accepted. An HTTP/1 transport reports the write before its final flush, so a failed final
		// flush is still charged: an over-charge, which fails closed. An HTTP/2 client that cancels in the instant
		// between the last frame and this callback is not charged.
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				s.wrote.Store(true)
			}
		},
	}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
}

// resentAfterWrite reports whether net/http may send req again after writing all of it: its replay rule for
// an idempotent method or an idempotency key.
func resentAfterWrite(req *http.Request) bool {
	switch req.Method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	}
	_, key := req.Header["Idempotency-Key"]
	_, xkey := req.Header["X-Idempotency-Key"]
	return key || xkey
}

// forgetSent clears req's signal. A request the peer answered with HTTP/2 frames was written as HTTP/1 to a
// server that cannot run it, so only the HTTP/2 resend's own write counts.
func forgetSent(req *http.Request) {
	if s, _ := req.Context().Value(sentSignalKey{}).(*sentSignal); s != nil {
		s.wrote.Store(false)
	}
}

// chargeUnanswered ends the token budget for an admitted model call whose request was written in full to the
// upstream on some attempt and that got no answer to meter (the client gave up before the headers, the
// connection was reset, or the upstream failed after the write): the provider may have run it, and nothing
// charged what it used. A call that never left (declined, abandoned, refused, or a dial that failed) charges nothing.
func (p *Proxy) chargeUnanswered(r *http.Request, host string, port int, upstreamPath string, brokered bool, sent *sentSignal) {
	if p.budget == nil || sent == nil || !sent.wrote.Load() {
		return
	}
	if _, _, class := p.usageClass(r, host, port, upstreamPath, brokered); class != usageNone {
		p.budget.charge("", modelusage.Usage{State: modelusage.StateUncounted, Reason: modelusage.ReasonMeterError})
	}
}

// usageRouteVendor is the provider a brokered route's answer comes from, for a call the meter cannot read
// (the OpenTelemetry gen_ai.provider.name): the route's own, or other.
func usageRouteVendor(s errShape) string {
	switch s {
	case shapeAnthropic:
		return "anthropic"
	case shapeOpenAI:
		return "openai"
	case shapeAWS:
		return "bedrock"
	}
	return "other"
}

// usageMeter tees an answer into its parser. A compressed answer is inflated on a goroutine fed
// through a pipe; the relay's bytes are never changed or held past the Write that copies them.
type usageMeter struct {
	body    io.ReadCloser
	parser  modelusage.Parser
	feed    io.Writer // the parser, the inflater's pipe, or nil once metering stopped
	pw      *io.PipeWriter
	done    chan struct{}
	ended   atomic.Bool // the answer reached EOF
	cutting atomic.Bool // closed before EOF: the parser reports the cut, not the inflater
	over    atomic.Bool // the inflated answer passed maxDecodedUsageBytes
	once    sync.Once
	emit    func(modelusage.Usage)
}

func (m *usageMeter) Read(b []byte) (int, error) {
	n, err := m.body.Read(b)
	if n > 0 && m.feed != nil {
		m.write(b[:n])
	}
	if err == io.EOF {
		m.ended.Store(true)
		m.finish()
	}
	return n, err
}

func (m *usageMeter) Close() error {
	err := m.body.Close()
	m.finish()
	return err
}

// write feeds one chunk; a panic or a failed inflater stops metering, never the relay.
func (m *usageMeter) write(b []byte) {
	defer func() {
		if recover() != nil {
			m.feed = nil
		}
	}()
	if _, err := m.feed.Write(b); err != nil {
		m.feed = nil
	}
}

// decodeFrom sets up the inflater for the answer's Content-Encoding. A coding it cannot inflate
// (br, zstd, a stack of codings) makes the call uncounted, undecodable.
func (m *usageMeter) decodeFrom(h http.Header) {
	coding := strings.ToLower(strings.TrimSpace(strings.Join(h.Values("Content-Encoding"), ",")))
	var open func(io.Reader) (io.Reader, error)
	switch coding {
	case "", "identity":
		return
	case "gzip", "x-gzip":
		open = func(r io.Reader) (io.Reader, error) { return gzip.NewReader(r) }
	case "deflate":
		open = func(r io.Reader) (io.Reader, error) { return zlib.NewReader(r) }
	default:
		m.parser.Undecodable()
		m.feed = nil
		return
	}
	pr, pw := io.Pipe()
	m.pw, m.feed, m.done = pw, pw, make(chan struct{})
	go func() {
		defer close(m.done)
		var err error
		defer func() {
			if recover() != nil {
				err = errors.New("inflater fault")
				m.parser.Undecodable()
			}
			_ = pr.CloseWithError(errors.Join(err, io.ErrClosedPipe)) // a later Write fails at once
		}()
		var dec io.Reader
		if dec, err = open(pr); err == nil {
			var n int64
			n, err = io.Copy(m.parser, io.LimitReader(dec, maxDecodedUsageBytes+1))
			if n > maxDecodedUsageBytes {
				m.over.Store(true)
				return
			}
		}
		if err != nil && !m.cutting.Load() {
			m.parser.Undecodable()
		}
	}()
}

// finish sends the one usage row: at EOF, or at the first Close.
func (m *usageMeter) finish() {
	m.once.Do(func() {
		if m.pw != nil {
			if !m.ended.Load() {
				m.cutting.Store(true)
			}
			_ = m.pw.Close()
			<-m.done
		}
		m.feed = nil
		u := m.parser.Result()
		if m.over.Load() {
			u = modelusage.Usage{Model: u.Model, State: modelusage.StateUncounted, Reason: modelusage.ReasonBodyOversize}
		}
		m.emit(u)
	})
}

// eventStream reports an SSE answer.
func eventStream(h http.Header) bool {
	mt, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	return err == nil && mt == "text/event-stream"
}

// usageVendor is the dialect a shape's answer is in.
func usageVendor(s modelusage.Shape) string {
	switch s {
	case modelusage.ShapeAnthropicMessages:
		return "anthropic"
	case modelusage.ShapeOpenAIChat, modelusage.ShapeOpenAIResponses:
		return "openai"
	case modelusage.ShapeOllama:
		return "ollama"
	}
	return "bedrock"
}

// maskThenCut is cutUsageField with the held secrets masked before the cut: a value the cut would split no longer
// matches whole when the record is masked as it is sent.
func (p *Proxy) maskThenCut(s string, n int) string {
	if len(s) > n {
		s = string(procRegistry.Masker(p.maskKey).Mask([]byte(s)))
	}
	return cutUsageField(s, n)
}

// cutUsageField cuts s to at most n bytes on a rune boundary. A byte that is not valid UTF-8 becomes
// U+FFFD (the form the row's JSON would carry), so one stray byte never shortens the field.
func cutUsageField(s string, n int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
