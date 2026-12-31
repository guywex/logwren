package auth

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var testCreds = Credentials{Password: "correct horse battery", IngestKey: "ingest-key-ingest-key"}

func newTest(t *testing.T, trustProxy bool) (*Auth, http.Handler, *time.Time) {
	t.Helper()
	return open(t, testCreds, t.TempDir(), trustProxy)
}

func open(t *testing.T, creds Credentials, dir string, trustProxy bool) (*Auth, http.Handler, *time.Time) {
	t.Helper()
	a, err := New(creds, dir, func(*http.Request) bool { return trustProxy })
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux := http.NewServeMux()
	a.Register(mux)
	mux.Handle("GET /read", a.RequireUser(ok))
	mux.Handle("POST /write", a.RequireIngestKey(ok))
	return a, mux, &now
}

type option func(*http.Request)

func bearer(token string) option {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}
func header(k, v string) option { return func(r *http.Request) { r.Header.Add(k, v) } }
func from(addr string) option   { return func(r *http.Request) { r.RemoteAddr = addr } }
func cookie(c *http.Cookie) option {
	return func(r *http.Request) { r.AddCookie(c) }
}

func send(h http.Handler, method, path, body string, opts ...option) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for _, opt := range opts {
		opt(r)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func login(t *testing.T, h http.Handler, opts ...option) *http.Cookie {
	t.Helper()
	return loginWith(t, h, testCreds.Password, opts...)
}

func loginWith(t *testing.T, h http.Handler, password string, opts ...option) *http.Cookie {
	t.Helper()
	rec := send(h, "POST", "/v1/login", `{"password":"`+password+`"}`, opts...)
	cookies := rec.Result().Cookies()
	if rec.Code != 200 || len(cookies) != 1 {
		t.Fatalf("login: status %d, %d cookies", rec.Code, len(cookies))
	}
	return cookies[0]
}

func TestBearerTokens(t *testing.T) {
	_, h, _ := newTest(t, false)
	for _, tc := range []struct {
		method, path, authorization string
		want                        int
	}{
		{"GET", "/read", "", 401},
		{"GET", "/read", "Bearer", 401},
		{"GET", "/read", "Bearer ", 401},
		{"GET", "/read", "Bearer wrong", 401},
		{"GET", "/read", "Basic " + testCreds.Password, 401},
		{"GET", "/read", "Bearer " + testCreds.IngestKey, 403}, // writes only
		{"GET", "/read", "bearer " + testCreds.Password, 204},
		{"POST", "/write", "", 401},
		{"POST", "/write", "Bearer " + testCreds.Password, 401},
		{"POST", "/write", "Bearer " + testCreds.IngestKey, 204},
	} {
		if rec := send(h, tc.method, tc.path, "", header("Authorization", tc.authorization)); rec.Code != tc.want {
			t.Errorf("%s %s with %q: status %d, want %d", tc.method, tc.path, tc.authorization, rec.Code, tc.want)
		}
	}
}

func TestSession(t *testing.T) {
	_, h, now := newTest(t, false)
	c := login(t, h)
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Secure || c.Path != "/" {
		t.Errorf("cookie = %+v", c)
	}
	if !login(t, h, header("X-Forwarded-Proto", "https")).Secure {
		t.Error("the cookie is not secure behind HTTPS")
	}
	if rec := send(h, "GET", "/read", "", cookie(c)); rec.Code != 204 {
		t.Errorf("with a session: status %d", rec.Code)
	}
	if rec := send(h, "POST", "/write", "", cookie(c)); rec.Code != 401 {
		t.Errorf("a session can write: status %d", rec.Code)
	}
	if rec := send(h, "GET", "/v1/session", "", cookie(c)); !strings.Contains(rec.Body.String(), "true") {
		t.Errorf("session = %s", rec.Body)
	}
	if rec := send(h, "GET", "/read", "", cookie(&http.Cookie{Name: cookieName, Value: "x"})); rec.Code != 401 {
		t.Errorf("with a made-up session: status %d", rec.Code)
	}

	if rec := send(h, "POST", "/v1/logout", "", cookie(c)); rec.Result().Cookies()[0].MaxAge >= 0 {
		t.Error("logging out keeps the cookie")
	}
	if rec := send(h, "GET", "/read", "", cookie(c)); rec.Code != 401 {
		t.Errorf("after logging out: status %d", rec.Code)
	}

	c = login(t, h)
	*now = now.Add(sessionLifetime)
	if rec := send(h, "GET", "/read", "", cookie(c)); rec.Code != 401 {
		t.Errorf("after the session expired: status %d", rec.Code)
	}
}

func TestSessionLimit(t *testing.T) {
	dir := t.TempDir()
	password, err := AddUser(dir, "ana")
	if err != nil {
		t.Fatal(err)
	}
	a, h, now := open(t, testCreds, dir, false)
	other := loginWith(t, h, password)
	first := login(t, h)
	*now = now.Add(time.Second)
	second := login(t, h)
	for range maxSessions - 1 {
		*now = now.Add(time.Second)
		login(t, h)
	}
	if len(a.sessions.byID) != maxSessions+1 {
		t.Errorf("%d sessions", len(a.sessions.byID))
	}
	if send(h, "GET", "/read", "", cookie(first)).Code != 401 || send(h, "GET", "/read", "", cookie(second)).Code != 204 {
		t.Error("the limit does not end the oldest session")
	}
	if send(h, "GET", "/read", "", cookie(other)).Code != 204 {
		t.Error("logging in often ends the session of someone else")
	}
}

func TestWrongPasswords(t *testing.T) {
	_, h, now := newTest(t, false)
	existing := login(t, h)
	for range maxFailures + 1 {
		if rec := send(h, "GET", "/read", "", bearer(testCreds.IngestKey)); rec.Code != 403 {
			t.Fatalf("the ingest key counts as a wrong password: status %d", rec.Code)
		}
	}
	right := `{"password":"` + testCreds.Password + `"}`
	for i := range maxFailures {
		// Both ways to use the password share one limit.
		rec := send(h, "POST", "/v1/login", `{"password":"wrong"}`)
		if i%2 == 0 {
			rec = send(h, "GET", "/read", "", from("192.0.2.1:9"), bearer("wrong"))
		}
		_ = rec
	}
	if rec := send(h, "POST", "/v1/login", right); rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Errorf("after too many failures: status %d", rec.Code)
	}
	if rec := send(h, "GET", "/read", "", bearer(testCreds.Password)); rec.Code != 429 {
		t.Errorf("a bearer token avoids the limit: status %d", rec.Code)
	}
	if rec := send(h, "GET", "/read", "", cookie(existing)); rec.Code != 204 {
		t.Errorf("the limit ends sessions: status %d", rec.Code)
	}
	if rec := send(h, "POST", "/v1/login", right, from("198.51.100.7:1")); rec.Code != 200 {
		t.Errorf("another address: status %d", rec.Code)
	}
	*now = now.Add(failureWindow)
	if rec := send(h, "POST", "/v1/login", right); rec.Code != 200 {
		t.Errorf("after the wait: status %d", rec.Code)
	}
}

