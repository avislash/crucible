package gw

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/avislash/crucible/internal/server/store"
)

// newGWTestStore creates a fresh schema for one gateway payload test and
// returns a database URL pointed at it. The URL carries search_path, so the
// gateway's store.Open applies migrations there and a separate connection sees
// the same tables.
func newGWTestStore(t *testing.T, logOut io.Writer) (databaseURL, schema string, st *store.Postgres) {
	t.Helper()
	base := os.Getenv("CRUCIBLE_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("CRUCIBLE_TEST_DATABASE_URL is not set; skipping gateway payload tests")
	}

	schema = fmt.Sprintf("crucible_gw_test_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	ctx := context.Background()

	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect to CRUCIBLE_TEST_DATABASE_URL: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		_ = admin.Close(ctx)
		t.Fatalf("create test schema: %v", err)
	}
	_ = admin.Close(ctx)
	t.Cleanup(func() {
		conn, err := pgx.Connect(context.Background(), base)
		if err != nil {
			t.Logf("cleanup: connect: %v", err)
			return
		}
		defer func() { _ = conn.Close(context.Background()) }()
		if _, err := conn.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+quoted+" CASCADE"); err != nil {
			t.Logf("cleanup: drop schema: %v", err)
		}
	})

	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	databaseURL = u.String()

	st, err = store.Open(ctx, databaseURL, logOut)
	if err != nil {
		t.Fatalf("open gateway test store: %v", err)
	}
	t.Cleanup(st.Close)
	return databaseURL, schema, st
}

// dumpSchema returns every row of every table in the test schema as JSON text.
func dumpSchema(t *testing.T, databaseURL, schema string) []string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test schema: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	rows, err := conn.Query(ctx,
		`SELECT table_name FROM information_schema.tables WHERE table_schema = $1`, schema)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read table names: %v", err)
	}
	rows.Close()

	var dump []string
	for _, name := range names {
		query := `SELECT to_jsonb(t)::text FROM ` + pgx.Identifier{name}.Sanitize() + ` t`
		rows, err := conn.Query(ctx, query)
		if err != nil {
			t.Fatalf("dump table %s: %v", name, err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatalf("scan row in %s: %v", name, err)
			}
			dump = append(dump, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read rows in %s: %v", name, err)
		}
		rows.Close()
	}
	return dump
}

// decryptAllBlocks decrypts every stored block and returns the plaintexts.
func decryptAllBlocks(t *testing.T, databaseURL string, key *PayloadKey) [][]byte {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test schema: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	rows, err := conn.Query(ctx, `SELECT hash, nonce, ciphertext FROM payload_blocks`)
	if err != nil {
		t.Fatalf("query payload blocks: %v", err)
	}
	defer rows.Close()

	var plaintexts [][]byte
	for rows.Next() {
		var hash, nonce, ciphertext []byte
		if err := rows.Scan(&hash, &nonce, &ciphertext); err != nil {
			t.Fatalf("scan payload block: %v", err)
		}
		plain, err := key.Decrypt(nonce, ciphertext, hash)
		if err != nil {
			t.Fatalf("decrypt payload block: %v", err)
		}
		plaintexts = append(plaintexts, plain)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read payload blocks: %v", err)
	}
	return plaintexts
}

func countBlocks(t *testing.T, databaseURL string) (count int64, totalBytes int64) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test schema: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if err := conn.QueryRow(ctx,
		`SELECT COUNT(*), COALESCE(SUM(plain_size), 0) FROM payload_blocks`,
	).Scan(&count, &totalBytes); err != nil {
		t.Fatalf("count payload blocks: %v", err)
	}
	return count, totalBytes
}

// signalingPayloads wraps a sink and reports each Record call, so a test can
// wait until the recorder has handed every call over.
type signalingPayloads struct {
	inner    PayloadSink
	recorded chan struct{}
}

func newSignalingPayloads(inner PayloadSink) *signalingPayloads {
	return &signalingPayloads{inner: inner, recorded: make(chan struct{}, 8)}
}

func (s *signalingPayloads) Record(call CallPayload) {
	s.inner.Record(call)
	s.recorded <- struct{}{}
}

func (s *signalingPayloads) wait(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-s.recorded:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %d payload records; got %d", n, i)
		}
	}
}

