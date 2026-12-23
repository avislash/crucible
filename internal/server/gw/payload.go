package gw

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/avislash/crucible/internal/server/hubkey"
)

// ContentBlock is one redacted request block: its SHA-256 hash and the
// canonical JSON bytes the hash covers.
type ContentBlock struct {
	Hash  []byte
	Plain []byte
}

// SplitRequest redacts and pseudonymizes a request body, splits it into
// content-addressed blocks, and returns the skeleton block. Blocks are, in
// order, each system block, each tool definition and each message; the
// skeleton is the body with those arrays replaced by the ordered list of block
// hashes. The returned hashes are SHA-256 of the canonical bytes.
//
// A body that is empty, not JSON, or not a JSON object produces an incomplete
// skeleton and no blocks; incomplete is true.
func SplitRequest(body []byte, key *PayloadKey) (
	skeleton []byte, skeletonHash []byte, blocks []ContentBlock, ordered [][]byte, incomplete bool,
) {
	value, err := decodeJSON(body)
	if err != nil {
		return incompleteSkeleton()
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return incompleteSkeleton()
	}

	hubkey.RedactRequest(obj, key)

	for _, field := range []string{"system", "tools", "messages"} {
		arr, ok := obj[field].([]any)
		if !ok {
			continue
		}
		hashes := make([]any, len(arr))
		for i, elem := range arr {
			plain, err := json.Marshal(elem)
			if err != nil {
				return incompleteSkeleton()
			}
			sum := sha256.Sum256(plain)
			hash := append([]byte(nil), sum[:]...)
			blocks = append(blocks, ContentBlock{Hash: hash, Plain: plain})
			ordered = append(ordered, hash)
			hashes[i] = hex.EncodeToString(hash)
		}
		obj[field] = hashes
	}

	skel, err := json.Marshal(obj)
	if err != nil {
		return incompleteSkeleton()
	}
	sum := sha256.Sum256(skel)
	return skel, append([]byte(nil), sum[:]...), blocks, ordered, false
}

// incompleteSkeleton is stored for a request whose body could not be parsed.
// It keeps model_calls.request_skeleton non-null while marking the call
// incomplete.
func incompleteSkeleton() (skeleton []byte, skeletonHash []byte, blocks []ContentBlock, ordered [][]byte, incomplete bool) {
	skel := []byte(`{"incomplete":true}`)
	sum := sha256.Sum256(skel)
	return skel, append([]byte(nil), sum[:]...), nil, nil, true
}

// BuildResponseBlock redacts and pseudonymizes one response message object and
// returns its canonical bytes and SHA-256 hash. It reports false when the body
// is not JSON. Thinking blocks keep only their type and signature length; a
// thinking block's text or encrypted payload is never stored.
func BuildResponseBlock(body []byte, key *PayloadKey) (plain, hash []byte, ok bool) {
	value, err := decodeJSON(body)
	if err != nil {
		return nil, nil, false
	}
	value = sanitizeThinking(value)
	hubkey.RedactAny(value, key)
	plain, err = json.Marshal(value)
	if err != nil {
		return nil, nil, false
	}
	sum := sha256.Sum256(plain)
	return plain, append([]byte(nil), sum[:]...), true
}

// ReassembleRequest rebuilds the redacted request from its skeleton. For each
// of system, tools and messages, the skeleton holds block hashes; lookup
// returns the decrypted canonical bytes for a hash.
func ReassembleRequest(skeleton []byte, lookup func(hash []byte) ([]byte, error)) (any, error) {
	value, err := decodeJSON(skeleton)
	if err != nil {
		return nil, fmt.Errorf("gw: decode request skeleton: %w", err)
	}
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("gw: request skeleton is not a JSON object")
	}

	for _, field := range []string{"system", "tools", "messages"} {
		arr, ok := obj[field].([]any)
		if !ok {
			continue
		}
		for i, elem := range arr {
			encoded, ok := elem.(string)
			if !ok {
				continue
			}
			hash, err := hex.DecodeString(encoded)
			if err != nil {
				return nil, errors.New("gw: request skeleton has an invalid block hash")
			}
			plain, err := lookup(hash)
			if err != nil {
				return nil, err
			}
			block, err := decodeJSON(plain)
			if err != nil {
				return nil, fmt.Errorf("gw: decode payload block: %w", err)
			}
			arr[i] = block
		}
		obj[field] = arr
	}
	return obj, nil
}

// decodeJSON decodes one JSON value, keeping numbers exact.
func decodeJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// sanitizeThinking replaces every thinking or redacted_thinking block in a
// message's content array with its type and signature length. A streaming
// assembler already emits that shape, so an existing signature_length is kept.
func sanitizeThinking(value any) any {
	msg, ok := value.(map[string]any)
	if !ok {
		return value
	}
	content, ok := msg["content"].([]any)
	if !ok {
		return value
	}
	for i, block := range content {
		obj, ok := block.(map[string]any)
		if !ok {
			continue
		}
		blockType, _ := obj["type"].(string)
		if blockType != "thinking" && blockType != "redacted_thinking" {
			continue
		}
		if length, ok := obj["signature_length"]; ok {
			content[i] = map[string]any{"type": "thinking", "signature_length": length}
			continue
		}
		signature, _ := obj["signature"].(string)
		content[i] = map[string]any{"type": "thinking", "signature_length": len(signature)}
	}
	msg["content"] = content
	return msg
}

// redactRequest is kept as a package-level helper for the gateway's tests; the
// shared implementation lives in hubkey.
func redactRequest(obj map[string]any, key *PayloadKey) {
	hubkey.RedactRequest(obj, key)
}
