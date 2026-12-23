package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// postLogin sends a login request body and returns the status, the response
// cookies and the body.
func postLogin(t *testing.T, client *http.Client, baseURL, body string) (int, []*http.Cookie, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/v1/auth/login", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build login request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/auth/login: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read login response: %v", err)
	}
	return resp.StatusCode, resp.Cookies(), data
}

// loginBody builds a login JSON body.
func loginBody(username, password string, remember bool) string {
	data, err := json.Marshal(loginRequest{Username: username, Password: password, Remember: remember}) //nolint:gosec // test fixture, not a real credential.
	if err != nil {
		panic("encode login body: " + err.Error())
	}
	return string(data)
}

func findCookie(cookies []*http.Cookie, name string) *http.Cookie {
	for _, cookie := range cookies {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

func TestLoginSuccessSetsCookieAndMe(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	}))
	t.Cleanup(srv.Close)

	status, cookies, body := postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, testAdminPassword, false))
	if status != http.StatusNoContent {
		t.Fatalf("login status = %d, want 204; body = %q", status, body)
	}
	if len(body) != 0 {
		t.Errorf("login body = %q, want empty", body)
	}

	cookie := findCookie(cookies, sessionCookieName)
	if cookie == nil {
		t.Fatal("login set no session cookie")
	}
	if cookie.Value == "" {
		t.Error("session cookie value is empty")
	}
	if !cookie.HttpOnly {
		t.Error("session cookie is not HttpOnly")
	}
	if cookie.Path != "/" {
		t.Errorf("session cookie Path = %q, want /", cookie.Path)
	}
	if cookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("session cookie SameSite = %v, want Strict", cookie.SameSite)
	}
	if cookie.Secure {
		t.Error("session cookie is Secure over plain HTTP")
	}
	if cookie.MaxAge != int((12 * time.Hour).Seconds()) {
		t.Errorf("session cookie MaxAge = %d, want %d", cookie.MaxAge, int((12 * time.Hour).Seconds()))
	}
	if want := now.Add(12 * time.Hour).Unix(); cookie.Expires.Unix() != want {
		t.Errorf("session cookie Expires = %v, want %v", cookie.Expires, now.Add(12*time.Hour))
	}

	// /v1/auth/me returns the username with the cookie.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/auth/me", nil)
	if err != nil {
		t.Fatalf("build me request: %v", err)
	}
	req.AddCookie(cookie)
	meResp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /v1/auth/me: %v", err)
	}
	defer func() { _ = meResp.Body.Close() }()
	meBody, err := io.ReadAll(meResp.Body)
	if err != nil {
		t.Fatalf("read me response: %v", err)
	}
	if meResp.StatusCode != http.StatusOK {
		t.Fatalf("me status = %d, want 200; body = %q", meResp.StatusCode, meBody)
	}
	var me meResponse
	if err := json.Unmarshal(meBody, &me); err != nil {
		t.Fatalf("decode me body %q: %v", meBody, err)
	}
	if me.Username != testAdminUser {
		t.Errorf("me username = %q, want %q", me.Username, testAdminUser)
	}

	// A missing or unknown cookie is 401.
	if status, _, err := doRequest(srv.Client(), http.MethodGet, srv.URL+"/v1/auth/me"); err != nil || status != http.StatusUnauthorized {
		t.Errorf("me without a cookie = %d (err %v), want 401", status, err)
	}
}

func TestLoginRememberUsesThirtyDays(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard, Now: func() time.Time { return now }}))
	t.Cleanup(srv.Close)

	status, cookies, body := postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, testAdminPassword, true))
	if status != http.StatusNoContent {
		t.Fatalf("login status = %d, want 204; body = %q", status, body)
	}
	cookie := findCookie(cookies, sessionCookieName)
	if cookie == nil {
		t.Fatal("login set no session cookie")
	}
	if cookie.MaxAge != int((30 * 24 * time.Hour).Seconds()) {
		t.Errorf("remember MaxAge = %d, want %d", cookie.MaxAge, int((30 * 24 * time.Hour).Seconds()))
	}
	if want := now.Add(30 * 24 * time.Hour).Unix(); cookie.Expires.Unix() != want {
		t.Errorf("remember Expires = %v, want %v", cookie.Expires, now.Add(30*24*time.Hour))
	}
}

