package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"

	"github.com/avislash/crucible/internal/event"
	"github.com/avislash/crucible/internal/server/gw"
	"github.com/avislash/crucible/internal/server/hubkey"
	"github.com/avislash/crucible/internal/server/store"
)

// newEventDBStore creates a fresh schema in the sandbox database and returns a
// database URL pointed at it plus an open store.
func newEventDBStore(t *testing.T) (string, *store.Postgres) {
	t.Helper()
	base := os.Getenv("CRUCIBLE_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("CRUCIBLE_TEST_DATABASE_URL is not set; skipping event content database tests")
	}

	schema := fmt.Sprintf("crucible_api_events_%d", time.Now().UnixNano())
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
	databaseURL := u.String()

	st, err := store.Open(ctx, databaseURL, io.Discard)
	if err != nil {
		t.Fatalf("open event test store: %v", err)
	}
	t.Cleanup(st.Close)
	return databaseURL, st
}

// newAPIEventKey generates a fresh key at run time; no key bytes live in the
// source.
func newAPIEventKey(t *testing.T) *hubkey.PayloadKey {
	t.Helper()
	raw := make([]byte, hubkey.PayloadKeySize)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("generate event key: %v", err)
	}
	key, err := hubkey.NewPayloadKey(raw)
	if err != nil {
		t.Fatalf("NewPayloadKey: %v", err)
	}
	return key
}

