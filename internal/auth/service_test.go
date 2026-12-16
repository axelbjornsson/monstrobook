package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"monstrobook/internal/config"
	"monstrobook/internal/db"
	"monstrobook/internal/db/dbtest"
	"monstrobook/internal/httpx"
	"monstrobook/internal/settings"

	"golang.org/x/crypto/bcrypt"

	"monstrobook/internal/testassert"
)

const (
	listenerID = "f6af59cf-3988-45fe-b0ad-81420a953f9d"
	testSecret = "service-test-secret"
)

// newService builds a Service over a fixture copy in which trial-listener has
// the password "shelf". tune may change the config and the database first.
func newService(t *testing.T, tune func(*config.Config, *db.DB)) (*Service, *db.DB, *http.ServeMux) {
	t.Helper()
	d := dbtest.Fixture(t)
	hash, _ := bcrypt.GenerateFromPassword([]byte("shelf"), 4)
	mustExec(t, d, `UPDATE users SET pash = ? WHERE id = ?`, string(hash), listenerID)
	mustExec(t, d, `DELETE FROM sessions`)
	cfg := config.Config{JWTSecret: testSecret, Source: "test", Auth: config.DefaultAuth()}
	if tune != nil {
		tune(&cfg, d)
	}
	st, err := settings.NewStore(t.Context(), d, func(string) string { return "" }, "")
	testassert.NoError(t, err)
	s, err := New(d, st, nil, cfg)
	testassert.NoError(t, err)
	mux := http.NewServeMux()
	s.Routes(mux)
	return s, d, mux
}

