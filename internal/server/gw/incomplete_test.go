package gw

import (
	"bufio"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/store"
)

func newGatewayWithBoth(t *testing.T, upstreamURL string, sink Sink, payloads PayloadSink, logOut io.Writer) *httptest.Server {
	t.Helper()
	u, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("parse upstream URL %q: %v", upstreamURL, err)
	}
	s := New(Config{Log: logOut, Sink: sink, Payloads: payloads, Tokens: newTestTokenLookup()})
	s.upstream = u
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv
}

// recordCall sends one model call through the real recording path with both
// event and payload sinks. It returns the events, stored model calls and the
// combined gateway/payload-queue log.
func recordCall(t *testing.T, body string, headers map[string]string, upstream http.HandlerFunc) ([]event.Event, []store.ModelCall, string) {
	t.Helper()
	writer := &recordingPayloadWriter{}
	logOut := &syncBuffer{}
	queue := NewPayloadQueue(PayloadQueueConfig{Writer: writer, Key: testPayloadKey(t), Log: logOut})
	signals := newSignalingPayloads(queue)
	sink := newCaptureSink()
	up := newUpstream(t, upstream)
	gwSrv := newGatewayWithBoth(t, up.URL, sink, signals, logOut)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	signals.wait(t, 1)
	queue.Close()
	_, calls := writer.snapshot()
	return sink.snapshot(), calls, logOut.String()
}

func requireOneIncompleteReason(t *testing.T, calls []store.ModelCall, events []event.Event, logText, wantReason string, allowResponseBlock bool) {
	t.Helper()
	if len(calls) != 1 {
		t.Fatalf("stored calls = %d, want 1", len(calls))
	}
	call := calls[0]
	if !call.Incomplete {
		t.Errorf("stored call is not marked incomplete; call=%+v", call)
	}
	if call.IncompleteReason == nil || *call.IncompleteReason != wantReason {
		t.Errorf("incomplete_reason = %v, want %q", call.IncompleteReason, wantReason)
	}
	if call.ResponseBlock != nil && !allowResponseBlock {
		t.Errorf("incomplete call has a response block")
	}

	// One fixed incomplete line: request ID and reason code only.
	wantLine := "request_id=" + call.RequestID + " reason=" + wantReason
	if !strings.Contains(logText, wantLine) {
		t.Errorf("log does not contain %q: %q", wantLine, logText)
	}
	for _, line := range strings.Split(logText, "\n") {
		if strings.Contains(line, "incomplete") && strings.Contains(line, call.RequestID) {
			for _, forbidden := range []string{"sk-ant-", "Bearer", "secret-body-marker", "prompt-body-marker"} {
				if strings.Contains(line, forbidden) {
					t.Errorf("incomplete log line leaks %q: %q", forbidden, line)
				}
			}
		}
	}

	// The response event still exists.
	resp := eventOfKind(t, events, event.KindModelResponse)
	if got := eventNumber(t, resp.Data, "status"); got == 0 && wantReason != "client_abort" {
		t.Errorf("response status = %d, want a recorded status", got)
	}
}

