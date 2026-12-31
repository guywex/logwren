package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	cookieName = "logwren_session"

	// After this many wrong passwords in a window, an address has to wait for
	// the next one.
	maxFailures   = 10
	failureWindow = 5 * time.Minute
	maxAddresses  = 100_000

	// Someone with an IPv6 network has thousands of the /64 networks that are
	// counted as addresses, so the network has a limit too.
	maxNetworkFailures = 100
	networkBits        = 48

	maxLoginBody = 4096
)

type digest = [sha256.Size]byte

// Auth checks requests.
type Auth struct {
	password, ingestKey digest
	users               userCache
	sessions            *sessions
	trustProxy          func(*http.Request) bool
	now                 func() time.Time

	mu       sync.Mutex
	failures map[netip.Prefix]int // in the window that ends at resetAt
	resetAt  time.Time
}

// New returns a checker for the given credentials, and for the users in the data
// directory dir. trustProxy says which requests come from a reverse proxy. The
// address of their client is in the X-Forwarded-For header.
func New(creds Credentials, dir string, trustProxy func(*http.Request) bool) (*Auth, error) {
	open, err := openSessions(dir)
	if err != nil {
		return nil, err
	}
	return &Auth{
		password:   sha256.Sum256([]byte(creds.Password)),
		ingestKey:  sha256.Sum256([]byte(creds.IngestKey)),
		users:      userCache{dir: dir},
		sessions:   open,
		trustProxy: trustProxy,
		now:        time.Now,
		failures:   map[netip.Prefix]int{},
	}, nil
}

// Register adds the routes for logging in and out to mux.
func (a *Auth) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/session", a.status)
	mux.HandleFunc("POST /v1/login", a.login)
	mux.HandleFunc("POST /v1/logout", a.logout)
}

// RequireUser lets a request pass that has a session, or a password as a bearer
// token.
func (a *Auth) RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := a.currentUser(r); ok {
			next.ServeHTTP(w, r)
			return
		}
		token, ok := bearerToken(r)
		if !ok {
			unauthorized(w, "log in, or send your password as a bearer token")
			return
		}
		// Not a guess, but an application with the wrong address. It must not
		// use up the attempts of the people who share its address.
		if matches(token, a.ingestKey) {
			writeError(w, http.StatusForbidden, "the ingest key can only add logs and traces")
			return
		}
		if _, ok := a.checkPassword(w, r, token); ok {
			next.ServeHTTP(w, r)
		}
	})
}

// RequireIngestKey lets a request pass that has the ingest key as a bearer
// token.
func (a *Auth) RequireIngestKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Keys are too long to guess, so there is no need to limit attempts.
		if token, ok := bearerToken(r); !ok || !matches(token, a.ingestKey) {
			unauthorized(w, "send the ingest key as a bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Auth) status(w http.ResponseWriter, r *http.Request) {
	user, ok := a.currentUser(r)
	writeSession(w, user, ok)
}

func writeSession(w http.ResponseWriter, user string, loggedIn bool) {
	writeJSON(w, http.StatusOK, struct {
		LoggedIn bool   `json:"logged_in"`
		User     string `json:"user,omitempty"`
	}{loggedIn, user})
}

func (a *Auth) login(w http.ResponseWriter, r *http.Request) {
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLoginBody)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "want a JSON object with a password")
		return
	}
	user, ok := a.checkPassword(w, r, in.Password)
	if !ok {
		return
	}
	token := a.sessions.create(user, sha256.Sum256([]byte(in.Password)), a.now())
	slog.Info("logged in", "user", user, "client", a.clientNetwork(r).String())
	a.setCookie(w, r, token, int(sessionLifetime.Seconds()))
	writeSession(w, user, true)
}

func (a *Auth) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		a.sessions.end(c.Value)
	}
	a.setCookie(w, r, "", -1)
	writeSession(w, "", false)
}

