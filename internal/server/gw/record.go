package gw

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/avislash/crucible/internal/event"
)

// Side-copy limits. The forwarding path never waits for the side copy: the
// request copy is written into a bounded buffer, and response chunks are handed
// to the parser over a bounded, non-blocking channel. Past either limit the
// side copy stops and the call's record is marked incomplete; the client still
// receives every byte.
const (
	// maxSideBytes caps the request copy and the non-streaming response copy.
	maxSideBytes = 32 << 20
	// responseChunkQueue bounds the number of response chunks buffered for the
	// incremental parser. If the parser falls behind, the tee stops copying.
	responseChunkQueue = 64
	// quotaShortMessageMax is the longest single user message, in characters,
	// that still counts as a quota probe. The heuristic comes from one capture.
	quotaShortMessageMax = 256
	// minRateWindow is the shortest first-to-last-delta window for which a
	// tokens-per-second figure is meaningful.
	minRateWindow = 50 * time.Millisecond
)

// Incomplete-call reason codes stored in model_calls.incomplete_reason and
// logged on the gateway log. They are short, fixed labels; no content or
// headers ever go with them.
const (
	reasonUpstreamError      = "upstream_error"
	reasonClientAbort        = "client_abort"
	reasonStreamTruncated    = "stream_truncated"
	reasonQueueFull          = "queue_full"
	reasonStoreError         = "store_error"
	reasonNonMessageReply    = "non_message_reply"
	reasonEncodingNotDecoded = "encoding_not_decoded"
	reasonParserPanic        = "parser_panic"
	reasonRequestIncomplete  = "request_incomplete"
)

// eventReason maps a canonical incomplete reason code to the reason string
// carried in model.response event data, keeping the existing event contract.
func eventReason(code string) string {
	switch code {
	case reasonUpstreamError:
		return "upstream-error"
	case reasonClientAbort:
		return "client-cancelled"
	case reasonStreamTruncated:
		return "stream-ended"
	case reasonNonMessageReply:
		return "non-message-reply"
	case reasonEncodingNotDecoded:
		return "encoding-not-decoded"
	case reasonParserPanic:
		return "parser-panic"
	case reasonQueueFull:
		return "queue-full"
	case reasonStoreError:
		return "store-error"
	case reasonRequestIncomplete:
		return "request-incomplete"
	default:
		return strings.ReplaceAll(code, "_", "-")
	}
}

// Sink receives events recorded from model calls. Send may block: it is called
// from the side parser goroutines, never from the forwarding path.
type Sink interface {
	Send(event.Event)
}

// recorder is the side copy for one model call. It is attached to the request
// context so the ReverseProxy's ModifyResponse can find it.
type recorder struct {
	sink      Sink
	payloads  PayloadSink
	log       io.Writer
	ctx       context.Context
	start     time.Time
	requestID string

	// Request copy. The tee appends under reqMu; finishRequest parses the
	// buffer once the body is complete (or forwarding has ended).
	reqMu        sync.Mutex
	reqBuf       bytes.Buffer
	reqBytes     int64
	reqTruncated bool
	reqOnce      sync.Once
	reqParsed    chan struct{}

	// session fields are written by finishRequest before reqParsed is closed,
	// so readers that wait on reqParsed see a consistent value.
	session         string
	claudeSessionID string
	unlinked        bool

	// anthropicBeta is the request's anthropic-beta header value, used to
	// detect the 1M-context opt-in. It is set before forwarding starts.
	anthropicBeta string
	// machine is the authenticated machine attributed to this call's events.
	// It defaults to "hub" for recorders created without a token check.
	machine string

	// payload fields are also written by finishRequest before reqParsed is
	// closed. reqBody is only kept when payload storage is enabled.
	reqBody       []byte
	class         string
	model         string
	modelFamily   string
	contextWindow int

	// Response copy.
	respMu          sync.Mutex
	chunks          chan []byte
	respStarted     bool
	respClosed      bool
	status          int
	contentType     string
	contentEncoding string
	streaming       bool
	respBytes       int64
	readErr         error
	respOnce        sync.Once

	sideGaveUp         atomic.Bool
	encodingNotDecoded atomic.Bool
	clientCancelled    atomic.Bool
	clientDisconnected atomic.Bool
	handlerDone        atomic.Bool
	gatewayFailed      atomic.Bool
	sidePanicked       atomic.Bool
	responseEmitted    atomic.Bool

	// parseHook is a test seam: a panic here exercises the side-goroutine
	// recover.
	parseHook func()
}

type recorderContextKey struct{}

func withRecorder(ctx context.Context, rec *recorder) context.Context {
	return context.WithValue(ctx, recorderContextKey{}, rec)
}

func recorderFromContext(ctx context.Context) *recorder {
	rec, _ := ctx.Value(recorderContextKey{}).(*recorder)
	return rec
}

