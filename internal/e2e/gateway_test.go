//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/gw"
	"github.com/avislash/crucible/internal/server/store"
)

// TestModelCallThroughRelay sends one model call through the local relay, the
// hub gateway and a fake Anthropic upstream, then checks the bytes the client
// received, the recorded events and the encrypted payload.
func TestModelCallThroughRelay(t *testing.T) {
	s := newStack(t)

	secret := randSecret(t)
	email := randEmail(t)
	body := s.modelRequestBody(t, secret, email)

	got := s.sendModelRequest(t, body)
	if !bytes.Equal(got, []byte(s.fixture.ResponseSSE)) {
		t.Fatalf("client received %d bytes, want the exact %d upstream bytes",
			len(got), len(s.fixture.ResponseSSE))
	}

	session := "cc_" + s.fixture.RequestHeaders["x-claude-code-session-id"]
	events := s.waitForEvents(t, session, event.KindModelRequest, event.KindModelResponse)

	req := events[event.KindModelRequest]
	if req.Machine != s.clientName {
		t.Errorf("model.request machine = %q, want the laptop machine %q", req.Machine, s.clientName)
	}
	wantString(t, req.Data, "class", "turn")
	wantString(t, req.Data, "model", "claude-opus-5-5")
	wantString(t, req.Data, "thinking", "adaptive")
	wantString(t, req.Data, "effort", "medium")
	wantNumber(t, req.Data, "max_tokens", 128000)
	wantNumber(t, req.Data, "tools_count", 16)
	wantNumber(t, req.Data, "system_blocks", 3)
	wantNumber(t, req.Data, "messages_count", 4)
	wantBool(t, req.Data, "stream", true)
	requestID, _ := req.Data["request_id"].(string)
	if requestID == "" {
		t.Fatalf("model.request has no request_id")
	}

	resp := events[event.KindModelResponse]
	if resp.Machine != s.clientName {
		t.Errorf("model.response machine = %q, want the laptop machine %q", resp.Machine, s.clientName)
	}
	wantNumber(t, resp.Data, "status", 200)
	wantString(t, resp.Data, "stop_reason", "end_turn")
	wantNumber(t, resp.Data, "input_tokens", 2)
	wantNumber(t, resp.Data, "cache_creation_input_tokens", 84)
	wantNumber(t, resp.Data, "cache_read_input_tokens", 35195)
	wantNumber(t, resp.Data, "output_tokens", 3)
	wantNumber(t, resp.Data, "context_tokens", 35281)
	wantBool(t, resp.Data, "safeguard_results_present", false)
	if incomplete, _ := resp.Data["incomplete"].(bool); incomplete {
		t.Errorf("model.response is marked incomplete: %v", resp.Data["reason"])
	}

	call := waitForModelCall(t, s, requestID)
	if call.Class != "turn" {
		t.Errorf("stored call class = %q, want turn", call.Class)
	}
	if call.Incomplete {
		t.Errorf("stored call is incomplete")
	}
	if len(call.RequestBlocks) == 0 {
		t.Fatalf("stored call has no request blocks")
	}

	// Decrypt every referenced block and reassemble the redacted request.
	ctx, cancel := context.WithTimeout(context.Background(), setupTimeout)
	defer cancel()
	lookup := func(hash []byte) ([]byte, error) {
		block, err := s.st.LoadPayloadBlock(ctx, hash)
		if err != nil {
			return nil, err
		}
		return s.payloadKey.Decrypt(block.Nonce, block.Ciphertext, block.Hash)
	}
	// request_skeleton is the hash of the encrypted skeleton block, not the
	// skeleton itself; load and decrypt it first.
	skeletonBlock, err := s.st.LoadPayloadBlock(ctx, call.RequestSkeleton)
	if err != nil {
		t.Fatalf("LoadPayloadBlock(skeleton): %v", err)
	}
	skeleton, err := s.payloadKey.Decrypt(skeletonBlock.Nonce, skeletonBlock.Ciphertext, skeletonBlock.Hash)
	if err != nil {
		t.Fatalf("decrypt request skeleton: %v", err)
	}
	reassembled, err := gw.ReassembleRequest(skeleton, lookup)
	if err != nil {
		t.Fatalf("ReassembleRequest: %v", err)
	}
	requestPlain, err := json.Marshal(reassembled)
	if err != nil {
		t.Fatalf("marshal reassembled request: %v", err)
	}
	if bytes.Contains(requestPlain, []byte(secret)) {
		t.Errorf("stored request still contains the planted secret")
	}
	if bytes.Contains(requestPlain, []byte(email)) {
		t.Errorf("stored request still contains the planted email")
	}
	if !bytes.Contains(requestPlain, []byte("[redacted:anthropic]")) {
		t.Errorf("stored request does not show the redacted secret")
	}
	if !bytes.Contains(requestPlain, []byte("@pseudonym.invalid")) {
		t.Errorf("stored request does not show the email pseudonym")
	}

	// The response block is stored too, and carries no planted secret.
	if len(call.ResponseBlock) == 0 {
		t.Fatalf("stored call has no response block")
	}
	responseBlock, err := s.st.LoadPayloadBlock(ctx, call.ResponseBlock)
	if err != nil {
		t.Fatalf("LoadPayloadBlock(response): %v", err)
	}
	responsePlain, err := s.payloadKey.Decrypt(responseBlock.Nonce, responseBlock.Ciphertext, responseBlock.Hash)
	if err != nil {
		t.Fatalf("decrypt response block: %v", err)
	}
	if bytes.Contains(responsePlain, []byte(secret)) || bytes.Contains(responsePlain, []byte(email)) {
		t.Errorf("stored response contains the planted secret or email")
	}
	if !bytes.Contains(responsePlain, []byte(`"text":"done"`)) {
		t.Errorf("stored response does not contain the fixture's text")
	}
}

// waitForModelCall polls until the gateway's payload queue has stored call.
func waitForModelCall(t *testing.T, s *stack, requestID string) store.ModelCall {
	t.Helper()
	var call store.ModelCall
	waitFor(t, setupTimeout, "model call "+requestID+" to be stored", func() bool {
		got, err := s.st.LoadModelCall(context.Background(), requestID)
		if err != nil {
			if errors.Is(err, store.ErrModelCallNotFound) {
				return false
			}
			t.Fatalf("LoadModelCall: %v", err)
		}
		call = got
		return true
	})
	return call
}

func wantString(t *testing.T, data map[string]any, key, want string) {
	t.Helper()
	got, ok := data[key].(string)
	if !ok || got != want {
		t.Errorf("%s = %v (%T), want %q", key, data[key], data[key], want)
	}
}

func wantNumber(t *testing.T, data map[string]any, key string, want float64) {
	t.Helper()
	got, ok := data[key].(float64)
	if !ok || got != want {
		t.Errorf("%s = %v (%T), want %v", key, data[key], data[key], want)
	}
}

func wantBool(t *testing.T, data map[string]any, key string, want bool) {
	t.Helper()
	got, ok := data[key].(bool)
	if !ok || got != want {
		t.Errorf("%s = %v (%T), want %v", key, data[key], data[key], want)
	}
}