func mustExec(t *testing.T, d *db.DB, query string, args ...any) {
	t.Helper()
	if _, err := d.Exec(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, d *db.DB, query string, args ...any) (n int) {
	t.Helper()
	testassert.NoError(t, d.Get(context.Background(), &n, query, args...))
	return n
}

func send(h http.Handler, method, path, body string, header map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host, r.RemoteAddr = "abs.example", "203.0.113.9:4444"
	for k, v := range header {
		r.Header.Set(k, v)
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// loginTokens logs the listener in asking for the refresh token in the answer.
func loginTokens(t *testing.T, mux http.Handler) (access, refresh string) {
	t.Helper()
	w := send(mux, "POST", "/login", `{"username":"trial-listener","password":"shelf"}`, map[string]string{"x-return-tokens": "true"})
	testassert.RequireStatus(t, w, 200, "login")
	var body struct {
		User struct{ AccessToken, RefreshToken string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.User.RefreshToken == "" {
		t.Fatalf("login answer %s: %v", w.Body, err)
	}
	return body.User.AccessToken, body.User.RefreshToken
}

func refreshWith(mux http.Handler, token string) *httptest.ResponseRecorder {
	return send(mux, "POST", "/auth/refresh", "", map[string]string{"x-refresh-token": token})
}

func TestLoginAnswerAndCookie(t *testing.T) {
	_, _, mux := newService(t, nil)
	w := send(mux, "POST", "/login", `{"username":"TRIAL-LISTENER","password":"shelf"}`, map[string]string{"X-Forwarded-Proto": "http, https"})
	var body struct {
		User struct {
			ID, AccessToken  string
			RefreshToken     *string
			MediaProgress    []json.RawMessage
			Bookmarks        []json.RawMessage
			ItemTagsSelected []string
		}
		UserDefaultLibraryID string
		Source               string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 {
		t.Fatalf("login = %d %s", w.Code, w.Body)
	}
	if body.User.ID != listenerID || body.User.AccessToken == "" || body.User.RefreshToken != nil || len(body.User.Bookmarks) != 2 ||
		body.User.ItemTagsSelected == nil || body.UserDefaultLibraryID == "" || body.Source != "test" {
		t.Fatalf("answer = %s", w.Body)
	}
	cookie := w.Result().Cookies()[0]
	if cookie.Name != "refresh_token" || !cookie.HttpOnly || !cookie.Secure || cookie.Path != "/" || cookie.SameSite != http.SameSiteLaxMode || cookie.MaxAge <= 0 {
		t.Fatalf("cookie = %+v", cookie)
	}
	for _, bad := range []string{`{"username":"trial-listener","password":"nope"}`, `{"username":"nobody","password":"x"}`, `{"username":"","password":""}`, `{`} {
		testassert.RequireStatus(t, send(mux, "POST", "/login", bad, nil), 401, "login %s", bad)
	}
}

func TestLoginRefusedForInactiveAndPasswordlessUsers(t *testing.T) {
	_, d, mux := newService(t, nil)
	mustExec(t, d, `UPDATE users SET isActive = 0 WHERE id = ?`, listenerID)
	testassert.RequireStatus(t,
		send(mux, "POST", "/login", `{"username":"trial-listener","password":"shelf"}`, nil),
		401, "inactive")
	mustExec(t, d, `UPDATE users SET isActive = 1, pash = NULL WHERE id = ?`, listenerID)
	testassert.RequireStatus(t,
		send(mux, "POST", "/login", `{"username":"trial-listener","password":""}`, nil),
		401, "passwordless")
	mustExec(t, d, `UPDATE users SET pash = '' WHERE type = 'root'`)
	testassert.RequireStatus(t,
		send(mux, "POST", "/login", `{"username":"trial-root","password":""}`, nil),
		200, "root without a password")
	testassert.RequireStatus(t,
		send(mux, "POST", "/login", `{"username":"trial-root","password":"x"}`, nil),
		401, "root with a password it does not have")
}

func TestLocalLoginDisabled(t *testing.T) {
	_, _, mux := newService(t, func(_ *config.Config, d *db.DB) {
		mustExec(t, d, `UPDATE settings SET value = json_patch(value, '{"authActiveAuthMethods":["openid"],"authOpenIDIssuerURL":"http://i","authOpenIDAuthorizationURL":"http://i/a","authOpenIDTokenURL":"http://i/t","authOpenIDUserInfoURL":"http://i/u","authOpenIDJwksURL":"http://i/j","authOpenIDClientID":"c","authOpenIDClientSecret":"s"}') WHERE key = 'server-settings'`)
	})
	testassert.RequireStatus(t,
		send(mux, "POST", "/login", `{"username":"trial-listener","password":"shelf"}`, nil),
		401, "login with local auth off")
}

func TestRefreshRotationConvergesAndGraceTokenWorks(t *testing.T) {
	_, d, mux := newService(t, nil)
	_, old := loginTokens(t, mux)
	var wg sync.WaitGroup
	var answers [2]*httptest.ResponseRecorder
	for i := range answers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = refreshWith(mux, old)
		}()
	}
	wg.Wait()
	var tokens [2]string
	for i, w := range answers {
		var body struct{ User struct{ RefreshToken string } }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("refresh %d = %d %s", i, w.Code, w.Body)
		}
		tokens[i] = body.User.RefreshToken
	}
	if tokens[0] == "" || tokens[0] != tokens[1] || tokens[0] == old {
		t.Fatalf("rotation did not converge: %q %q (old %q)", tokens[0], tokens[1], old)
	}
	if n := count(t, d, `SELECT COUNT(*) FROM sessions WHERE lastRefreshToken = ?`, old); n != 1 {
		t.Fatalf("old token is the grace token of %d sessions", n)
	}
	// The cookie of a refresh without the header carries the new token and the answer does not.
	w := send(mux, "POST", "/auth/refresh", "", nil, &http.Cookie{Name: "refresh_token", Value: tokens[0]})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"refreshToken":null`) || w.Result().Cookies()[0].Name != "refresh_token" {
		t.Fatalf("cookie refresh = %d %s", w.Code, w.Body)
	}
	// After the grace period the old token is dead.
	mustExec(t, d, `UPDATE sessions SET lastRefreshTokenExpiresAt = '2020-01-01 00:00:00.000 +00:00'`)
	testassert.RequireStatus(t, refreshWith(mux, old), 401, "expired grace token")
}

func TestRefreshFailsClosed(t *testing.T) {
	s, d, mux := newService(t, nil)
	access, refresh := loginTokens(t, mux)
	expired, _ := s.sessionToken(typeRefresh, listenerID, "trial-listener", -time.Hour)
	for name, w := range map[string]*httptest.ResponseRecorder{
		"none":           send(mux, "POST", "/auth/refresh", "", nil),
		"garbage":        refreshWith(mux, "garbage"),
		"access token":   refreshWith(mux, access),
		"expired token":  refreshWith(mux, expired),
		"unknown (live)": refreshWith(mux, mustRefreshToken(t, s, "no-such-user")),
	} {
		testassert.CheckStatus(t, w, 401, "%s", name)
	}
	mustExec(t, d, `UPDATE sessions SET expiresAt = '2020-01-01 00:00:00.000 +00:00'`)
	if w := refreshWith(mux, refresh); w.Code != 401 || count(t, d, `SELECT COUNT(*) FROM sessions`) != 0 {
		t.Fatalf("session expired in the database = %d, sessions left %d", w.Code, count(t, d, `SELECT COUNT(*) FROM sessions`))
	}
	_, refresh = loginTokens(t, mux)
	mustExec(t, d, `UPDATE users SET isActive = 0 WHERE id = ?`, listenerID)
	testassert.RequireStatus(t, refreshWith(mux, refresh), 401, "inactive user")
}

func mustRefreshToken(t *testing.T, s *Service, userID string) string {
	t.Helper()
	token, err := s.sessionToken(typeRefresh, userID, "x", time.Hour)
	testassert.NoError(t, err)
	return token
}

func TestLogoutRevokesTheSession(t *testing.T) {
	_, d, mux := newService(t, nil)
	_, first := loginTokens(t, mux)
	_, second := loginTokens(t, mux)
	w := send(mux, "POST", "/logout", "", map[string]string{"x-refresh-token": first})
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"redirect_url":null}` || count(t, d, `SELECT COUNT(*) FROM sessions`) != 1 {
		t.Fatalf("logout = %d %s", w.Code, w.Body)
	}
	testassert.RequireStatus(t, refreshWith(mux, first), 401, "revoked token refreshed")
	send(mux, "POST", "/logout?allDevices=1", "", nil, &http.Cookie{Name: "refresh_token", Value: second})
	if n := count(t, d, `SELECT COUNT(*) FROM sessions`); n != 0 {
		t.Fatalf("allDevices left %d sessions", n)
	}
	testassert.RequireStatus(t, send(mux, "POST", "/logout", "", nil), 200, "logout without a session")
}

func TestAuthenticate(t *testing.T) {
	s, d, mux := newService(t, nil)
	access, refresh := loginTokens(t, mux)
	user, _ := s.userByID(t.Context(), listenerID)
	legacy, _ := s.legacyToken(listenerID, db.Val(user.Username))
	check := func(label, token string, want bool) {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/me", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		p, err := s.Authenticate(r)
		if (err == nil) != want || (err == nil && p.ID != listenerID) {
			t.Errorf("%s: principal %v, err %v, want ok=%v", label, p, err, want)
		}
	}
	check("access token", access, true)
	check("legacy users.token", legacy, true)
	check("refresh token", refresh, false)
	check("garbage", "garbage", false)
	r := httptest.NewRequest("GET", "/api/me?token="+access, nil)
	if p, err := s.Authenticate(r); err != nil || p.ID != listenerID {
		t.Fatalf("?token= = %v, %v", p, err)
	}
	// Tokens minted before the id migration carry the old id.
	mustExec(t, d, `UPDATE users SET extraData = '{"oldUserId":"old-1"}' WHERE id = ?`, listenerID)
	old, _ := s.legacyToken("old-1", "x")
	check("old user id", old, true)
	mustExec(t, d, `UPDATE users SET isActive = 0 WHERE id = ?`, listenerID)
	check("inactive user", access, false)
	// The middleware answers 401 without a principal and passes one with.
	handler := s.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if User(r.Context()) == nil {
			t.Error("no principal in the context")
		}
	}))
	testassert.RequireStatus(t, send(handler, "GET", "/x", "", nil), 401, "middleware without a token")
}

