//go:build e2e

// Shared helpers for the benchmark files in this package. They mirror the
// end-to-end test helpers but take testing.TB so a benchmark can use them.

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/avislash/crucible/internal/server/store"
)

const benchFixturePath = "../../testdata/gw/claude-code-2.1.332/03-post-v1_messages.json"

// benchLoadFixture reads the sanitized capture replayed by the fake upstream.
func benchLoadFixture(tb testing.TB) fixture {
	tb.Helper()
	data, err := os.ReadFile(benchFixturePath) //nolint:gosec // fixed testdata path
	if err != nil {
		tb.Fatalf("read fixture: %v", err)
	}
	var f fixture
	if err := json.Unmarshal(data, &f); err != nil {
		tb.Fatalf("decode fixture: %v", err)
	}
	if f.ResponseSSE == "" || f.Status == 0 {
		tb.Fatalf("fixture has no response")
	}
	return f
}

// benchRandHex returns n random bytes as lowercase hex.
func benchRandHex(tb testing.TB, n int) string {
	tb.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		tb.Fatalf("read random bytes: %v", err)
	}
	return hex.EncodeToString(buf)
}

// benchDB opens a Postgres store in a fresh schema and returns it with the
// schema-scoped database URL. The schema is dropped at cleanup.
func benchDB(tb testing.TB) (*store.Postgres, string) {
	tb.Helper()
	baseURL := strings.TrimSpace(os.Getenv("CRUCIBLE_TEST_DATABASE_URL"))
	if baseURL == "" {
		tb.Skip("CRUCIBLE_TEST_DATABASE_URL is not set; skipping benchmark")
	}
	schema := fmt.Sprintf("crucible_bench_%d_%s", time.Now().UnixNano(), benchRandHex(tb, 4))
	benchCreateSchema(tb, baseURL, schema)
	tb.Cleanup(func() { benchDropSchema(tb, baseURL, schema) })

	dbURL := benchWithSearchPath(tb, baseURL, schema)
	st, err := store.Open(context.Background(), dbURL, io.Discard)
	if err != nil {
		tb.Fatalf("store.Open: %v", err)
	}
	tb.Cleanup(st.Close)
	return st, dbURL
}

func benchCreateSchema(tb testing.TB, baseURL, schema string) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, baseURL)
	if err != nil {
		tb.Fatalf("connect to test database: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		tb.Fatalf("create test schema: %v", err)
	}
}

func benchDropSchema(tb testing.TB, baseURL, schema string) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, baseURL)
	if err != nil {
		tb.Logf("drop test schema: connect: %v", err)
		return
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
		tb.Logf("drop test schema: %v", err)
	}
}

func benchWithSearchPath(tb testing.TB, baseURL, schema string) string {
	tb.Helper()
	u, err := url.Parse(baseURL)
	if err != nil {
		tb.Fatalf("parse CRUCIBLE_TEST_DATABASE_URL: %v", err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// benchHTTPClient returns a client with no redirects and a timeout generous
// enough for the two-second streaming fixture.
func benchHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: noProxyTransport(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// benchPercentile returns the nearest-rank percentile of d.
func benchPercentile(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), d...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func benchMean(d []time.Duration) time.Duration {
	if len(d) == 0 {
		return 0
	}
	var total time.Duration
	for _, v := range d {
		total += v
	}
	return total / time.Duration(len(d))
}

// benchLogLatency logs median, p99 and mean for one measured series.
func benchLogLatency(tb testing.TB, label string, d []time.Duration) {
	tb.Helper()
	tb.Logf("%s: median=%v p99=%v mean=%v n=%d",
		label, benchPercentile(d, 0.50), benchPercentile(d, 0.99), benchMean(d), len(d))
}
