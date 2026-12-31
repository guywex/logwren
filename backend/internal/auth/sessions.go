package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	sessionsFile    = "sessions.json"
	sessionLifetime = 7 * 24 * time.Hour
	maxSessions     = 50 // per user, so that nobody can log others out
)

type session struct {
	User    string    `json:"user"`
	Expires time.Time `json:"expires"`
	// Proof binds the session to the password it was created with, so that a
	// new password ends it. It cannot be used to guess the password without the
	// token, which is not stored.
	Proof string `json:"proof"`
}

// sessions are kept in a file, so that they survive a restart. The file has
// hashes instead of tokens and is useless to log in with.
type sessions struct {
	path string

	mu   sync.Mutex
	byID map[string]session // by the hash of the token
}

func openSessions(dir string) (*sessions, error) {
	s := &sessions{path: filepath.Join(dir, sessionsFile), byID: map[string]session{}}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read sessions: %w", err)
	}
	if err := json.Unmarshal(raw, &s.byID); err != nil || s.byID == nil {
		slog.Warn("everyone has to log in again, because the sessions file is damaged", "error", err)
		s.byID = map[string]session{}
	}
	return s, nil
}

func hash(parts ...[]byte) string {
	h := sha256.New()
	for _, part := range parts {
		h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// create returns the token of a new session.
func (s *sessions) create(user string, password digest, now time.Time) string {
	token := rand.Text()
	s.mu.Lock()
	defer s.mu.Unlock()
	oldest, open := "", 0
	for id, sess := range s.byID {
		if !sess.Expires.After(now) {
			delete(s.byID, id)
			continue
		}
		if sess.User != user {
			continue
		}
		open++
		if oldest == "" || sess.Expires.Before(s.byID[oldest].Expires) {
			oldest = id
		}
	}
	if open >= maxSessions {
		delete(s.byID, oldest)
	}
	s.byID[hash([]byte(token))] = session{
		User:    user,
		Expires: now.Add(sessionLifetime),
		Proof:   hash([]byte(token), password[:]),
	}
	s.save()
	return token
}

// user returns who a token belongs to. passwords has the hash of each user's
// current password.
func (s *sessions) user(token string, passwords func(user string) (digest, bool), now time.Time) (string, bool) {
	s.mu.Lock()
	sess, ok := s.byID[hash([]byte(token))]
	s.mu.Unlock()
	if !ok || !sess.Expires.After(now) {
		return "", false
	}
	password, ok := passwords(sess.User)
	return sess.User, ok && sess.Proof == hash([]byte(token), password[:])
}

func (s *sessions) end(token string) {
	id := hash([]byte(token))
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.byID[id]; ok {
		delete(s.byID, id)
		s.save()
	}
}

// save needs mu. A failure only means that a restart changes who is logged in.
func (s *sessions) save() {
	if err := writeJSONFile(s.path, s.byID); err != nil {
		slog.Error("could not save the sessions", "error", err)
	}
}