func (a *Auth) setCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		// Browsers refuse secure cookies over plain HTTP. A false header can
		// only make the sender's own login fail.
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
	})
}

// currentUser returns who the session of a request belongs to.
func (a *Auth) currentUser(r *http.Request) (string, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return "", false
	}
	return a.sessions.user(c.Value, a.passwordOf, a.now())
}

func (a *Auth) passwordOf(user string) (digest, bool) {
	if user == Admin {
		return a.password, true
	}
	sum, ok := a.users.get()[user]
	return sum, ok
}

// userWith returns the user who has the given password.
func (a *Auth) userWith(password string) (string, bool) {
	if matches(password, a.password) {
		return Admin, true
	}
	for name, sum := range a.users.get() {
		if matches(password, sum) {
			return name, true
		}
	}
	return "", false
}

// checkPassword returns the user who has a password. It writes an error response
// and returns false if nobody has it, or if there were too many wrong ones from
// this address.
func (a *Auth) checkPassword(w http.ResponseWriter, r *http.Request, password string) (user string, ok bool) {
	addr := a.clientNetwork(r)
	a.mu.Lock()
	now := a.now()
	if !now.Before(a.resetAt) {
		clear(a.failures)
		a.resetAt = now.Add(failureWindow)
	}
	blocked := a.failures[addr] >= maxFailures
	network, isNetwork := widen(addr)
	if isNetwork && a.failures[network] >= maxNetworkFailures {
		blocked = true
	}
	if !blocked {
		user, ok = a.userWith(password)
	}
	if !blocked && !ok {
		a.countFailure(addr)
		if isNetwork {
			a.countFailure(network)
		}
	}
	a.mu.Unlock()

	switch {
	case blocked:
		w.Header().Set("Retry-After", "300")
		writeError(w, http.StatusTooManyRequests, "too many wrong passwords, try again in 5 minutes")
	case !ok:
		slog.Warn("wrong password", "client", addr.String())
		unauthorized(w, "wrong password")
	}
	return user, ok
}

// countFailure needs mu. If there are too many addresses, it forgets a random
// other one. Someone who controls that many has more attempts than this anyway.
func (a *Auth) countFailure(addr netip.Prefix) {
	if _, known := a.failures[addr]; !known && len(a.failures) >= maxAddresses {
		for other := range a.failures { // starts at a random one
			delete(a.failures, other)
			break
		}
	}
	a.failures[addr]++
}

// widen returns the network of an IPv6 address.
func widen(addr netip.Prefix) (netip.Prefix, bool) {
	if !addr.IsValid() || !addr.Addr().Is6() {
		return netip.Prefix{}, false
	}
	network, err := addr.Addr().Prefix(networkBits)
	return network, err == nil
}

// clientNetwork identifies who sent a request. IPv6 users have a whole /64, so
// they must not get a new budget for each address in it.
func (a *Auth) clientNetwork(r *http.Request) netip.Prefix {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if a.trustProxy(r) {
		// The proxy appends the address it saw. The client controls the rest.
		if values := r.Header.Values("X-Forwarded-For"); len(values) > 0 {
			last := values[len(values)-1]
			host = strings.TrimSpace(last[strings.LastIndexByte(last, ',')+1:])
		}
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Prefix{} // all unknown clients share one budget
	}
	addr = addr.Unmap().WithZone("")
	bits := addr.BitLen()
	if addr.Is6() {
		bits = 64
	}
	prefix, err := addr.Prefix(bits)
	if err != nil {
		return netip.Prefix{}
	}
	return prefix
}

func bearerToken(r *http.Request) (string, bool) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	return strings.TrimSpace(token), ok && strings.EqualFold(scheme, "Bearer")
}

// matches compares hashes, so that the time it takes says nothing about the
// secret, not even its length.
func matches(got string, want digest) bool {
	sum := sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare(sum[:], want[:]) == 1
}

func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, http.StatusUnauthorized, msg)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Debug("write response", "error", err) // the client went away
	}
}