func TestCompleteRepliesStoredComplete(t *testing.T) {
	const nonStreamingMessage = `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":1,"cache_read_input_tokens":2}}`
	const tinyReply = `{"id":"msg_2","type":"message","role":"assistant","content":[],"stop_reason":"max_tokens","usage":{"input_tokens":3,"output_tokens":1}}`
	const tinyStreamingReply = "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-haiku-4-5\",\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n" +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"

	cases := []struct {
		name   string
		body   string
		header map[string]string
		reply  func(http.ResponseWriter)
	}{
		{
			name: "streaming fixture",
			body: string(loadFixture(t, "02-post-v1_messages.json").RequestBody),
			header: func() map[string]string {
				fx := loadFixture(t, "02-post-v1_messages.json")
				return fx.RequestHeaders
			}(),
			reply: func(w http.ResponseWriter) {
				fx := loadFixture(t, "02-post-v1_messages.json")
				for name, value := range fx.ResponseHeaders {
					w.Header().Set(name, value)
				}
				w.WriteHeader(fx.Status)
				zw := gzip.NewWriter(w)
				_, _ = zw.Write([]byte(fx.ResponseSSE))
				_ = zw.Close()
			},
		},
		{
			name: "non-streaming JSON message",
			body: `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"prompt-body-marker"}],"max_tokens":10,"stream":false}`,
			reply: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, nonStreamingMessage)
			},
		},
		{
			name: "non-streaming one-token reply",
			body: `{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"prompt-body-marker"}],"max_tokens":1,"stream":false}`,
			reply: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tinyReply)
			},
		},
		{
			name: "streaming one-token reply",
			body: `{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"prompt-body-marker"}],"max_tokens":1,"stream":true}`,
			reply: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tinyStreamingReply)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events, calls, logText := recordCall(t, tc.body, tc.header, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				tc.reply(w)
			})
			if len(calls) != 1 {
				t.Fatalf("stored calls = %d, want 1", len(calls))
			}
			call := calls[0]
			if call.Incomplete {
				t.Errorf("complete reply stored incomplete: reason=%v", call.IncompleteReason)
			}
			if call.IncompleteReason != nil {
				t.Errorf("complete call has incomplete_reason = %q", *call.IncompleteReason)
			}
			if call.ResponseBlock == nil {
				t.Error("complete call has no response block")
			}
			resp := eventOfKind(t, events, event.KindModelResponse)
			if _, ok := resp.Data["incomplete"]; ok {
				t.Errorf("complete reply event marked incomplete: %+v", resp.Data)
			}
			if strings.Contains(logText, "incomplete call") {
				t.Errorf("complete call logged as incomplete: %q", logText)
			}
		})
	}
}

func TestIncompleteReasonUpstreamError(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			body := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"prompt-body-marker"}],"max_tokens":1,"stream":false}`
			events, calls, logText := recordCall(t, body, nil, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"secret-body-marker"}}`)
			})
			requireOneIncompleteReason(t, calls, events, logText, "upstream_error", false)
		})
	}
}

func TestIncompleteReasonClientAbort(t *testing.T) {
	writer := &recordingPayloadWriter{}
	logOut := &syncBuffer{}
	queue := NewPayloadQueue(PayloadQueueConfig{Writer: writer, Key: testPayloadKey(t), Log: logOut})
	signals := newSignalingPayloads(queue)
	sink := newCaptureSink()

	up := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	})
	gwSrv := newGatewayWithBoth(t, up.URL, sink, signals, logOut)

	body := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"prompt-body-marker"}],"max_tokens":10,"stream":true}`
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		gwSrv.URL+anthropicPrefix+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	br := bufio.NewReader(resp.Body)
	if err := readUntil(br, "text_delta"); err != nil {
		t.Fatalf("read first delta: %v", err)
	}
	cancel()
	_ = resp.Body.Close()

	signals.wait(t, 1)
	queue.Close()
	_, calls := writer.snapshot()
	events := sink.snapshot()
	requireOneIncompleteReason(t, calls, events, logOut.String(), "client_abort", true)
	respEv := eventOfKind(t, events, event.KindModelResponse)
	if respEv.Data["incomplete"] != true || respEv.Data["reason"] != "client-cancelled" {
		t.Errorf("event data = %+v, want incomplete with legacy reason", respEv.Data)
	}
}

func TestIncompleteReasonStreamTruncated(t *testing.T) {
	body := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"prompt-body-marker"}],"max_tokens":10,"stream":true}`
	events, calls, logText := recordCall(t, body, nil, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Clean EOF without message_stop: the stream was cut off.
		_, _ = io.WriteString(w,
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n"+
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n")
	})
	requireOneIncompleteReason(t, calls, events, logText, "stream_truncated", true)
	respEv := eventOfKind(t, events, event.KindModelResponse)
	if respEv.Data["incomplete"] != true {
		t.Errorf("truncated stream event marked complete: %+v", respEv.Data)
	}
}