// Someone who controls very many addresses must not lock out everyone else.
func TestWrongPasswordsFromManyAddresses(t *testing.T) {
	a, h, _ := newTest(t, false)
	try := func(password, addr string) int {
		return send(h, "GET", "/read", "", bearer(password), from("["+addr+"]:1")).Code
	}
	for i := range maxNetworkFailures {
		if code := try("wrong", fmt.Sprintf("2001:db8:1:%x::1", i)); code != 401 {
			t.Fatalf("attempt %d: status %d", i, code)
		}
	}
	if code := try(testCreds.Password, "2001:db8:1:ffff::1"); code != 429 {
		t.Errorf("same IPv6 network: status %d", code)
	}
	if code := try(testCreds.Password, "2001:db8:2::1"); code != 204 {
		t.Errorf("another IPv6 network: status %d", code)
	}

	for i := uint32(0); len(a.failures) < maxAddresses; i++ {
		addr := netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)})
		a.failures[netip.PrefixFrom(addr, 32)] = maxFailures
	}
	// Everyone else can still log in, but is limited as before.
	if code := send(h, "GET", "/read", "", bearer(testCreds.Password), from("192.0.2.99:1")).Code; code != 204 {
		t.Errorf("right password while there are too many addresses: status %d", code)
	}
	for i := range maxFailures + 1 {
		want := 401
		if i == maxFailures {
			want = 429
		}
		if code := send(h, "GET", "/read", "", bearer("wrong"), from("192.0.2.99:1")).Code; code != want {
			t.Errorf("wrong password %d: status %d, want %d", i, code, want)
		}
	}
	if len(a.failures) > maxAddresses {
		t.Errorf("the table has %d addresses", len(a.failures))
	}
}