func TestAPIKeyLifecycle(t *testing.T) {
	s, _, _ := newService(t, nil)
	ctx := t.Context()
	key, token, err := s.CreateAPIKey(ctx, "ci", listenerID, listenerID, 0, true)
	testassert.NoError(t, err)
	authenticate := func() error {
		r := httptest.NewRequest("GET", "/api/me", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		_, err := s.Authenticate(r)
		return err
	}
	if err := authenticate(); err != nil {
		t.Fatalf("new key: %v", err)
	}
	inactive := false
	testassert.NoError(t, s.UpdateAPIKey(ctx, key.ID, listenerID, &inactive))
	if authenticate() == nil {
		t.Fatal("deactivated key authenticates")
	}
	active := true
	_ = s.UpdateAPIKey(ctx, key.ID, listenerID, &active)
	mustExec(t, s.db, `UPDATE apiKeys SET expiresAt = '2020-01-01 00:00:00.000 +00:00' WHERE id = ?`, key.ID)
	if authenticate() == nil {
		t.Fatal("expired key authenticates")
	}
	mustExec(t, s.db, `UPDATE apiKeys SET expiresAt = NULL WHERE id = ?`, key.ID)
	mustExec(t, s.db, `UPDATE users SET isActive = 0 WHERE id = ?`, listenerID)
	if authenticate() == nil {
		t.Fatal("key of an inactive user authenticates")
	}
	mustExec(t, s.db, `UPDATE users SET isActive = 1 WHERE id = ?`, listenerID)
	if deleted, err := s.DeleteAPIKey(ctx, key.ID); err != nil || !deleted || authenticate() == nil {
		t.Fatalf("deleted key: deleted=%v err=%v", deleted, err)
	}
}

func TestInitCreatesOneRoot(t *testing.T) {
	_, d, mux := newService(t, func(_ *config.Config, d *db.DB) {
		mustExec(t, d, `UPDATE playbackSessions SET userId = NULL`)
		mustExec(t, d, `DELETE FROM mediaProgresses`)
		mustExec(t, d, `DELETE FROM sessions`)
		mustExec(t, d, `DELETE FROM users`)
	})
	body := `{"newRoot":{"username":"boss","password":"pw"}}`
	if w := send(mux, "POST", "/init", body, nil); w.Code != 200 || count(t, d, `SELECT COUNT(*) FROM users WHERE type = 'root' AND username = 'boss'`) != 1 {
		t.Fatalf("init = %d", w.Code)
	}
	testassert.RequireStatus(t,
		send(mux, "POST", "/login", `{"username":"boss","password":"pw"}`, nil),
		200, "login as the new root")
	testassert.RequireStatus(t, send(mux, "POST", "/init", body, nil), 500, "second init")
}

func TestChangePasswordAndInvalidateSessions(t *testing.T) {
	s, d, mux := newService(t, nil)
	ctx := t.Context()
	_, current := loginTokens(t, mux)
	loginTokens(t, mux)
	if err := s.ChangePassword(ctx, listenerID, "wrong", "new"); err == nil || err.Error() != "Invalid password" {
		t.Fatalf("wrong current password: %v", err)
	}
	if err := s.ChangePassword(ctx, listenerID, "shelf", ""); err == nil {
		t.Fatal("a non-root user may not have an empty password")
	}
	testassert.NoError(t, s.ChangePassword(ctx, listenerID, "shelf", "new-shelf"))
	testassert.RequireStatus(t,
		send(mux, "POST", "/login", `{"username":"trial-listener","password":"new-shelf"}`, nil),
		200, "login with the new password")
	mustExec(t, d, `DELETE FROM sessions WHERE refreshToken NOT IN (?) AND userId = ?`, current, listenerID)
	access, refresh, err := s.InvalidateUserSessions(ctx, listenerID, current)
	if err != nil || access == "" || refresh == "" || refresh == current || count(t, d, `SELECT COUNT(*) FROM sessions`) != 1 {
		t.Fatalf("rotated %q %q %v", access, refresh, err)
	}
	if count(t, d, `SELECT COUNT(*) FROM sessions WHERE lastRefreshToken IS NULL AND lastRefreshTokenExpiresAt IS NULL`) != 1 {
		t.Fatal("InvalidateUserSessions must clear grace columns to NULL")
	}
	if access, refresh, err = s.InvalidateUserSessions(ctx, listenerID, "unknown"); err != nil || access != "" || refresh != "" || count(t, d, `SELECT COUNT(*) FROM sessions`) != 0 {
		t.Fatalf("unknown token must drop every session: %q %q %v", access, refresh, err)
	}
}

func TestRateLimit(t *testing.T) {
	_, _, mux := newService(t, func(c *config.Config, _ *db.DB) { c.Auth.RateMax, c.Auth.RateWindow = 3, time.Hour })
	attempt := func(ip, body string) int {
		r := httptest.NewRequest("POST", "/login", strings.NewReader(body))
		r.RemoteAddr = ip + ":1"
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code == 429 && !strings.Contains(w.Body.String(), config.DefaultAuth().RateMessage) {
			t.Fatalf("429 body = %s", w.Body)
		}
		return w.Code
	}
	const good, bad = `{"username":"trial-listener","password":"shelf"}`, `{"username":"nobody","password":"x"}`
	// Successful logins cost nothing.
	for i := range 5 {
		if code := attempt("10.0.0.1", good); code != 200 {
			t.Fatalf("good login %d = %d", i, code)
		}
	}
	for i := range 3 {
		if code := attempt("10.0.0.1", bad); code != 401 {
			t.Fatalf("attempt %d = %d", i, code)
		}
	}
	if code := attempt("10.0.0.1", bad); code != 429 {
		t.Fatalf("fourth attempt = %d, want 429", code)
	}
	// One server-wide bucket: another client, even with the right password, is limited too.
	if code := attempt("10.0.0.2", good); code != 429 {
		t.Fatalf("another client = %d, want 429", code)
	}
	// Refresh is no longer limited.
	r := httptest.NewRequest("POST", "/auth/refresh", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code == 429 {
		t.Fatal("refresh is rate limited")
	}
	l := newLimiter(0, time.Minute)
	for range 100 {
		l.fail("x")
	}
	if l.blocked("x") {
		t.Fatal("disabled limiter refused")
	}
}

func TestPasswordChangeLimitIsPerUser(t *testing.T) {
	s, _, _ := newService(t, func(c *config.Config, _ *db.DB) { c.Auth.RateMax, c.Auth.RateWindow = 2, time.Hour })
	fail := s.LimitPasswordChange(func(http.ResponseWriter, *http.Request, *Principal) error {
		return errBadPassword
	})
	call := func(id string) int {
		w := httptest.NewRecorder()
		httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
			return fail(w, r, &Principal{User: db.User{ID: id}})
		}).ServeHTTP(w, httptest.NewRequest("PATCH", "/api/me/password", nil))
		return w.Code
	}
	for range 2 {
		if code := call("a"); code != 400 {
			t.Fatalf("failure = %d", code)
		}
	}
	if code := call("a"); code != 429 {
		t.Fatalf("third failure = %d, want 429", code)
	}
	if code := call("b"); code != 400 {
		t.Fatalf("another user = %d, want 400", code)
	}
}