// newRecorder starts a side copy for one call. headerSession is the value of
// X-Claude-Code-Session-Id, used when it is a valid session id.
func newRecorder(ctx context.Context, sink Sink, payloads PayloadSink, log io.Writer, start time.Time, headerSession string) *recorder {
	if log == nil {
		log = io.Discard
	}
	r := &recorder{
		sink:      sink,
		payloads:  payloads,
		log:       log,
		ctx:       ctx,
		start:     start,
		machine:   "hub",
		requestID: "req_" + ulid.Make().String(),
		reqParsed: make(chan struct{}),
	}
	if id := strings.TrimSpace(headerSession); event.ValidClaudeSessionID(id) {
		r.claudeSessionID = id
		r.session = event.ClaudeSession(id)
	}
	return r
}

// requestTee copies the request body into the recorder's bounded buffer while
// returning every byte unchanged to the transport.
type requestTee struct {
	io.ReadCloser
	rec *recorder
}

func (t *requestTee) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if n > 0 {
		t.rec.addRequest(p[:n])
	}
	if err == io.EOF {
		t.rec.requestComplete()
	}
	return n, err
}

func (r *recorder) addRequest(p []byte) {
	r.reqMu.Lock()
	defer r.reqMu.Unlock()
	r.reqBytes += int64(len(p))
	if r.reqTruncated {
		return
	}
	remaining := maxSideBytes - r.reqBuf.Len()
	if len(p) <= remaining {
		_, _ = r.reqBuf.Write(p)
		return
	}
	if remaining > 0 {
		_, _ = r.reqBuf.Write(p[:remaining])
	}
	r.reqTruncated = true
}

func (r *recorder) requestComplete() {
	r.reqOnce.Do(func() {
		r.goSide("request", r.finishRequest)
	})
}

// goSide runs one side-copy goroutine with a recover. A parser panic must not
// take down the gateway: it is logged as one fixed line (never request
// content) and the call is marked incomplete.
func (r *recorder) goSide(what string, fn func()) {
	go func() {
		defer r.recoverSide(what)
		fn()
	}()
}

func (r *recorder) recoverSide(what string) {
	if rec := recover(); rec != nil {
		r.sidePanicked.Store(true)
		_, _ = fmt.Fprintf(r.log, "gw: side %s goroutine panicked; model call marked incomplete\n", what)
		r.emitPanickedResponse()
	}
}

// emitPanickedResponse records an incomplete response when a side goroutine
// died before emitting one. It is best effort and never propagates a panic.
func (r *recorder) emitPanickedResponse() {
	defer func() { _ = recover() }()
	r.respMu.Lock()
	status := r.status
	r.respMu.Unlock()
	r.emitResponse(map[string]any{
		"request_id":                r.requestID,
		"status":                    status,
		"safeguard_results_present": false,
		"duration_ms":               time.Since(r.start).Milliseconds(),
		"incomplete":                true,
		"reason":                    eventReason(reasonParserPanic),
	}, nil, reasonParserPanic)
}

// finish ends the side copy for the call. It is called after forwarding ends,
// whether normally, by client cancel or by an upstream failure. It never waits
// for the parser, so a stuck sink cannot hold the handler open.
func (r *recorder) finish() {
	// The side parser may emit after ServeHTTP returns and net/http cancels the
	// request context then, so capture a client disconnect while the handler is
	// still running instead of reading ctx.Err() from the parser goroutine.
	if r.ctx.Err() != nil {
		r.clientDisconnected.Store(true)
	}
	r.handlerDone.Store(true)
	r.reqOnce.Do(func() {
		r.reqMu.Lock()
		// The body was not read to the end: what we have is a prefix.
		r.reqTruncated = true
		r.reqMu.Unlock()
		r.goSide("request", r.finishRequest)
	})

	r.respOnce.Do(func() {
		r.respMu.Lock()
		if r.chunks == nil {
			r.respMu.Unlock()
			// Emit in the background: a stuck sink must not hold the handler.
			r.goSide("missing-response", r.emitMissingResponse)
			return
		}
		if !r.respClosed {
			r.respClosed = true
			close(r.chunks)
		}
		r.respMu.Unlock()
	})
}

// emitMissingResponse records a response that never started: an upstream
// failure (the proxy answered 502) or a client cancel before headers.
func (r *recorder) emitMissingResponse() {
	data := map[string]any{
		"request_id":                r.requestID,
		"safeguard_results_present": false,
		"duration_ms":               time.Since(r.start).Milliseconds(),
	}
	var code string
	switch {
	case r.clientGone():
		// The client went away before a response started; a resulting proxy
		// error is a consequence, not the cause.
		data["status"] = 0
		data["incomplete"] = true
		data["reason"] = eventReason(reasonClientAbort)
		code = reasonClientAbort
	case r.gatewayFailed.Load():
		data["status"] = 502
		data["incomplete"] = true
		data["reason"] = eventReason(reasonUpstreamError)
		code = reasonUpstreamError
	default:
		return
	}
	r.emitResponse(data, nil, code)
}

func (r *recorder) markClientCancelled() { r.clientCancelled.Store(true) }
func (r *recorder) markGatewayFailed()   { r.gatewayFailed.Store(true) }