func TestLoginWrongPasswordAndUnknownUserAreIdentical(t *testing.T) {
	fake := newFakeStore()
	logOut := &syncBuffer{}
	srv := httptest.NewServer(New(Config{Store: fake, Log: logOut}))
	t.Cleanup(srv.Close)

	wrongStatus, _, wrongBody := postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, "wrong-password", false))
	unknownStatus, _, unknownBody := postLogin(t, srv.Client(), srv.URL, loginBody("nobody", "wrong-password", false))

	if wrongStatus != http.StatusUnauthorized || unknownStatus != http.StatusUnauthorized {
		t.Fatalf("statuses = %d and %d, want 401", wrongStatus, unknownStatus)
	}
	if string(wrongBody) != string(unknownBody) {
		t.Errorf("wrong-password body %q differs from unknown-user body %q", wrongBody, unknownBody)
	}
	var reply invalidLoginResponse
	if err := json.Unmarshal(wrongBody, &reply); err != nil {
		t.Fatalf("decode 401 body %q: %v", wrongBody, err)
	}
	if reply.Error != "invalid" || reply.AttemptsLeft != loginMaxFailures-1 {
		t.Errorf("401 body = %+v, want error invalid and %d attempts left", reply, loginMaxFailures-1)
	}

	logs := logOut.String()
	if strings.Contains(logs, "wrong-password") {
		t.Errorf("logs contain the password: %q", logs)
	}
	if strings.Contains(logs, "nobody") || strings.Contains(logs, testAdminUser) {
		t.Errorf("logs contain a username: %q", logs)
	}
}

func TestLoginLocksAfterFiveFailures(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	}))
	t.Cleanup(srv.Close)

	for attempt := 1; attempt < loginMaxFailures; attempt++ {
		status, _, body := postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, "wrong", false))
		if status != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401; body = %q", attempt, status, body)
		}
		var reply invalidLoginResponse
		if err := json.Unmarshal(body, &reply); err != nil {
			t.Fatalf("attempt %d decode %q: %v", attempt, body, err)
		}
		if want := loginMaxFailures - attempt; reply.AttemptsLeft != want {
			t.Errorf("attempt %d attempts_left = %d, want %d", attempt, reply.AttemptsLeft, want)
		}
	}

	// The fifth failure locks the login.
	status, _, body := postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, "wrong", false))
	if status != http.StatusTooManyRequests {
		t.Fatalf("fifth failure status = %d, want 429; body = %q", status, body)
	}
	var locked lockedLoginResponse
	if err := json.Unmarshal(body, &locked); err != nil {
		t.Fatalf("decode 429 body %q: %v", body, err)
	}
	if locked.Error != "locked" || locked.RetryAfterS != int(loginLockDuration.Seconds()) {
		t.Errorf("429 body = %+v, want locked with %d seconds", locked, int(loginLockDuration.Seconds()))
	}

	// Even the right password is refused while locked, with seconds left.
	now = now.Add(2 * time.Minute)
	status, _, body = postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, testAdminPassword, false))
	if status != http.StatusTooManyRequests {
		t.Fatalf("locked correct-password status = %d, want 429; body = %q", status, body)
	}
	if err := json.Unmarshal(body, &locked); err != nil {
		t.Fatalf("decode locked body %q: %v", body, err)
	}
	if want := int((3 * time.Minute).Seconds()); locked.RetryAfterS != want {
		t.Errorf("retry_after_s = %d, want %d", locked.RetryAfterS, want)
	}

	// After the lock elapses the login works again.
	now = now.Add(3 * time.Minute)
	status, _, body = postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, testAdminPassword, false))
	if status != http.StatusNoContent {
		t.Fatalf("after unlock status = %d, want 204; body = %q", status, body)
	}
}