func TestEventContentAbsentFromDatabaseAndIndexes(t *testing.T) {
	dbURL, st := newEventDBStore(t)
	ctx := context.Background()
	key := newAPIEventKey(t)
	st.SetEventKey(key)

	token, err := st.CreateInternalMachine(ctx, "laptop", "laptop", time.Now())
	if err != nil {
		t.Fatalf("CreateInternalMachine: %v", err)
	}
	srv := httptest.NewServer(New(Config{Store: st, Key: key, Log: io.Discard}))
	t.Cleanup(srv.Close)

	marker := "MARKER-" + "7f3a"
	email := "someone" + "@" + "example.org"
	account := "account-" + "raw-1"
	device := "device-" + "raw-1"
	secret := "sk-ant-" + "oat01-" + strings.Repeat("k", 12)

	ev := testEvent(time.Now(), event.KindToolEnd, map[string]any{
		"prompt":      "prompt " + marker + " mail " + email + " secret " + secret,
		"tool_output": map[string]any{"stdout": "tool output " + marker},
		marker:        "map key value " + marker,
		"metadata": map[string]any{
			"user_id": fmt.Sprintf(`{"account_uuid":%q,"device_id":%q}`, account, device),
		},
	})
	ev.Target = "curl " + marker + " mailto:" + email
	status, body := postEventsRaw(t, srv.Client(), srv.URL, marshalBatch(t, []event.Event{ev}), "Bearer "+token)
	if status != http.StatusOK {
		t.Fatalf("POST /v1/events status = %d, want 200; body = %q", status, body)
	}

	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect to event test schema: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	forbidden := []string{marker, email, account, device, secret, "[redacted"}
	checkText := func(label, text string) {
		t.Helper()
		for _, value := range forbidden {
			if strings.Contains(text, value) {
				t.Errorf("%s contains %q", label, value)
			}
		}
	}

	// Every column of every row, including content (bytea text is hex).
	rows, err := conn.Query(ctx, `SELECT t::text FROM events t`)
	if err != nil {
		t.Fatalf("select events rows: %v", err)
	}
	rowCount := 0
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			rows.Close()
			t.Fatalf("scan event row: %v", err)
		}
		rowCount++
		checkText("events row", text)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("read event rows: %v", err)
	}
	rows.Close()
	if rowCount != 1 {
		t.Fatalf("events rows = %d, want 1", rowCount)
	}

	// Every column referenced by an index on events must also be free of the
	// marker and email. Collect indexed columns, deduplicated.
	idxRows, err := conn.Query(ctx, `SELECT DISTINCT a.attname
		FROM pg_index i
		JOIN pg_class idx ON idx.oid = i.indexrelid
		JOIN pg_class tbl ON tbl.oid = i.indrelid
		JOIN pg_namespace n ON n.oid = tbl.relnamespace
		JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON true
		JOIN pg_attribute a ON a.attrelid = tbl.oid AND a.attnum = k.attnum
		WHERE tbl.relname = 'events' AND n.nspname = current_schema()`)
	if err != nil {
		t.Fatalf("list event index columns: %v", err)
	}
	var columns []string
	for idxRows.Next() {
		var name string
		if err := idxRows.Scan(&name); err != nil {
			idxRows.Close()
			t.Fatalf("scan index column: %v", err)
		}
		columns = append(columns, name)
	}
	if err := idxRows.Err(); err != nil {
		idxRows.Close()
		t.Fatalf("read index columns: %v", err)
	}
	idxRows.Close()
	if len(columns) == 0 {
		t.Fatal("events table has no indexed columns to inspect")
	}
	for _, column := range columns {
		quoted := pgx.Identifier{column}.Sanitize()
		valueRows, err := conn.Query(ctx, `SELECT COALESCE(`+quoted+`::text, '') FROM events`)
		if err != nil {
			t.Fatalf("select indexed column %s: %v", column, err)
		}
		for valueRows.Next() {
			var text string
			if err := valueRows.Scan(&text); err != nil {
				valueRows.Close()
				t.Fatalf("scan indexed column %s: %v", column, err)
			}
			checkText("indexed column "+column, text)
		}
		if err := valueRows.Err(); err != nil {
			valueRows.Close()
			t.Fatalf("read indexed column %s: %v", column, err)
		}
		valueRows.Close()
	}

	// Replay decrypts the event and shows the marker with pseudonymized email
	// and nothing else raw.
	replayed, err := st.ReplayEvents(ctx, 0, "", "", 10)
	if err != nil {
		t.Fatalf("ReplayEvents: %v", err)
	}
	if len(replayed) != 1 {
		t.Fatalf("ReplayEvents returned %d rows, want 1", len(replayed))
	}
	got := replayed[0].Event
	gotBytes, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal replayed event: %v", err)
	}
	gotText := string(gotBytes)
	if !strings.Contains(gotText, marker) {
		t.Errorf("replayed event lost the marker: %s", gotText)
	}
	if !strings.Contains(gotText, key.PseudonymEmail(email)) {
		t.Errorf("replayed event lacks the email pseudonym: %s", gotText)
	}
	for _, forbidden := range []string{email, account, device, secret} {
		if strings.Contains(gotText, forbidden) {
			t.Errorf("replayed event contains %q: %s", forbidden, gotText)
		}
	}
	if got.Target != "curl "+marker+" mailto:"+key.PseudonymEmail(email) {
		t.Errorf("replayed target = %q", got.Target)
	}
	if _, ok := got.Data[marker]; !ok {
		t.Error("replayed event lost the map key containing the marker")
	}
	prompt, _ := got.Data["prompt"].(string)
	if !strings.Contains(prompt, "[redacted:anthropic]") {
		t.Errorf("prompt = %q, want the secret redacted", prompt)
	}
}