// Changes at the same time must not undo each other: a removed user would be
// able to log in again.
func TestConcurrentUserChanges(t *testing.T) {
	dir := t.TempDir()
	const n = 20
	for i := range n {
		if _, err := AddUser(dir, fmt.Sprintf("old%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			if err := RemoveUser(dir, fmt.Sprintf("old%d", i)); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if _, err := AddUser(dir, fmt.Sprintf("new%d", i)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	users, err := LoadUsers(dir)
	if err != nil || len(users) != n {
		t.Fatalf("%d users, want %d: %v", len(users), n, err)
	}
	for name := range users {
		if !strings.HasPrefix(name, "new") {
			t.Errorf("%s was removed but is still there", name)
		}
	}
}

func TestClientNetwork(t *testing.T) {
	direct, _, _ := newTest(t, false)
	proxied, _, _ := newTest(t, true)
	for _, tc := range []struct {
		auth              *Auth
		remote, forwarded string
		want              string
	}{
		{direct, "192.0.2.1:80", "", "192.0.2.1/32"},
		{direct, "192.0.2.1:80", "203.0.113.9", "192.0.2.1/32"}, // not to be trusted
		{direct, "[2001:db8:1:2:3:4:5:6]:80", "", "2001:db8:1:2::/64"},
		{direct, "[::ffff:192.0.2.1]:80", "", "192.0.2.1/32"},
		{direct, "nonsense", "", "invalid Prefix"},
		{proxied, "172.18.0.3:80", "", "172.18.0.3/32"},
		{proxied, "172.18.0.3:80", "1.1.1.1, 203.0.113.9", "203.0.113.9/32"},
		{proxied, "172.18.0.3:80", "1.1.1.1, junk", "invalid Prefix"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.remote
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		if got := tc.auth.clientNetwork(r).String(); got != tc.want {
			t.Errorf("%s, %q: got %s, want %s", tc.remote, tc.forwarded, got, tc.want)
		}
	}
}

func TestInvalidLogins(t *testing.T) {
	_, h, _ := newTest(t, false)
	if rec := send(h, "POST", "/v1/login", "nope"); rec.Code != 400 {
		t.Errorf("invalid JSON: status %d", rec.Code)
	}
	if rec := send(h, "POST", "/v1/login", `{"password":"`+strings.Repeat("x", maxLoginBody)+`"}`); rec.Code != 400 {
		t.Errorf("huge body: status %d", rec.Code)
	}
	if rec := send(h, "POST", "/v1/login", `{}`); rec.Code != 401 {
		t.Errorf("no password: status %d", rec.Code)
	}
	r := httptest.NewRequest("POST", "/v1/login", strings.NewReader(`{"password":"`+testCreds.Password+`"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != 415 {
		t.Errorf("no content type: status %d", rec.Code)
	}
}

func TestCredentials(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if _, err := Load(dir, Credentials{Password: "only one"}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no file: %v", err)
	}
	made, created, err := LoadOrCreate(dir, Credentials{})
	if err != nil || !created || len(made.Password) < 20 || len(made.IngestKey) < 20 || made.Password == made.IngestKey {
		t.Fatalf("created = %v, %+v, %v", created, made, err)
	}
	info, err := os.Stat(filepath.Join(dir, fileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v, %v", info.Mode(), err)
	}
	again, created, err := LoadOrCreate(dir, Credentials{})
	if err != nil || created || again != made {
		t.Errorf("second start: created = %v, %+v, %v", created, again, err)
	}
	mixed, _, err := LoadOrCreate(dir, Credentials{Password: "chosen"})
	if err != nil || mixed != (Credentials{Password: "chosen", IngestKey: made.IngestKey}) {
		t.Errorf("with a chosen password: %+v, %v", mixed, err)
	}

	if err := Reset(dir); err != nil {
		t.Fatal(err)
	}
	reset, _, err := LoadOrCreate(dir, Credentials{})
	if err != nil || reset.Password == made.Password || reset.IngestKey == made.IngestKey {
		t.Errorf("after a reset: %+v, %v", reset, err)
	}

	for _, broken := range []string{"", "{", "{}", `{"password":"x"}`} {
		if err := os.WriteFile(filepath.Join(dir, fileName), []byte(broken), 0o600); err != nil {
			t.Fatal(err)
		}
		// An empty password would let everyone in.
		if got, _, err := LoadOrCreate(dir, Credentials{}); err == nil {
			t.Errorf("file %q gives %+v", broken, got)
		}
	}
}

func TestUsers(t *testing.T) {
	dir := t.TempDir()
	_, h, _ := open(t, testCreds, dir, false)
	status := func(opt option) int { return send(h, "GET", "/read", "", opt).Code }

	// The server is running already, so it has to notice each change.
	password, err := AddUser(dir, "ana@example.com")
	if err != nil {
		t.Fatal(err)
	}
	ana, admin := loginWith(t, h, password), login(t, h)
	if rec := send(h, "GET", "/v1/session", "", cookie(ana)); !strings.Contains(rec.Body.String(), "ana@example.com") {
		t.Errorf("session = %s", rec.Body)
	}
	if status(bearer(password)) != 204 || status(cookie(ana)) != 204 {
		t.Error("the new user has no access")
	}
	if rec := send(h, "POST", "/write", "", bearer(password)); rec.Code != 401 {
		t.Errorf("a user can write: status %d", rec.Code)
	}

	for _, name := range []string{"ana@example.com", Admin, "", "a b", "../x", strings.Repeat("x", 65)} {
		if _, err := AddUser(dir, name); err == nil {
			t.Errorf("added %q", name)
		}
	}
	if err := RemoveUser(dir, "ana@example.com"); err != nil {
		t.Fatal(err)
	}
	if status(bearer(password)) != 401 || status(cookie(ana)) != 401 {
		t.Error("a removed user still has access")
	}
	if _, err := AddUser(dir, "ana@example.com"); err != nil {
		t.Fatal(err)
	}
	if status(cookie(ana)) != 401 {
		t.Error("a new user with the same name gets the old session")
	}
	if RemoveUser(dir, "nobody") == nil || RemoveUser(dir, Admin) == nil {
		t.Error("removed a user who is not there")
	}

	if err := os.WriteFile(filepath.Join(dir, usersFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if status(cookie(admin)) != 204 {
		t.Error("a damaged file locks the admin out")
	}
}

func TestSessionsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	_, h, _ := open(t, testCreds, dir, false)
	c := login(t, h)
	raw, err := os.ReadFile(filepath.Join(dir, sessionsFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), c.Value) {
		t.Error("the file has the token")
	}

	_, h, _ = open(t, testCreds, dir, false)
	if rec := send(h, "GET", "/read", "", cookie(c)); rec.Code != 204 {
		t.Errorf("after a restart: status %d", rec.Code)
	}
	changed := testCreds
	changed.Password = "a different password"
	_, h, _ = open(t, changed, dir, false)
	if rec := send(h, "GET", "/read", "", cookie(c)); rec.Code != 401 {
		t.Errorf("after a new password: status %d", rec.Code)
	}

	for _, damaged := range []string{"{", "null", ""} {
		if err := os.WriteFile(filepath.Join(dir, sessionsFile), []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		_, h, _ = open(t, testCreds, dir, false)
		login(t, h)
	}
}