// clientGone reports whether the client cancelled or disconnected while the
// handler was still running.
func (r *recorder) clientGone() bool {
	if r.clientCancelled.Load() || r.clientDisconnected.Load() {
		return true
	}
	// Before finish() snapshots the handler state, the inbound context is
	// still live; after it, net/http cancels the context when ServeHTTP
	// returns, so only the snapshot recorded by finish() is trustworthy.
	return !r.handlerDone.Load() && r.ctx.Err() != nil
}

// responseTee copies the upstream response body into the parser's bounded
// channel while returning every byte unchanged to the client.
type responseTee struct {
	io.ReadCloser
	rec *recorder
}

func (t *responseTee) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if n > 0 {
		t.rec.addResponse(p[:n])
	}
	if err != nil && err != io.EOF {
		t.rec.setReadError(err)
	}
	return n, err
}

func (r *recorder) addResponse(p []byte) {
	if r.sideGaveUp.Load() {
		return
	}
	r.respMu.Lock()
	total := r.respBytes + int64(len(p))
	if total > maxSideBytes {
		r.respMu.Unlock()
		r.sideGaveUp.Store(true)
		return
	}
	r.respBytes = total
	ch := r.chunks
	r.respMu.Unlock()
	if ch == nil {
		return
	}
	chunk := append([]byte(nil), p...)
	select {
	case ch <- chunk:
	default:
		r.sideGaveUp.Store(true)
	}
}

func (r *recorder) setReadError(err error) {
	r.respMu.Lock()
	if r.readErr == nil {
		r.readErr = err
	}
	r.respMu.Unlock()
}

// startResponse prepares the response parser. It is called from
// ReverseProxy.ModifyResponse, before any body byte is copied.
func (r *recorder) startResponse(resp *http.Response) {
	r.respMu.Lock()
	if r.respStarted {
		r.respMu.Unlock()
		return
	}
	r.respStarted = true
	r.status = resp.StatusCode
	r.contentType = resp.Header.Get("Content-Type")
	r.contentEncoding = strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	r.streaming = strings.HasPrefix(r.contentType, "text/event-stream")
	r.chunks = make(chan []byte, responseChunkQueue)
	r.respMu.Unlock()
	r.goSide("response", r.parseResponse)
}

// parseResponse decodes the side copy (never the client's bytes) and turns it
// into events. Compressed bodies are decompressed only here; br and zstd have
// no standard-library decoder, so they are recorded as not decoded.
func (r *recorder) parseResponse() {
	r.respMu.Lock()
	streaming := r.streaming
	encoding := r.contentEncoding
	status := r.status
	r.respMu.Unlock()

	if r.parseHook != nil {
		r.parseHook()
	}

	if encoding != "" && encoding != "identity" && encoding != "gzip" && encoding != "deflate" {
		r.encodingNotDecoded.Store(true)
		for range r.chunks {
		}
		r.emitEncodingNotDecoded(status)
		return
	}

	if encoding == "gzip" || encoding == "deflate" {
		r.parseEncoded(encoding, streaming, status)
		return
	}

	if streaming {
		p := newSSEParser(r)
		for chunk := range r.chunks {
			p.feed(chunk)
		}
		p.finish()
		return
	}

	var buf bytes.Buffer
	truncated := false
	for chunk := range r.chunks {
		if buf.Len()+len(chunk) > maxSideBytes {
			truncated = true
			break
		}
		_, _ = buf.Write(chunk)
	}
	if truncated {
		r.sideGaveUp.Store(true)
	}
	r.emitBuffered(status, buf.Bytes())
}

func (r *recorder) parseEncoded(encoding string, streaming bool, status int) {
	pr, pw := io.Pipe()
	done := make(chan struct{})
	r.goSide("decode", func() {
		defer close(done)
		var (
			dec io.Reader
			err error
		)
		switch encoding {
		case "gzip":
			dec, err = gzip.NewReader(pr)
		case "deflate":
			dec, err = newDeflateReader(pr)
		}
		if err != nil {
			r.encodingNotDecoded.Store(true)
			_, _ = io.Copy(io.Discard, pr)
			r.emitEncodingNotDecoded(status)
			return
		}
		if streaming {
			p := newSSEParser(r)
			buf := make([]byte, 32*1024)
			for {
				n, readErr := dec.Read(buf)
				if n > 0 {
					p.feed(buf[:n])
				}
				if readErr == io.EOF {
					break
				}
				if readErr != nil {
					r.setReadError(readErr)
					break
				}
			}
			p.finish()
			return
		}
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, io.LimitReader(dec, maxSideBytes+1)); err != nil {
			r.setReadError(err)
		}
		if buf.Len() > maxSideBytes {
			r.sideGaveUp.Store(true)
		}
		r.emitBuffered(status, buf.Bytes())
	})
	for chunk := range r.chunks {
		if _, err := pw.Write(chunk); err != nil {
			break
		}
	}
	_ = pw.Close()
	<-done
}

// newDeflateReader accepts both the zlib-wrapped and raw DEFLATE forms that
// HTTP "deflate" is used for in practice.
func newDeflateReader(r io.Reader) (io.Reader, error) {
	br := bufio.NewReader(r)
	header, err := br.Peek(2)
	if err == nil && len(header) == 2 && header[0]&0x0f == 8 &&
		(uint16(header[0])<<8|uint16(header[1]))%31 == 0 {
		return zlib.NewReader(br)
	}
	return flate.NewReader(br), nil
}