func TestLimiterForgetsIdleClients(t *testing.T) {
	l := newLimiter(4, 50*time.Millisecond)
	for _, key := range []string{"a", "b", "c"} {
		l.fail(key)
	}
	time.Sleep(120 * time.Millisecond)
	l.fail("d")
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.clients) != 1 {
		t.Fatalf("tracked %d buckets, want 1", len(l.clients))
	}
}

func TestTokenSecretIsGeneratedAndStored(t *testing.T) {
	d := dbtest.Fixture(t)
	mustExec(t, d, `UPDATE settings SET value = json_remove(value, '$.tokenSecret') WHERE key = 'server-settings'`)
	st, err := settings.NewStore(t.Context(), d, func(string) string { return "" }, "")
	testassert.NoError(t, err)
	s, err := New(d, st, nil, config.Config{})
	if err != nil || len(s.secret) == 0 || string(st.Server().TokenSecret) != string(s.secret) {
		t.Fatalf("secret %q err %v stored %q", s.secret, err, st.Server().TokenSecret)
	}
	// A second start reuses the secret and leaves the settings row untouched.
	type row struct {
		Value     string `db:"value"`
		UpdatedAt string `db:"updatedAt"`
	}
	var before, after row
	testassert.NoError(t, d.Get(t.Context(), &before, "SELECT value, updatedAt FROM settings WHERE `key` = 'server-settings'"))
	mustExec(t, d, "UPDATE settings SET updatedAt = '2000-01-01 00:00:00.000 +00:00' WHERE `key` = 'server-settings'")
	again, err := New(d, st, nil, config.Config{})
	if err != nil || string(again.secret) != string(s.secret) {
		t.Fatal("the stored secret was not reused")
	}
	testassert.NoError(t, d.Get(t.Context(), &after, "SELECT value, updatedAt FROM settings WHERE `key` = 'server-settings'"))
	if after.Value != before.Value || after.UpdatedAt != "2000-01-01 00:00:00.000 +00:00" {
		t.Fatalf("starting with a stored secret rewrote the settings row")
	}
}