func TestIncompleteReasonNonMessageReply(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		reply       string
	}{
		{name: "JSON without message type", contentType: "application/json", reply: `{"hello":"world"}`},
		{name: "non-JSON body", contentType: "text/plain", reply: "not json secret-body-marker"},
		{name: "empty 200 body", contentType: "application/json", reply: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"claude-opus-5-5","messages":[{"role":"user","content":"prompt-body-marker"}],"max_tokens":1,"stream":false}`
			events, calls, logText := recordCall(t, body, nil, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, tc.reply)
			})
			requireOneIncompleteReason(t, calls, events, logText, "non_message_reply", false)
			respEv := eventOfKind(t, events, event.KindModelResponse)
			if respEv.Data["incomplete"] != true {
				t.Errorf("non-message reply marked complete: %+v", respEv.Data)
			}
		})
	}
}

func TestIncompleteReasonQueueFull(t *testing.T) {
	writer := newBlockingPayloadWriter()
	logOut := &syncBuffer{}
	queue := NewPayloadQueue(PayloadQueueConfig{
		Writer:    writer,
		Key:       testPayloadKey(t),
		Log:       logOut,
		QueueSize: 1,
	})
	body := []byte(`{"system":[],"tools":[],"messages":[]}`)
	queue.Record(CallPayload{RequestID: "req_1", Class: "turn", RequestBody: body})
	select {
	case <-writer.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("worker never picked up the first job")
	}
	// One job fits in the buffer; the next overflows the payload queue.
	queue.Record(CallPayload{RequestID: "req_2", Class: "turn", RequestBody: body})
	queue.Record(CallPayload{RequestID: "req_3", Class: "turn", RequestBody: body})

	var dropped []store.ModelCall
	deadline := time.Now().Add(5 * time.Second)
	for {
		dropped = writer.incompleteSnapshot()
		if len(dropped) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(dropped) != 1 {
		t.Fatalf("incomplete rows = %d, want 1", len(dropped))
	}
	call := dropped[0]
	if call.RequestID != "req_3" || !call.Incomplete ||
		call.IncompleteReason == nil || *call.IncompleteReason != "queue_full" {
		t.Errorf("dropped call = %+v, want req_3 incomplete with queue_full", call)
	}
	wantLine := "request_id=req_3 reason=queue_full"
	if !strings.Contains(logOut.String(), wantLine) {
		t.Errorf("log = %q, want %q", logOut.String(), wantLine)
	}

	close(writer.release)
	queue.Close()
}

func TestIncompleteReasonStoreError(t *testing.T) {
	writer := &recordingPayloadWriter{err: newPayloadStoreError()}
	logOut := &syncBuffer{}
	queue := NewPayloadQueue(PayloadQueueConfig{Writer: writer, Key: testPayloadKey(t), Log: logOut})

	requestBody := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"prompt-body-marker"}]}`)
	responseBody := []byte(`{"type":"message","role":"assistant","content":[]}`)
	queue.Record(CallPayload{
		RequestID:    "req_store_fail",
		Class:        "turn",
		RequestBody:  requestBody,
		ResponseBody: responseBody,
	})
	queue.Close()

	_, calls := writer.snapshot()
	if len(calls) != 1 {
		t.Fatalf("stored calls = %d, want 1", len(calls))
	}
	call := calls[0]
	if !call.Incomplete || call.IncompleteReason == nil || *call.IncompleteReason != "store_error" {
		t.Errorf("call = %+v, want incomplete with store_error", call)
	}
	wantLine := "request_id=req_store_fail reason=store_error"
	if !strings.Contains(logOut.String(), wantLine) {
		t.Errorf("log = %q, want %q", logOut.String(), wantLine)
	}
	if strings.Contains(logOut.String(), "prompt-body-marker") {
		t.Errorf("log leaks request content: %q", logOut.String())
	}
}

type payloadStoreError struct{}

func (payloadStoreError) Error() string { return "database unavailable" }

func newPayloadStoreError() error { return payloadStoreError{} }