const testResponseSSE = "event: message_start\n" +
	"data: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-test\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
	"event: content_block_start\n" +
	"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
	"event: content_block_delta\n" +
	"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"reply with sk-ant-oat01-response-secret for someone@example.org\"}}\n\n" +
	"event: message_delta\n" +
	"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
	"event: message_stop\n" +
	"data: {\"type\":\"message_stop\"}\n\n"

func sendGWCall(t *testing.T, gwSrvURL string, body []byte, sessionID string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		gwSrvURL+"/anthropic/v1/messages?beta=true", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-ant-oat01-test-should-not-appear")
	req.Header.Set("x-api-key", "sk-ant-api03-test-x")
	req.Header.Set("X-Claude-Code-Session-Id", sessionID)

	resp, err := testClient().Do(req)
	if err != nil {
		t.Fatalf("POST through gateway: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

func TestNoSecretAnywhere(t *testing.T) {
	logs := &syncBuffer{}
	databaseURL, schema, st := newGWTestStore(t, logs)
	key := testPayloadKey(t)

	queue := NewPayloadQueue(PayloadQueueConfig{Writer: st, Key: key, Log: logs})
	signals := newSignalingPayloads(queue)

	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, testResponseSSE)
	})
	gwSrv := newPayloadGateway(t, up.URL, signals, logs)

	emailA := "someone@example.org"
	emailB := "other@example.org"
	callOne := sampleBody(t, "sk-ant-oat01-another-test-token", emailA, []any{
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "token sk-ant-oat01-another-test-token and mail " + emailA},
		}},
	})
	callTwo := sampleBody(t, "sk-ant-oat01-another-test-token", emailA, []any{
		map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "again " + emailA + " and " + emailB},
		}},
	})

	sendGWCall(t, gwSrv.URL, callOne, "00000000-0000-4000-8000-000000000001")
	sendGWCall(t, gwSrv.URL, callTwo, "00000000-0000-4000-8000-000000000002")
	signals.wait(t, 2)
	queue.Close()

	plaintexts := decryptAllBlocks(t, databaseURL, key)
	dump := dumpSchema(t, databaseURL, schema)
	logText := logs.String()

	haystacks := make([]string, 0, len(plaintexts)+len(dump)+1)
	for _, plain := range plaintexts {
		haystacks = append(haystacks, string(plain))
	}
	haystacks = append(haystacks, dump...)
	haystacks = append(haystacks, logText)

	forbidden := []string{
		"sk-ant-",
		"Bearer",
		emailA,
		emailB,
		"account-raw-1",
		"device-raw-1",
		"sk-ant-oat01-another-test-token",
		"sk-ant-oat01-response-secret",
	}
	for _, haystack := range haystacks {
		for _, value := range forbidden {
			if strings.Contains(haystack, value) {
				t.Fatalf("stored data or logs contain %q: %s", value, haystack)
			}
		}
	}

	// The pseudonyms are present, stable across calls and distinct per email.
	pseudonymA := key.PseudonymEmail(emailA)
	pseudonymB := key.PseudonymEmail(emailB)
	if pseudonymA == pseudonymB {
		t.Fatal("different emails produced the same pseudonym")
	}
	joined := strings.Join(haystacks, "\n")
	if count := strings.Count(joined, pseudonymA); count < 2 {
		t.Errorf("email pseudonym appears %d times, want at least 2 (stable across calls)", count)
	}
	if !strings.Contains(joined, pseudonymB) {
		t.Errorf("second email pseudonym %q is missing", pseudonymB)
	}
	if !strings.Contains(joined, key.PseudonymAccountID("account-raw-1")) {
		t.Error("account pseudonym is missing")
	}
	if !strings.Contains(joined, key.PseudonymDeviceID("device-raw-1")) {
		t.Error("device pseudonym is missing")
	}

	// The ciphertext must not contain its plaintext.
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test schema: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	rows, err := conn.Query(ctx, `SELECT ciphertext FROM payload_blocks`)
	if err != nil {
		t.Fatalf("query ciphertext: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ciphertext []byte
		if err := rows.Scan(&ciphertext); err != nil {
			t.Fatalf("scan ciphertext: %v", err)
		}
		if bytes.Contains(ciphertext, []byte("sk-ant-")) || bytes.Contains(ciphertext, []byte(emailA)) {
			t.Fatal("ciphertext contains plaintext")
		}
	}
}