func (r *recorder) emitEncodingNotDecoded(status int) {
	r.emitResponse(map[string]any{
		"request_id":                r.requestID,
		"status":                    status,
		"safeguard_results_present": false,
		"duration_ms":               time.Since(r.start).Milliseconds(),
		"encoding_not_decoded":      true,
		"incomplete":                true,
		"reason":                    eventReason(reasonEncodingNotDecoded),
	}, nil, reasonEncodingNotDecoded)
}

// emitBuffered records a non-streaming response. A successful message body is
// parsed whole; an error or non-message reply is recorded without a response
// block and stored with the matching incomplete reason.
func (r *recorder) emitBuffered(status int, body []byte) {
	data := map[string]any{
		"request_id":                r.requestID,
		"status":                    status,
		"safeguard_results_present": false,
		"duration_ms":               time.Since(r.start).Milliseconds(),
	}

	r.respMu.Lock()
	readErr := r.readErr
	r.respMu.Unlock()

	code := ""
	switch {
	case r.sidePanicked.Load():
		code = reasonParserPanic
	case r.encodingNotDecoded.Load():
		code = reasonEncodingNotDecoded
	case r.sideGaveUp.Load():
		code = reasonStreamTruncated
	case r.clientGone():
		code = reasonClientAbort
	case r.gatewayFailed.Load():
		code = reasonUpstreamError
	case readErr != nil:
		code = reasonUpstreamError
	}

	var response []byte
	if status >= 200 && status < 300 {
		if len(body) == 0 {
			if code == "" {
				code = reasonNonMessageReply
			}
		} else if parseNonStreamingMessage(body, data) {
			if code == "" {
				response = body
			}
		} else if code == "" {
			code = reasonNonMessageReply
		}
	} else if code == "" {
		// A 4xx/5xx reply is a complete error reply, but it is not a model
		// message, so there is no response block to store.
		code = reasonUpstreamError
	}

	// An expected error-status reply is a complete outcome for the event; it is
	// only the stored call that is incomplete because it has no message payload.
	eventIncomplete := code != ""
	if status >= 400 && code == reasonUpstreamError {
		eventIncomplete = false
	}
	if code != "" && eventIncomplete {
		data["incomplete"] = true
		data["reason"] = eventReason(code)
	}
	r.emitResponse(data, response, code)
}