func TestLiveFrameEqualsReplayFrame(t *testing.T) {
	_, st := newEventDBStore(t)
	ctx := context.Background()
	key := newAPIEventKey(t)
	st.SetEventKey(key)
	now := time.Now().UTC()
	cookie := seedAPISession(t, st, now)
	token, err := st.CreateInternalMachine(ctx, "laptop", "laptop", now)
	if err != nil {
		t.Fatalf("CreateInternalMachine: %v", err)
	}
	srv := httptest.NewServer(New(Config{Store: st, Key: key, Log: io.Discard}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/stream"
	dial := func(query string) *websocket.Conn {
		t.Helper()
		dialCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, resp, err := websocket.Dial(dialCtx, wsURL+query, &websocket.DialOptions{
			HTTPHeader: http.Header{"Cookie": []string{cookie.Name + "=" + cookie.Value}},
		})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			t.Fatalf("dial stream %s: %v", query, err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		return conn
	}

	liveConn := dial("")
	marker := "MARKER-" + "7f3a"
	email := "someone" + "@" + "example.org"
	ev := testEvent(now, event.KindPrompt, map[string]any{
		"prompt": "live " + marker + " " + email,
		marker:   "key",
	})
	ev.Target = "target " + marker
	status, body := postEventsRaw(t, srv.Client(), srv.URL, marshalBatch(t, []event.Event{ev}), "Bearer "+token)
	if status != http.StatusOK {
		t.Fatalf("POST /v1/events status = %d, want 200; body = %q", status, body)
	}

	readFrame := func(conn *websocket.Conn) []byte {
		t.Helper()
		readCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		typ, data, err := conn.Read(readCtx)
		if err != nil {
			t.Fatalf("read stream frame: %v", err)
		}
		if typ != websocket.MessageText {
			t.Fatalf("frame type = %v, want text", typ)
		}
		return data
	}
	liveFrame := readFrame(liveConn)

	replayConn := dial("?after=0")
	replayFrame := readFrame(replayConn)
	if !bytes.Equal(liveFrame, replayFrame) {
		t.Errorf("live frame and replay frame differ:\n live: %s\nreplay: %s", liveFrame, replayFrame)
	}
	if !bytes.Contains(liveFrame, []byte(marker)) || bytes.Contains(liveFrame, []byte(email)) {
		t.Errorf("live frame content unexpected: %s", liveFrame)
	}
	if !bytes.Contains(liveFrame, []byte(key.PseudonymEmail(email))) {
		t.Errorf("live frame lacks the email pseudonym: %s", liveFrame)
	}
}

func TestNoKeyRefusesEventsAndReplayButKeepsPairingAndLogin(t *testing.T) {
	dbURL, st := newEventDBStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	cookie := seedAPISession(t, st, now)
	token, err := st.CreateInternalMachine(ctx, "laptop", "laptop", now)
	if err != nil {
		t.Fatalf("CreateInternalMachine: %v", err)
	}
	var logs syncBuffer
	srv := httptest.NewServer(New(Config{Store: st, Key: nil, Log: &logs}))
	t.Cleanup(srv.Close)

	ev := testEvent(now, event.KindPrompt, map[string]any{"prompt": "no key"})
	status, body := postEventsRaw(t, srv.Client(), srv.URL, marshalBatch(t, []event.Event{ev}), "Bearer "+token)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("POST /v1/events without key status = %d, want 503; body = %q", status, body)
	}
	if body != "unavailable" {
		t.Errorf("POST /v1/events without key body = %q, want %q", body, "unavailable")
	}

	// Replay without a key answers 503 as well (before any WebSocket upgrade).
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/stream?after=0", nil)
	if err != nil {
		t.Fatalf("build stream request: %v", err)
	}
	req.Header.Set("Cookie", cookie.Name+"="+cookie.Value)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /v1/stream without key: %v", err)
	}
	streamBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("GET /v1/stream without key status = %d, want 503; body = %q", resp.StatusCode, streamBody)
	}
	if string(streamBody) != "unavailable" {
		t.Errorf("GET /v1/stream without key body = %q, want %q", streamBody, "unavailable")
	}

	// Zero events stored.
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect to event schema: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	var count int
	if err := conn.QueryRow(ctx, `SELECT COUNT(*) FROM events`).Scan(&count); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if count != 0 {
		t.Errorf("events stored without a key = %d, want 0", count)
	}
	_ = conn

	// Pairing still works.
	pairBody := []byte(`{"name":"new-machine","machine":"new-machine"}`)
	pairReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/pair", bytes.NewReader(pairBody))
	if err != nil {
		t.Fatalf("build pair request: %v", err)
	}
	pairReq.Header.Set("Content-Type", "application/json")
	pairResp, err := srv.Client().Do(pairReq)
	if err != nil {
		t.Fatalf("POST /v1/pair: %v", err)
	}
	_, _ = io.Copy(io.Discard, pairResp.Body)
	_ = pairResp.Body.Close()
	if pairResp.StatusCode != http.StatusCreated {
		t.Errorf("POST /v1/pair without key status = %d, want 201", pairResp.StatusCode)
	}

	// Login still works.
	loginBody, err := json.Marshal(map[string]any{
		"username": testAdminUser,
		"password": testAdminPassword,
	})
	if err != nil {
		t.Fatalf("marshal login: %v", err)
	}
	loginReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/auth/login", bytes.NewReader(loginBody))
	if err != nil {
		t.Fatalf("build login request: %v", err)
	}
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp, err := srv.Client().Do(loginReq)
	if err != nil {
		t.Fatalf("POST /v1/auth/login: %v", err)
	}
	_, _ = io.Copy(io.Discard, loginResp.Body)
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusNoContent {
		t.Errorf("POST /v1/auth/login without key status = %d, want 204", loginResp.StatusCode)
	}
}