func TestSessionsListAndDelete(t *testing.T) {
	s, _, mux := newService(t, nil)
	loginTokens(t, mux)
	loginTokens(t, mux)
	total, sessions, err := s.Sessions(t.Context(), listenerID, 0, 1)
	if err != nil || total < 2 || len(sessions) != 1 {
		t.Fatalf("total %d page %d err %v", total, len(sessions), err)
	}
	if ok, err := s.DeleteSession(t.Context(), listenerID, sessions[0].ID); err != nil || !ok {
		t.Fatalf("delete: %v %v", ok, err)
	}
	if ok, _ := s.DeleteSession(t.Context(), "someone else", sessions[0].ID); ok {
		t.Fatal("deleted a session twice")
	}
}

func TestCleanupExpiredSessions(t *testing.T) {
	s, d, mux := newService(t, nil)
	mustExec(t, d, `DELETE FROM sessions`)
	loginTokens(t, mux)
	mustExec(t, d, `UPDATE sessions SET expiresAt = '2020-01-01 00:00:00.000 +00:00'`)
	loginTokens(t, mux)

	deleted, err := s.CleanupExpiredSessions(t.Context())
	testassert.NoError(t, err)
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	if remaining := count(t, d, `SELECT COUNT(*) FROM sessions`); remaining != 1 {
		t.Fatalf("remaining = %d, want 1", remaining)
	}
}