func TestLoginSuccessResetsFailureCount(t *testing.T) {
	fake := newFakeStore()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(New(Config{
		Store: fake,
		Log:   io.Discard,
		Now:   func() time.Time { return now },
	}))
	t.Cleanup(srv.Close)

	// Four failures, then a success resets the count.
	for i := 0; i < loginMaxFailures-1; i++ {
		if status, _, body := postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, "wrong", false)); status != http.StatusUnauthorized {
			t.Fatalf("failure %d status = %d, want 401; body = %q", i, status, body)
		}
	}
	if status, _, body := postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, testAdminPassword, false)); status != http.StatusNoContent {
		t.Fatalf("success status = %d, want 204; body = %q", status, body)
	}

	// Four more failures do not lock: the counter started over.
	for i := 0; i < loginMaxFailures-1; i++ {
		if status, _, body := postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, "wrong", false)); status != http.StatusUnauthorized {
			t.Fatalf("post-success failure %d status = %d, want 401; body = %q", i, status, body)
		}
	}
}

func TestLoginUnknownUserStillRunsTheHash(t *testing.T) {
	fake := newFakeStore()

	var (
		mu    sync.Mutex
		calls []string
	)
	spy := func(_, encoded string) (bool, error) {
		mu.Lock()
		calls = append(calls, encoded)
		mu.Unlock()
		return false, nil
	}
	srvHandler := New(Config{Store: fake, Log: io.Discard})
	srvHandler.verifyPassword = spy
	srv := httptest.NewServer(srvHandler)
	t.Cleanup(srv.Close)

	status, _, body := postLogin(t, srv.Client(), srv.URL, loginBody("nobody", "anything", false))
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body = %q", status, body)
	}

	mu.Lock()
	got := append([]string(nil), calls...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("verifyPassword calls = %d, want 1", len(got))
	}
	if got[0] == "" {
		t.Error("the unknown-user path verified against an empty hash")
	}
}

func TestLogoutClearsCookieAndDeletesSession(t *testing.T) {
	fake := newFakeStore()
	srv := httptest.NewServer(New(Config{Store: fake, Log: io.Discard}))
	t.Cleanup(srv.Close)

	loginStatus, loginCookies, body := postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, testAdminPassword, false))
	if loginStatus != http.StatusNoContent {
		t.Fatalf("login status = %d; body = %q", loginStatus, body)
	}
	cookie := findCookie(loginCookies, sessionCookieName)
	if cookie == nil {
		t.Fatal("login set no session cookie")
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/auth/logout", nil)
	if err != nil {
		t.Fatalf("build logout request: %v", err)
	}
	req.AddCookie(cookie)
	req.Header.Set(csrfHeader, csrfValue)
	logoutResp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST /v1/auth/logout: %v", err)
	}
	defer func() { _ = logoutResp.Body.Close() }()
	if logoutResp.StatusCode != http.StatusNoContent {
		t.Fatalf("logout status = %d, want 204", logoutResp.StatusCode)
	}
	cleared := findCookie(logoutResp.Cookies(), sessionCookieName)
	if cleared == nil || cleared.MaxAge >= 0 || cleared.Value != "" {
		t.Errorf("cleared cookie = %+v, want an expired empty cookie", cleared)
	}

	// The old cookie no longer authenticates.
	meReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/auth/me", nil)
	if err != nil {
		t.Fatalf("build me request: %v", err)
	}
	meReq.AddCookie(cookie)
	meResp, err := srv.Client().Do(meReq)
	if err != nil {
		t.Fatalf("GET /v1/auth/me: %v", err)
	}
	defer func() { _ = meResp.Body.Close() }()
	if meResp.StatusCode != http.StatusUnauthorized {
		t.Errorf("me after logout = %d, want 401", meResp.StatusCode)
	}
}

func TestSessionCookieIsSecureOverTLS(t *testing.T) {
	fake := newFakeStore()
	srv := httptest.NewTLSServer(New(Config{Store: fake, Log: io.Discard}))
	t.Cleanup(srv.Close)

	status, cookies, body := postLogin(t, srv.Client(), srv.URL, loginBody(testAdminUser, testAdminPassword, false))
	if status != http.StatusNoContent {
		t.Fatalf("login status = %d; body = %q", status, body)
	}
	cookie := findCookie(cookies, sessionCookieName)
	if cookie == nil {
		t.Fatal("login set no session cookie")
	}
	if !cookie.Secure {
		t.Error("session cookie is not Secure over TLS")
	}
}