// parseNonStreamingMessage checks whether body is a model message reply. A
// reply that is not a JSON object, or whose type is set to something other
// than "message", is not one. Message-shaped objects without a type are
// accepted for compatibility. Metadata is added to data.
func parseNonStreamingMessage(body []byte, data map[string]any) bool {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return false
	}
	if typRaw, ok := raw["type"]; ok {
		var typ string
		if json.Unmarshal(typRaw, &typ) != nil || typ != "message" {
			return false
		}
	} else if raw["usage"] == nil && raw["stop_reason"] == nil && raw["content"] == nil && raw["role"] == nil {
		return false
	}
	var msg struct {
		StopReason       string          `json:"stop_reason"`
		Usage            map[string]any  `json:"usage"`
		SafeguardResults json.RawMessage `json:"safeguard_results"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		return false
	}
	if msg.StopReason != "" {
		data["stop_reason"] = msg.StopReason
	}
	if msg.Usage != nil {
		addUsageData(data, msg.Usage)
	}
	if len(msg.SafeguardResults) > 0 &&
		!bytes.Equal(bytes.TrimSpace(msg.SafeguardResults), []byte("null")) {
		data["safeguard_results_present"] = true
	}
	return true
}

// incompleteReason explains why a record is incomplete. Client cancellation is
// checked before upstream errors because a cancelled context often surfaces as
// a read error.
func (r *recorder) incompleteReason(stopped, streaming bool) string {
	r.respMu.Lock()
	readErr := r.readErr
	r.respMu.Unlock()
	switch {
	case r.sidePanicked.Load():
		return "parser-panic"
	case r.encodingNotDecoded.Load():
		return "encoding-not-decoded"
	case r.sideGaveUp.Load():
		return "side-reader"
	case streaming && !stopped && (r.clientCancelled.Load() || r.ctx.Err() != nil):
		return "client-cancelled"
	case r.gatewayFailed.Load():
		return "upstream-error"
	case readErr != nil:
		return "upstream-error"
	case streaming && !stopped:
		return "stream-ended"
	}
	return ""
}

func (r *recorder) emitToolIntent(index int, name, toolUseID string) {
	// Wait for the request record so model.request is always first.
	<-r.reqParsed
	data := map[string]any{
		"request_id":  r.requestID,
		"tool":        name,
		"tool_use_id": toolUseID,
		"index":       index,
	}
	addSessionData(data, r.claudeSessionID, r.unlinked)
	ev := r.event(event.KindToolIntent, "tool", data)
	if ev.Validate() == nil {
		r.sendEvent(ev)
	}
}

// emitResponse records the metadata event and, when payload storage is
// enabled, hands the raw response body to the payload sink. response is nil
// when no usable response body was assembled. code is the canonical incomplete
// reason, or "" when the call is complete.
func (r *recorder) emitResponse(data map[string]any, response []byte, code string) {
	if !r.responseEmitted.CompareAndSwap(false, true) {
		return
	}
	<-r.reqParsed
	if incomplete, _ := data["incomplete"].(bool); incomplete && code == "" {
		code = reasonRequestIncomplete
	}
	window := r.contextWindow
	if tokens, ok := usageInt(data, "context_tokens"); ok {
		w, ok := contextWindowForTokens(r.model, r.anthropicBeta, tokens)
		if ok {
			window = w
		} else {
			window = 0
		}
	}
	addModelData(data, r.model, r.modelFamily, r.class, window)
	addSessionData(data, r.claudeSessionID, r.unlinked)
	if code != "" {
		_, _ = fmt.Fprintf(r.log, "gw: incomplete call request_id=%s reason=%s\n", r.requestID, code)
	}
	ev := r.event(event.KindModelResponse, "model", data)
	if ev.Validate() == nil {
		r.sendEvent(ev)
	}

	if r.payloads == nil {
		return
	}
	r.payloads.Record(CallPayload{
		RequestID:        r.requestID,
		Session:          r.session,
		ClaudeSessionID:  r.claudeSessionID,
		Class:            r.class,
		CreatedAt:        r.start,
		RequestBody:      r.reqBody,
		ResponseBody:     response,
		Incomplete:       code != "",
		IncompleteReason: code,
		logged:           code != "",
	})
}

// addModelData adds the model metadata both model events carry.
func addModelData(data map[string]any, model, family, class string, window int) {
	data["provider"] = providerAnthropic
	data["model"] = model
	data["class"] = class
	if family != "" {
		data["model_family"] = family
	}
	if window > 0 {
		data["context_window"] = window
	}
}

// sendEvent sends one event when an event sink is configured.
func (r *recorder) sendEvent(ev event.Event) {
	if r.sink != nil {
		r.sink.Send(ev)
	}
}

func (r *recorder) event(kind event.Kind, target string, data map[string]any) event.Event {
	machine := r.machine
	if machine == "" {
		machine = "hub"
	}
	return event.Event{
		V:       event.Version,
		ID:      event.NewID(),
		TS:      event.NewTimestamp(time.Now()),
		Machine: machine,
		Session: r.session,
		Harness: "claude-code",
		Kind:    kind,
		Source:  "gateway",
		Target:  target,
		Data:    data,
	}
}

func (r *recorder) finishRequest() {
	// Emitters wait for reqParsed. Close it even when parsing panics, so a
	// recovered side goroutine cannot leave them blocked.
	defer func() {
		select {
		case <-r.reqParsed:
		default:
			close(r.reqParsed)
		}
	}()

	r.reqMu.Lock()
	data := append([]byte(nil), r.reqBuf.Bytes()...)
	truncated := r.reqTruncated
	total := r.reqBytes
	r.reqMu.Unlock()

	p := parseRequestBody(data)
	id := r.claudeSessionID
	if id == "" {
		id = p.SessionID
	}
	if event.ValidClaudeSessionID(id) {
		r.claudeSessionID = id
		r.session = event.ClaudeSession(id)
		r.unlinked = false
	} else {
		r.claudeSessionID = ""
		r.session = ""
		r.unlinked = true
	}

	class := classify(p)
	r.class = class
	r.model = p.Model
	r.modelFamily = modelFamily(p.Model)
	r.contextWindow = 0
	if window, ok := contextWindow(p.Model, r.anthropicBeta); ok {
		r.contextWindow = window
	}
	if r.payloads != nil {
		// The raw body is kept only when payload storage is enabled; it is
		// never logged or put into an event.
		r.reqBody = data
	}

	reqData := map[string]any{
		"request_id":     r.requestID,
		"class":          class,
		"model":          p.Model,
		"stream":         p.Stream,
		"max_tokens":     p.MaxTokens,
		"thinking":       p.ThinkingType,
		"tools_count":    p.ToolsCount,
		"system_blocks":  p.SystemCount,
		"messages_count": p.MessagesCount,
		"request_bytes":  total,
	}
	addModelData(reqData, r.model, r.modelFamily, r.class, r.contextWindow)
	if p.Effort != "" {
		reqData["effort"] = p.Effort
	}
	if truncated {
		reqData["truncated"] = true
	}
	addSessionData(reqData, r.claudeSessionID, r.unlinked)
	ev := r.event(event.KindModelRequest, "model", reqData)
	if ev.Validate() == nil {
		r.sendEvent(ev)
	}
}

func addSessionData(data map[string]any, claudeSessionID string, unlinked bool) {
	if unlinked {
		data["unlinked"] = true
		return
	}
	data["claude_session_id"] = claudeSessionID
}

// parsedRequest is the metadata the gateway keeps from a request body. Text
// fields are never retained.
type parsedRequest struct {
	Model           string
	Stream          bool
	MaxTokens       int
	ThinkingType    string
	Effort          string
	ToolsCount      int
	SystemCount     int
	MessagesCount   int
	FormatHasTitle  bool
	SingleUserShort bool
	SessionID       string
}

func parseRequestBody(data []byte) parsedRequest {
	p, _ := parseRequestBodyChecked(data)
	return p
}

// parseRequestBodyChecked parses request metadata and reports whether the body
// was a JSON object. A body that is empty, truncated or not a JSON object
// yields the zero value and false.
func parseRequestBodyChecked(data []byte) (parsedRequest, bool) {
	var p parsedRequest
	if len(data) == 0 {
		return p, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return p, false
	}

	_ = json.Unmarshal(raw["model"], &p.Model)
	_ = json.Unmarshal(raw["stream"], &p.Stream)
	_ = json.Unmarshal(raw["max_tokens"], &p.MaxTokens)

	if v, ok := raw["thinking"]; ok {
		var thinking struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(v, &thinking) == nil {
			p.ThinkingType = thinking.Type
		}
	}
	if v, ok := raw["output_config"]; ok {
		var oc struct {
			Effort string          `json:"effort"`
			Format json.RawMessage `json:"format"`
		}
		if json.Unmarshal(v, &oc) == nil {
			p.Effort = oc.Effort
			p.FormatHasTitle = formatHasTitle(oc.Format)
		}
	}

	p.ToolsCount = countArray(raw["tools"])
	p.SystemCount = countArray(raw["system"])

	var messages []json.RawMessage
	if v, ok := raw["messages"]; ok {
		_ = json.Unmarshal(v, &messages)
	}
	p.MessagesCount = len(messages)
	if len(messages) == 1 {
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(messages[0], &msg) == nil && msg.Role == "user" {
			p.SingleUserShort = contentTextLength(msg.Content) <= quotaShortMessageMax
		}
	}

	if v, ok := raw["metadata"]; ok {
		var md struct {
			UserID string `json:"user_id"`
		}
		if json.Unmarshal(v, &md) == nil && md.UserID != "" {
			var user struct {
				SessionID string `json:"session_id"`
			}
			if json.Unmarshal([]byte(md.UserID), &user) == nil {
				p.SessionID = user.SessionID
			}
		}
	}
	return p, true
}

// classify applies architecture.md section 3.1 rule 2.
func classify(p parsedRequest) string {
	if p.ToolsCount > 0 && p.SystemCount > 0 {
		return "turn"
	}
	if p.FormatHasTitle {
		return "title"
	}
	if p.MaxTokens == 1 && p.MessagesCount == 1 && p.SingleUserShort {
		return "quota"
	}
	return "other"
}

func formatHasTitle(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var format map[string]json.RawMessage
	if json.Unmarshal(raw, &format) != nil {
		return false
	}
	if _, ok := format["title"]; ok {
		return true
	}
	// Tolerate the structured-outputs shape, where the schema sits under
	// "schema".
	if schemaRaw, ok := format["schema"]; ok {
		var schema map[string]json.RawMessage
		if json.Unmarshal(schemaRaw, &schema) == nil {
			_, ok := schema["title"]
			return ok
		}
	}
	return false
}

func countArray(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) != nil {
		return 0
	}
	return len(arr)
}

func contentTextLength(raw json.RawMessage) int {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return len(text)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return 0
	}
	n := 0
	for _, block := range blocks {
		if block.Type == "text" {
			n += len(block.Text)
		}
	}
	return n
}

// sseParser incrementally reads server-sent events. It keeps metadata, and
// when payload storage is enabled it also assembles the response message.
type sseParser struct {
	r           *recorder
	asm         *responseAssembler
	buf         []byte
	data        []byte
	startUsage  map[string]any
	deltaUsage  map[string]any
	stopReason  string
	firstDelta  time.Time
	lastDelta   time.Time
	stopped     bool
	streamError bool
	safeguard   bool
}

// newSSEParser starts a parser, adding a response assembler when payload
// storage is enabled.
func newSSEParser(r *recorder) *sseParser {
	p := &sseParser{r: r}
	if r.payloads != nil {
		p.asm = newResponseAssembler()
	}
	return p
}

func (p *sseParser) feed(chunk []byte) {
	p.buf = append(p.buf, chunk...)
	for {
		i := bytes.IndexByte(p.buf, '\n')
		if i < 0 {
			return
		}
		line := p.buf[:i]
		p.buf = p.buf[i+1:]
		p.line(line)
	}
}

func (p *sseParser) line(line []byte) {
	line = bytes.TrimSuffix(line, []byte("\r"))
	if len(line) == 0 {
		p.dispatch()
		return
	}
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	value := bytes.TrimPrefix(line[len("data:"):], []byte(" "))
	if len(p.data) > 0 {
		p.data = append(p.data, '\n')
	}
	p.data = append(p.data, value...)
}

func (p *sseParser) finish() {
	if len(p.buf) > 0 {
		p.line(p.buf)
		p.buf = nil
	}
	p.dispatch()
	p.emit()
}

type sseContentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Input     json.RawMessage `json:"input"`
}

type sseDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	PartialJSON string `json:"partial_json"`
	Thinking    string `json:"thinking"`
	Signature   string `json:"signature"`
	StopReason  string `json:"stop_reason"`
}

type sseEvent struct {
	Type         string          `json:"type"`
	Index        int             `json:"index"`
	ContentBlock sseContentBlock `json:"content_block"`
	Delta        sseDelta        `json:"delta"`
	Message      struct {
		Model string         `json:"model"`
		Usage map[string]any `json:"usage"`
	} `json:"message"`
	Usage           map[string]any  `json:"usage"`
	SafeguardResult json.RawMessage `json:"safeguard_results"`
}

func (p *sseParser) dispatch() {
	if len(p.data) == 0 {
		return
	}
	data := p.data
	p.data = nil

	var ev sseEvent
	if json.Unmarshal(data, &ev) != nil {
		return
	}
	now := time.Now()
	switch ev.Type {
	case "message_start":
		p.startUsage = ev.Message.Usage
		if p.asm != nil {
			p.asm.start(ev.Message.Model)
		}
	case "content_block_start":
		if ev.ContentBlock.Type == "tool_use" {
			p.r.emitToolIntent(ev.Index, ev.ContentBlock.Name, ev.ContentBlock.ID)
		}
		if p.asm != nil {
			p.asm.startBlock(ev.Index, ev.ContentBlock)
		}
	case "content_block_delta":
		if p.firstDelta.IsZero() {
			p.firstDelta = now
		}
		p.lastDelta = now
		if p.asm != nil {
			p.asm.delta(ev.Index, ev.Delta)
		}
	case "message_delta":
		p.stopReason = ev.Delta.StopReason
		if ev.Usage != nil {
			p.deltaUsage = ev.Usage
		}
		if len(ev.SafeguardResult) > 0 && !bytes.Equal(bytes.TrimSpace(ev.SafeguardResult), []byte("null")) {
			p.safeguard = true
		}
		if p.asm != nil {
			p.asm.setStopReason(ev.Delta.StopReason)
		}
	case "message_stop":
		p.stopped = true
	case "error":
		p.streamError = true
	}
}

func (p *sseParser) emit() {
	r := p.r
	r.respMu.Lock()
	status := r.status
	r.respMu.Unlock()

	data := map[string]any{
		"request_id":                r.requestID,
		"status":                    status,
		"safeguard_results_present": p.safeguard,
		"duration_ms":               time.Since(r.start).Milliseconds(),
	}
	if p.stopReason != "" {
		data["stop_reason"] = p.stopReason
	}

	merged := mergeUsage(p.startUsage, p.deltaUsage)
	if merged != nil {
		addUsageData(data, merged)
	}

	if !p.firstDelta.IsZero() {
		data["ttft_ms"] = p.firstDelta.Sub(r.start).Milliseconds()
	}
	if output, ok := usageInt(merged, "output_tokens"); ok && output > 0 &&
		!p.firstDelta.IsZero() && !p.lastDelta.IsZero() {
		window := p.lastDelta.Sub(p.firstDelta)
		if window < minRateWindow {
			window = minRateWindow
		}
		data["tokens_per_s"] = float64(output) / window.Seconds()
	}

	if p.streamError {
		r.respMu.Lock()
		if r.readErr == nil {
			r.readErr = errStreamError
		}
		r.respMu.Unlock()
	}
	r.respMu.Lock()
	readErr := r.readErr
	r.respMu.Unlock()

	code := ""
	switch {
	case r.sidePanicked.Load():
		code = reasonParserPanic
	case r.encodingNotDecoded.Load():
		code = reasonEncodingNotDecoded
	case r.sideGaveUp.Load():
		code = reasonStreamTruncated
	case status >= 400:
		code = reasonUpstreamError
	case p.streamError:
		code = reasonUpstreamError
	case p.stopped:
		code = ""
	case r.clientGone():
		code = reasonClientAbort
	case r.gatewayFailed.Load():
		code = reasonUpstreamError
	case readErr != nil:
		code = reasonStreamTruncated
	default:
		code = reasonStreamTruncated
	}
	eventIncomplete := code != ""
	if status >= 400 && code == reasonUpstreamError {
		// An error response is expected not to carry message_stop.
		eventIncomplete = false
	}
	if code != "" && eventIncomplete {
		data["incomplete"] = true
		data["reason"] = eventReason(code)
	}

	var response []byte
	if p.asm != nil && status >= 200 && status < 300 {
		p.asm.setUsage(merged)
		response = p.asm.message()
	}
	r.emitResponse(data, response, code)
}

// errStreamError marks an SSE "error" event. It is never shown to a client.
var errStreamError = errors.New("upstream stream error")

func mergeUsage(start, delta map[string]any) map[string]any {
	if start == nil && delta == nil {
		return nil
	}
	merged := make(map[string]any, len(start)+len(delta))
	for key, value := range start {
		merged[key] = value
	}
	for key, value := range delta {
		merged[key] = value
	}
	return merged
}

func addUsageData(data map[string]any, usage map[string]any) {
	input, _ := usageInt(usage, "input_tokens")
	cacheCreation, _ := usageInt(usage, "cache_creation_input_tokens")
	cacheRead, _ := usageInt(usage, "cache_read_input_tokens")
	output, _ := usageInt(usage, "output_tokens")

	data["input_tokens"] = input
	data["cache_creation_input_tokens"] = cacheCreation
	data["cache_read_input_tokens"] = cacheRead
	data["output_tokens"] = output
	data["context_tokens"] = input + cacheCreation + cacheRead

	if cache, ok := usage["cache_creation"]; ok {
		data["cache_creation"] = cache
	}
	if details, ok := usage["output_tokens_details"].(map[string]any); ok {
		if thinking, ok := usageInt(details, "thinking_tokens"); ok {
			data["thinking_tokens"] = thinking
		}
	}
	for _, key := range []string{"service_tier", "speed", "inference_geo"} {
		if value, ok := usage[key].(string); ok && value != "" {
			data[key] = value
		}
	}
}

// responseAssembler builds one message object from the SSE stream. It keeps
// text and tool_use blocks with their final input; a thinking block keeps only
// its existence and signature length, never its text.
type responseAssembler struct {
	model      string
	blocks     map[int]*responseBlockState
	stopReason string
	usage      map[string]any
}

type responseBlockState struct {
	typ        string
	id         string
	name       string
	text       strings.Builder
	input      strings.Builder
	signature  strings.Builder
	startInput json.RawMessage
}

func newResponseAssembler() *responseAssembler {
	return &responseAssembler{blocks: make(map[int]*responseBlockState)}
}

func (a *responseAssembler) start(model string) {
	a.model = model
}

func (a *responseAssembler) startBlock(index int, cb sseContentBlock) {
	st := &responseBlockState{
		typ:        cb.Type,
		id:         cb.ID,
		name:       cb.Name,
		startInput: append(json.RawMessage(nil), cb.Input...),
	}
	// A text block can arrive with its first text in content_block_start.
	st.text.WriteString(cb.Text)
	// Thinking text is deliberately dropped; only the signature is kept.
	st.signature.WriteString(cb.Signature)
	a.blocks[index] = st
}

func (a *responseAssembler) delta(index int, d sseDelta) {
	st, ok := a.blocks[index]
	if !ok {
		st = &responseBlockState{}
		a.blocks[index] = st
	}
	switch d.Type {
	case "text_delta":
		st.text.WriteString(d.Text)
	case "input_json_delta":
		st.input.WriteString(d.PartialJSON)
	case "signature_delta":
		st.signature.WriteString(d.Signature)
	case "thinking_delta":
		// Thinking text is not sent to the client and is not stored.
	}
}

func (a *responseAssembler) setStopReason(reason string) {
	a.stopReason = reason
}

func (a *responseAssembler) setUsage(usage map[string]any) {
	a.usage = usage
}

// message returns the assembled message as canonical JSON, or nil when nothing
// usable was assembled.
func (a *responseAssembler) message() []byte {
	indices := make([]int, 0, len(a.blocks))
	for index := range a.blocks {
		indices = append(indices, index)
	}
	sort.Ints(indices)

	content := make([]any, 0, len(indices))
	for _, index := range indices {
		st := a.blocks[index]
		switch st.typ {
		case "text":
			content = append(content, map[string]any{
				"type": "text",
				"text": st.text.String(),
			})
		case "tool_use":
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    st.id,
				"name":  st.name,
				"input": toolInput(st),
			})
		case "thinking", "redacted_thinking":
			content = append(content, map[string]any{
				"type":             "thinking",
				"signature_length": st.signature.Len(),
			})
		default:
			if st.typ != "" {
				content = append(content, map[string]any{"type": st.typ})
			}
		}
	}

	msg := map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": content,
	}
	if a.model != "" {
		msg["model"] = a.model
	}
	if a.stopReason != "" {
		msg["stop_reason"] = a.stopReason
	}
	if a.usage != nil {
		msg["usage"] = a.usage
	}

	encoded, err := json.Marshal(msg)
	if err != nil {
		return nil
	}
	return encoded
}

// toolInput returns the final tool input. Streamed input_json_delta fragments
// are joined; if the block started with a full input and no deltas arrived,
// that input is used. An unparsable fragment is kept as text so the inspector
// can still show it (it is redacted before storage).
func toolInput(st *responseBlockState) any {
	raw := st.input.String()
	if strings.TrimSpace(raw) == "" {
		raw = string(st.startInput)
	}
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}
	}
	var input any
	if err := json.Unmarshal([]byte(raw), &input); err != nil {
		return map[string]any{"unparsed_input": raw}
	}
	return input
}

func usageInt(usage map[string]any, key string) (int64, bool) {
	if usage == nil {
		return 0, false
	}
	value, ok := usage[key]
	if !ok {
		return 0, false
	}
	switch v := value.(type) {
	case float64:
		return int64(v), true
	case int64:
		return v, true
	case int:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	}
	return 0, false
}