func TestDeactivateExpiredAPIKeys(t *testing.T) {
	s, d, _ := newService(t, nil)
	ctx := t.Context()

	expiredActive, _, err := s.CreateAPIKey(ctx, "expired-active", listenerID, listenerID, time.Hour, true)
	testassert.NoError(t, err)
	futureActive, _, err := s.CreateAPIKey(ctx, "future-active", listenerID, listenerID, 24*time.Hour, true)
	testassert.NoError(t, err)
	neverExpires, _, err := s.CreateAPIKey(ctx, "never-expires", listenerID, listenerID, 0, true)
	testassert.NoError(t, err)
	expiredInactive, _, err := s.CreateAPIKey(ctx, "expired-inactive", listenerID, listenerID, time.Hour, false)
	testassert.NoError(t, err)

	oldTime := "2020-01-01 00:00:00.000 +00:00"
	mustExec(t, d, `UPDATE apiKeys SET expiresAt = ?, updatedAt = ? WHERE id IN (?, ?)`, oldTime, oldTime, expiredActive.ID, expiredInactive.ID)

	deactivated, err := s.DeactivateExpiredAPIKeys(ctx)
	testassert.NoError(t, err)
	if deactivated != 1 {
		t.Fatalf("deactivated = %d, want 1", deactivated)
	}

	gotExpiredActive, err := s.APIKey(ctx, expiredActive.ID)
	if err != nil || bool(gotExpiredActive.IsActive) || gotExpiredActive.UpdatedAt.IsZero() {
		t.Fatalf("expiredActive = %+v, err=%v", gotExpiredActive, err)
	}
	if gotExpiredActive.UpdatedAt.Year() == 2020 {
		t.Fatalf("expiredActive.UpdatedAt was not updated: %v", gotExpiredActive.UpdatedAt)
	}

	gotFuture, err := s.APIKey(ctx, futureActive.ID)
	if err != nil || !bool(gotFuture.IsActive) {
		t.Fatalf("futureActive = %+v, err=%v", gotFuture, err)
	}

	gotNever, err := s.APIKey(ctx, neverExpires.ID)
	if err != nil || !bool(gotNever.IsActive) {
		t.Fatalf("neverExpires = %+v, err=%v", gotNever, err)
	}

	gotExpiredInactive, err := s.APIKey(ctx, expiredInactive.ID)
	if err != nil || bool(gotExpiredInactive.IsActive) || gotExpiredInactive.UpdatedAt.Year() != 2020 {
		t.Fatalf("expiredInactive = %+v, err=%v", gotExpiredInactive, err)
	}

	// Second call finds nothing left to deactivate.
	again, err := s.DeactivateExpiredAPIKeys(ctx)
	if err != nil || again != 0 {
		t.Fatalf("second call = (%d, %v), want (0, nil)", again, err)
	}
}

