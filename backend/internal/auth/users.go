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
	"regexp"
	"sync"
)

// Admin is the user who has the password from Credentials.
const Admin = "admin"

const usersFile = "users.json"

var userName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$`)

// Users are the people who have a password of their own, by name. The values are
// hashes of the passwords. A fast hash is enough, because the server chooses the
// passwords, and they are too long to guess.
type Users map[string]digest

// LoadUsers reads the users from the data directory dir.
func LoadUsers(dir string) (Users, error) {
	raw, err := os.ReadFile(filepath.Join(dir, usersFile))
	if errors.Is(err, fs.ErrNotExist) {
		return Users{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read users: %w", err)
	}
	var stored map[string]string
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, fmt.Errorf("read users: %w", err)
	}
	users := Users{}
	for name, text := range stored {
		sum, err := hex.DecodeString(text)
		if err != nil || len(sum) != sha256.Size {
			return nil, fmt.Errorf("read users: invalid hash for %q", name)
		}
		users[name] = digest(sum)
	}
	return users, nil
}

func (u Users) save(dir string) error {
	stored := map[string]string{}
	for name, sum := range u {
		stored[name] = hex.EncodeToString(sum[:])
	}
	return writeJSONFile(filepath.Join(dir, usersFile), stored)
}

// AddUser creates a user and returns the password. A running server notices.
func AddUser(dir, name string) (string, error) {
	if !userName.MatchString(name) {
		return "", errors.New("a user name has up to 64 letters, digits, and . _ - @")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("create data directory: %w", err)
	}
	unlock, err := lockUsers(dir)
	if err != nil {
		return "", err
	}
	defer unlock()
	users, err := LoadUsers(dir)
	if err != nil {
		return "", err
	}
	if _, taken := users[name]; taken || name == Admin {
		return "", fmt.Errorf("the user %q exists already", name)
	}
	password := rand.Text()
	users[name] = sha256.Sum256([]byte(password))
	return password, users.save(dir)
}

// RemoveUser deletes a user, which also ends their sessions.
func RemoveUser(dir, name string) error {
	unlock, err := lockUsers(dir)
	if err != nil {
		return err
	}
	defer unlock()
	users, err := LoadUsers(dir)
	if err != nil {
		return err
	}
	if _, ok := users[name]; !ok {
		return fmt.Errorf("there is no user %q", name)
	}
	delete(users, name)
	return users.save(dir)
}

// userCache follows changes that the command line makes to the users file.
type userCache struct {
	dir string

	mu    sync.Mutex
	users Users
	file  os.FileInfo // what users came from
}

// get returns no users if it cannot read them: better to refuse someone than to
// let a removed user in.
func (c *userCache) get() Users {
	c.mu.Lock()
	defer c.mu.Unlock()
	info, err := os.Stat(filepath.Join(c.dir, usersFile))
	if errors.Is(err, fs.ErrNotExist) {
		c.users, c.file = nil, nil
		return nil
	}
	// Each change creates a new file, which can have the same time.
	if err == nil && c.users != nil && os.SameFile(info, c.file) && info.ModTime().Equal(c.file.ModTime()) {
		return c.users
	}
	var users Users
	if err == nil {
		users, err = LoadUsers(c.dir)
	}
	if err != nil {
		slog.Error("only the admin can log in", "error", err)
		c.users = nil
		return nil
	}
	c.users, c.file = users, info
	return users
}

// writeJSONFile replaces a file in one step, so that nobody sees half of it.
func writeJSONFile(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*") // mode 0600
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	_, err = f.Write(raw)
	err = errors.Join(err, f.Close())
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", path, errors.Join(err, os.Remove(f.Name())))
	}
	return nil
}