func TestPseudonymIdempotentAndSharedWithPayloads(t *testing.T) {
	key := newAPIEventKey(t)
	email := "someone" + "@" + "example.org"
	pseudo := key.PseudonymEmail(email)

	// The gateway payload path gives the same pseudonym for the email.
	body, err := json.Marshal(map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "mail " + email},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	_, _, blocks, _, incomplete := gw.SplitRequest(body, key)
	if incomplete || len(blocks) == 0 {
		t.Fatalf("SplitRequest: incomplete=%v blocks=%d", incomplete, len(blocks))
	}
	if !strings.Contains(string(blocks[0].Plain), pseudo) {
		t.Fatalf("payload block does not contain the shared email pseudonym %q: %s", pseudo, blocks[0].Plain)
	}

	// Passing an already pseudonymized email through the API leaves it
	// unchanged, and the raw email maps to the same pseudonym.
	fake := newFakeStore()
	srv := httptest.NewServer(New(Config{Store: fake, Key: key, Log: io.Discard}))
	t.Cleanup(srv.Close)

	account := key.PseudonymAccountID("account-" + "raw-1")
	device := key.PseudonymDeviceID("device-" + "raw-1")
	ev := testEvent(time.Now(), event.KindPrompt, map[string]any{
		"prompt": "raw " + email + " pseudo " + pseudo,
		"metadata": map[string]any{
			"user_id": fmt.Sprintf(`{"account_uuid":%q,"device_id":%q}`, account, device),
		},
	})
	ev.Target = pseudo
	status, reply := postEventsRaw(t, srv.Client(), srv.URL, marshalBatch(t, []event.Event{ev}), "Bearer "+testMachineToken)
	if status != http.StatusOK {
		t.Fatalf("POST /v1/events status = %d, want 200; body = %q", status, reply)
	}
	stored, err := fake.ReplayEvents(context.Background(), 0, "", "", 10)
	if err != nil {
		t.Fatalf("ReplayEvents: %v", err)
	}
	if len(stored) != 1 {
		t.Fatalf("stored events = %d, want 1", len(stored))
	}
	got := stored[0].Event
	wantPrompt := "raw " + pseudo + " pseudo " + pseudo
	if got.Data["prompt"] != wantPrompt {
		t.Errorf("prompt = %q, want %q", got.Data["prompt"], wantPrompt)
	}
	if got.Target != pseudo {
		t.Errorf("target = %q, want unchanged pseudonym %q", got.Target, pseudo)
	}
	metadata := got.Data["metadata"].(map[string]any)
	userID, _ := metadata["user_id"].(string)
	if !strings.Contains(userID, account) || !strings.Contains(userID, device) {
		t.Errorf("metadata.user_id = %q, want existing account/device pseudonyms unchanged", userID)
	}
}