// buildTurnBody builds one turn of a growing conversation. The system blocks
// and tool definitions are constant across turns; messages accumulate.
func buildTurnBody(t *testing.T, system, tools []any, messages []any) []byte {
	t.Helper()
	return encodeBody(t, map[string]any{
		"model":    "claude-test",
		"system":   system,
		"tools":    tools,
		"messages": messages,
		"metadata": map[string]any{
			"user_id": `{"device_id":"device-raw-1","account_uuid":"account-raw-1","session_id":"sess-1"}`,
		},
		"max_tokens": 100,
		"stream":     true,
	})
}

func TestStoredOnceAcrossTwentyTurns(t *testing.T) {
	databaseURL, _, st := newGWTestStore(t, io.Discard)
	key := testPayloadKey(t)

	system := []any{
		map[string]any{"type": "text", "text": "system one " + strings.Repeat("s", 4000)},
		map[string]any{"type": "text", "text": "system two " + strings.Repeat("s", 4000)},
		map[string]any{"type": "text", "text": "system three " + strings.Repeat("s", 4000)},
	}
	tools := []any{
		map[string]any{"name": "ToolA", "description": strings.Repeat("a", 3000)},
		map[string]any{"name": "ToolB", "description": strings.Repeat("b", 3000)},
		map[string]any{"name": "ToolC", "description": strings.Repeat("c", 3000)},
		map[string]any{"name": "ToolD", "description": strings.Repeat("d", 3000)},
		map[string]any{"name": "ToolE", "description": strings.Repeat("e", 3000)},
	}

	messages := []any{}
	requestSizes := make([]int, 0, 20)
	firstBody := []byte(nil)
	lastBody := []byte(nil)

	runTurns := func(queue *PayloadQueue, first, last int) {
		for turn := first; turn <= last; turn++ {
			userText := fmt.Sprintf("user turn %d %s", turn, strings.Repeat("u", 200))
			messages = append(messages, map[string]any{"role": "user", "content": userText})
			body := buildTurnBody(t, system, tools, messages)
			if turn == 1 {
				firstBody = body
			}
			lastBody = body
			requestSizes = append(requestSizes, len(body))

			assistantText := fmt.Sprintf("assistant turn %d %s", turn, strings.Repeat("a", 200))
			response := encodeBody(t, map[string]any{
				"type":    "message",
				"role":    "assistant",
				"content": []any{map[string]any{"type": "text", "text": assistantText}},
			})
			queue.Record(CallPayload{
				RequestID:    fmt.Sprintf("req_%02d", turn),
				Class:        "turn",
				RequestBody:  body,
				ResponseBody: response,
			})
			messages = append(messages, map[string]any{"role": "assistant", "content": assistantText})
		}
	}

	// First ten turns, then measure; then ten more and measure the growth.
	queueOne := NewPayloadQueue(PayloadQueueConfig{Writer: st, Key: key})
	runTurns(queueOne, 1, 10)
	queueOne.Close()
	countTen, bytesTen := countBlocks(t, databaseURL)

	queueTwo := NewPayloadQueue(PayloadQueueConfig{Writer: st, Key: key})
	runTurns(queueTwo, 11, 20)
	queueTwo.Close()
	countTwenty, bytesTwenty := countBlocks(t, databaseURL)

	// The system blocks and tool definitions are stored exactly once: turn
	// one's first eight content blocks (three system, five tools) each have one
	// row.
	_, _, firstBlocks, _, incomplete := SplitRequest(firstBody, key)
	if incomplete {
		t.Fatal("turn one body was marked incomplete")
	}
	if len(firstBlocks) < 8 {
		t.Fatalf("turn one has %d content blocks, want at least 8", len(firstBlocks))
	}
	shared := make([][]byte, 0, 8)
	for _, block := range firstBlocks[:8] {
		shared = append(shared, block.Hash)
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test schema: %v", err)
	}
	var sharedRows int
	if err := conn.QueryRow(ctx,
		`SELECT COUNT(*) FROM payload_blocks WHERE hash = ANY($1)`, shared,
	).Scan(&sharedRows); err != nil {
		_ = conn.Close(ctx)
		t.Fatalf("count shared blocks: %v", err)
	}
	_ = conn.Close(ctx)
	if sharedRows != 8 {
		t.Errorf("system/tool block rows = %d, want 8 (stored once)", sharedRows)
	}

	// Each additional turn adds its new messages, skeleton and response; the
	// stored block count grows by 4 per turn, not by the whole request.
	if growth := countTwenty - countTen; growth != 4*10 {
		t.Errorf("block growth over ten turns = %d, want 40", growth)
	}

	// Stored bytes grow with the conversation, not with N times the request
	// size: ten more requests would be far larger than the blocks they add.
	var laterRequestBytes int64
	for _, size := range requestSizes[10:] {
		laterRequestBytes += int64(size)
	}
	byteGrowth := bytesTwenty - bytesTen
	if byteGrowth >= laterRequestBytes/2 {
		t.Errorf("stored bytes grew by %d, want less than half the %d bytes of requests 11-20",
			byteGrowth, laterRequestBytes)
	}
	if bytesTwenty >= int64(20)*int64(len(lastBody))/2 {
		t.Errorf("stored bytes = %d, want less than half of 20x the last request (%d)",
			bytesTwenty, int64(20)*int64(len(lastBody))/2)
	}

	t.Logf("turn 1 request %d bytes, turn 20 request %d bytes; stored after 10 turns: %d blocks / %d bytes; after 20: %d blocks / %d bytes; growth: %d blocks / %d bytes",
		len(firstBody), len(lastBody), countTen, bytesTen, countTwenty, bytesTwenty, countTwenty-countTen, byteGrowth)
}