func TestRateLimiterCapsClients(t *testing.T) {
	l := newLimiter(5, 10*time.Minute)
	l.mu.Lock()
	initialSwept := l.swept
	l.mu.Unlock()

	for i := range maxLimiterClients {
		key := fmt.Sprintf("user-%d", i)
		if l.fail(key); l.blocked(key) {
			t.Fatalf("key %d unexpectedly blocked", i)
		}
	}
	// Make user-0 more recently seen than user-1 so user-1 is the oldest-idle entry.
	if l.blocked("user-0") {
		t.Fatal("existing key user-0 unexpectedly blocked")
	}
	if l.blocked("overflow") {
		t.Fatal("expected a new key to be tracked after evicting the oldest-idle entry")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.clients) != maxLimiterClients {
		t.Fatalf("clients map size = %d, want %d", len(l.clients), maxLimiterClients)
	}
	if _, ok := l.clients["user-1"]; ok {
		t.Fatal("expected oldest-idle key user-1 to be evicted")
	}
	if _, ok := l.clients["user-0"]; !ok {
		t.Fatal("expected recently seen key user-0 to be retained")
	}
	if _, ok := l.clients["overflow"]; !ok {
		t.Fatal("expected new key overflow to be present")
	}
	if !l.swept.Equal(initialSwept) {
		t.Fatalf("full sweep ran prematurely at capacity before sweepInterval elapsed")
	}
}

func TestLogoutRevokesGraceToken(t *testing.T) {
	_, d, mux := newService(t, nil)
	_, oldToken := loginTokens(t, mux)
	w := refreshWith(mux, oldToken)
	testassert.RequireStatus(t, w, 200, "refresh")
	var body struct{ User struct{ RefreshToken string } }
	testassert.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	newToken := body.User.RefreshToken

	// Single-device logout using the grace token must delete the session.
	out := send(mux, "POST", "/logout", "", map[string]string{"x-refresh-token": oldToken})
	testassert.RequireStatus(t, out, 200, "logout")
	if n := count(t, d, `SELECT COUNT(*) FROM sessions`); n != 0 {
		t.Fatalf("sessions left = %d, want 0", n)
	}
	testassert.RequireStatus(t, refreshWith(mux, newToken), 401, "new token refreshed after grace logout")
	testassert.RequireStatus(t, refreshWith(mux, oldToken), 401, "grace token refreshed after grace logout")
}

func TestInvalidateUserSessionsExpiryAndRotateWithoutGrace(t *testing.T) {
	t.Run("expired session is deleted and returns empty tokens", func(t *testing.T) {
		s, d, mux := newService(t, nil)
		_, cur := loginTokens(t, mux)
		mustExec(t, d, `UPDATE sessions SET expiresAt = '2020-01-01 00:00:00.000 +00:00'`)
		access, refresh, err := s.InvalidateUserSessions(t.Context(), listenerID, cur)
		if err != nil || access != "" || refresh != "" {
			t.Fatalf("got (%q, %q, %v), want empty tokens and nil err", access, refresh, err)
		}
		if n := count(t, d, `SELECT COUNT(*) FROM sessions`); n != 0 {
			t.Fatalf("sessions left = %d, want 0", n)
		}
	})

	t.Run("expired grace token is deleted and returns empty tokens", func(t *testing.T) {
		s, d, mux := newService(t, nil)
		_, old := loginTokens(t, mux)
		testassert.RequireStatus(t, refreshWith(mux, old), 200, "refresh")
		mustExec(t, d, `UPDATE sessions SET lastRefreshTokenExpiresAt = '2020-01-01 00:00:00.000 +00:00'`)
		access, refresh, err := s.InvalidateUserSessions(t.Context(), listenerID, old)
		if err != nil || access != "" || refresh != "" {
			t.Fatalf("got (%q, %q, %v), want empty tokens and nil err", access, refresh, err)
		}
		if n := count(t, d, `SELECT COUNT(*) FROM sessions`); n != 0 {
			t.Fatalf("sessions left = %d, want 0", n)
		}
	})

	t.Run("unexpired grace token rotates without grace", func(t *testing.T) {
		s, d, mux := newService(t, nil)
		_, old := loginTokens(t, mux)
		testassert.RequireStatus(t, refreshWith(mux, old), 200, "refresh")
		_, other := loginTokens(t, mux)
		access, refresh, err := s.InvalidateUserSessions(t.Context(), listenerID, old)
		if err != nil || access == "" || refresh == "" || refresh == old || refresh == other {
			t.Fatalf("got (%q, %q, %v)", access, refresh, err)
		}
		if n := count(t, d, `SELECT COUNT(*) FROM sessions WHERE lastRefreshToken IS NULL AND lastRefreshTokenExpiresAt IS NULL`); n != 1 {
			t.Fatalf("expected 1 session with cleared grace columns, got %d", n)
		}
	})

	t.Run("rotateWithoutGrace does not fall back on deleted or expired session", func(t *testing.T) {
		s, d, mux := newService(t, nil)
		_, cur := loginTokens(t, mux)
		sess, err := s.sessionByToken(t.Context(), cur)
		testassert.NoError(t, err)
		mustExec(t, d, `DELETE FROM sessions WHERE id = ?`, sess.ID)
		if _, _, err := s.rotateWithoutGrace(t.Context(), sess); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("deleted session rotateWithoutGrace err = %v, want sql.ErrNoRows", err)
		}
	})
}