// blockingStoreWriter blocks the payload block insert while delegating row
// inserts to the real store, so a test can fill the queue deterministically.
type blockingStoreWriter struct {
	store   *store.Postgres
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockingStoreWriter) InsertPayloadBlocks(ctx context.Context, blocks []store.PayloadBlock) error {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return w.store.InsertPayloadBlocks(ctx, blocks)
}

func (w *blockingStoreWriter) InsertModelCall(ctx context.Context, call store.ModelCall) error {
	return w.store.InsertModelCall(ctx, call)
}

func (w *blockingStoreWriter) InsertIncompleteModelCall(ctx context.Context, call store.ModelCall) error {
	return w.store.InsertIncompleteModelCall(ctx, call)
}

// TestDroppedCallIsStoredIncomplete checks that a call whose payload was
// dropped by a full queue still has a row: incomplete, with no blocks.
func TestDroppedCallIsStoredIncomplete(t *testing.T) {
	_, _, st := newGWTestStore(t, io.Discard)
	key := testPayloadKey(t)
	writer := &blockingStoreWriter{
		store:   st,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	queue := NewPayloadQueue(PayloadQueueConfig{Writer: writer, Key: key, QueueSize: 1})

	body := []byte(`{"system":[],"tools":[],"messages":[]}`)
	createdAt := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	queue.Record(CallPayload{RequestID: "req_1", Class: "turn", RequestBody: body})
	select {
	case <-writer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never started the first payload insert")
	}

	// One job fits in the buffer; the next overflows the payload queue.
	queue.Record(CallPayload{RequestID: "req_2", Class: "turn", RequestBody: body})
	queue.Record(CallPayload{
		RequestID:       "req_3",
		Session:         "cc_session",
		ClaudeSessionID: "session",
		Class:           "turn",
		CreatedAt:       createdAt,
		RequestBody:     body,
	})
	if queue.Dropped() != 1 {
		t.Fatalf("dropped = %d, want 1", queue.Dropped())
	}

	ctx := context.Background()
	var call store.ModelCall
	deadline := time.Now().Add(5 * time.Second)
	for {
		loaded, err := st.LoadModelCall(ctx, "req_3")
		if err == nil {
			call = loaded
			break
		}
		if !errors.Is(err, store.ErrModelCallNotFound) {
			t.Fatalf("LoadModelCall(req_3): %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the dropped call never got a row")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !call.Incomplete {
		t.Error("dropped call is not marked incomplete")
	}
	if call.IncompleteReason == nil || *call.IncompleteReason != "queue_full" {
		t.Errorf("incomplete_reason = %v, want queue_full", call.IncompleteReason)
	}
	if len(call.RequestBlocks) != 0 {
		t.Errorf("request blocks = %d, want none", len(call.RequestBlocks))
	}
	if call.ResponseBlock != nil {
		t.Errorf("response block = %x, want none", call.ResponseBlock)
	}
	if call.Class != "turn" || call.Session == nil || *call.Session != "cc_session" ||
		call.ClaudeSessionID == nil || *call.ClaudeSessionID != "session" {
		t.Errorf("stored call = %+v, want the dropped call's identity", call)
	}
	if !call.CreatedAt.Equal(createdAt) {
		t.Errorf("created_at = %v, want %v", call.CreatedAt, createdAt)
	}
	if len(call.RequestSkeleton) != sha256.Size {
		t.Errorf("skeleton hash length = %d, want %d", len(call.RequestSkeleton), sha256.Size)
	}
	if _, err := st.LoadPayloadBlock(ctx, call.RequestSkeleton); !errors.Is(err, store.ErrPayloadBlockNotFound) {
		t.Errorf("placeholder skeleton has a stored block: %v", err)
	}

	close(writer.release)
	queue.Close()
}

// TestStoredIncompleteReasonsInDatabase checks the nullable column through the
// real queue and store: a complete call has NULL, an incomplete call keeps its
// reason code.
func TestStoredIncompleteReasonsInDatabase(t *testing.T) {
	_, _, st := newGWTestStore(t, io.Discard)
	key := testPayloadKey(t)
	queue := NewPayloadQueue(PayloadQueueConfig{Writer: st, Key: key})

	body := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}],"max_tokens":10}`)
	response := encodeBody(t, map[string]any{
		"type":    "message",
		"role":    "assistant",
		"content": []any{map[string]any{"type": "text", "text": "ok"}},
	})
	queue.Record(CallPayload{
		RequestID:    "req_complete_db",
		Class:        "other",
		RequestBody:  body,
		ResponseBody: response,
	})
	queue.Record(CallPayload{
		RequestID:        "req_incomplete_db",
		Class:            "turn",
		RequestBody:      body,
		Incomplete:       true,
		IncompleteReason: "upstream_error",
	})
	queue.Close()

	ctx := context.Background()
	complete, err := st.LoadModelCall(ctx, "req_complete_db")
	if err != nil {
		t.Fatalf("LoadModelCall(complete): %v", err)
	}
	if complete.Incomplete || complete.IncompleteReason != nil {
		t.Errorf("complete call = incomplete %v reason %v, want complete with NULL reason",
			complete.Incomplete, complete.IncompleteReason)
	}
	incomplete, err := st.LoadModelCall(ctx, "req_incomplete_db")
	if err != nil {
		t.Fatalf("LoadModelCall(incomplete): %v", err)
	}
	if !incomplete.Incomplete || incomplete.IncompleteReason == nil ||
		*incomplete.IncompleteReason != "upstream_error" {
		t.Errorf("incomplete call = incomplete %v reason %v, want upstream_error",
			incomplete.Incomplete, incomplete.IncompleteReason)
	}
}

func TestHashIsSHA256OfRedactedBytes(t *testing.T) {
	key := testPayloadKey(t)
	body := sampleBody(t, "sk-ant-oat01-another-test-token", "someone@example.org", []any{
		map[string]any{"role": "user", "content": "hello"},
	})
	_, skeletonHash, blocks, _, incomplete := SplitRequest(body, key)
	if incomplete {
		t.Fatal("valid body marked incomplete")
	}
	for _, block := range blocks {
		sum := sha256.Sum256(block.Plain)
		if !bytes.Equal(block.Hash, sum[:]) {
			t.Fatalf("block hash %s is not SHA-256 of its plaintext", hex.EncodeToString(block.Hash))
		}
		if bytes.Contains(block.Plain, []byte("sk-ant-")) {
			t.Fatal("block plaintext contains a secret")
		}
	}
	if len(skeletonHash) != sha256.Size {
		t.Fatalf("skeleton hash length = %d", len(skeletonHash))
	}
}