func TestRefreshReturns401WhenSessionConcurrentlyLoggedOut(t *testing.T) {
	s, d, mux := newService(t, func(c *config.Config, _ *db.DB) { c.Auth.RateMax = 0 })
	_, cur := loginTokens(t, mux)
	sess, err := s.sessionByToken(t.Context(), cur)
	testassert.NoError(t, err)
	// Simulate concurrent logout deleting the session before rotate executes.
	mustExec(t, d, `DELETE FROM sessions WHERE id = ?`, sess.ID)
	if _, _, err := s.rotate(t.Context(), sess); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("rotate on deleted session err = %v, want sql.ErrNoRows", err)
	}

	// Race refresh (both primary and grace) against logout; never 500.
	for range 10 {
		_, tok := loginTokens(t, mux)
		w := refreshWith(mux, tok)
		testassert.RequireStatus(t, w, 200, "setup refresh")
		var body struct{ User struct{ RefreshToken string } }
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		curTok := body.User.RefreshToken

		var wg sync.WaitGroup
		results := make(chan int, 3)
		wg.Add(3)
		go func() {
			defer wg.Done()
			results <- send(mux, "POST", "/logout", "", map[string]string{"x-refresh-token": curTok}).Code
		}()
		go func() {
			defer wg.Done()
			results <- refreshWith(mux, curTok).Code
		}()
		go func() {
			defer wg.Done()
			results <- refreshWith(mux, tok).Code // grace token
		}()
		wg.Wait()
		close(results)
		for code := range results {
			if code != 200 && code != 401 {
				t.Fatalf("concurrent refresh/logout returned %d (want 200 or 401)", code)
			}
		}
	}
}

// Requests that run at the same time cannot all pass on the last failure left:
// each one takes a failure before its handler runs (upstream counts first).
func TestLimiterCountsConcurrentFailures(t *testing.T) {
	l := newLimiter(3, time.Hour)
	release := make(chan struct{})
	var started sync.WaitGroup
	var ran atomic.Int32
	slowFailure := func(w http.ResponseWriter, _ *http.Request) error {
		if ran.Add(1) <= 3 { // the old limiter let more through; count them, do not panic
			started.Done()
		}
		<-release
		return httpx.BadRequest("bad")
	}
	codes := make(chan int, 10)
	var done sync.WaitGroup
	started.Add(3)
	for range 10 {
		done.Add(1)
		go func() {
			defer done.Done()
			w := httptest.NewRecorder()
			httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
				return l.limit(w, r, "k", "Too many", slowFailure)
			}).ServeHTTP(w, httptest.NewRequest("POST", "/login", nil))
			codes <- w.Code
		}()
	}
	started.Wait()
	time.Sleep(50 * time.Millisecond) // let the other seven reach the limiter
	close(release)
	done.Wait()
	close(codes)
	limited := 0
	for code := range codes {
		if code == 429 {
			limited++
		}
	}
	if got := ran.Load(); got != 3 || limited != 7 {
		t.Fatalf("handlers ran %d times with %d answered 429, want 3 and 7", got, limited)
	}
}

// A successful request gives its failure back, so it never uses up the limit.
func TestLimiterRefundsSuccess(t *testing.T) {
	l := newLimiter(2, time.Hour)
	ok := func(w http.ResponseWriter, _ *http.Request) error { return httpx.Status(w, http.StatusOK) }
	for i := range 10 {
		w := httptest.NewRecorder()
		httpx.Handler(func(w http.ResponseWriter, r *http.Request) error {
			return l.limit(w, r, "k", "Too many", ok)
		}).ServeHTTP(w, httptest.NewRequest("POST", "/login", nil))
		if w.Code != 200 {
			t.Fatalf("success %d = %d, want 200", i, w.Code)
		}
	}
}
