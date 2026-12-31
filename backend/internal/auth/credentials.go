// Package auth protects the server. People log in with a password of their own,
// or that of the admin, and get a session cookie. Programs that send telemetry
// use an ingest key, which cannot read anything.
package auth

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

const fileName = "credentials.json"

// Credentials are the two secrets that every server has.
type Credentials struct {
	Password  string `json:"password"` // of the admin
	IngestKey string `json:"ingest_key"`
}

// Load returns the credentials to use with the data directory dir. Empty fields
// of configured are taken from a file in dir, if there is one.
//
// The file holds plain text, so that its owner can look the secrets up. That
// gives nothing away: whoever can read it can also read the telemetry next to
// it, and nobody chose or reuses these random values.
func Load(dir string, configured Credentials) (Credentials, error) {
	if configured.Password != "" && configured.IngestKey != "" {
		return configured, nil
	}
	path := filepath.Join(dir, fileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		return Credentials{}, fmt.Errorf("read credentials: %w", err)
	}
	var stored Credentials
	if err := json.Unmarshal(raw, &stored); err != nil {
		return Credentials{}, fmt.Errorf("read credentials from %s: %w", path, err)
	}
	if stored.Password == "" || stored.IngestKey == "" {
		return Credentials{}, fmt.Errorf("%s is incomplete, delete it to create new credentials", path)
	}
	if configured.Password == "" {
		configured.Password = stored.Password
	}
	if configured.IngestKey == "" {
		configured.IngestKey = stored.IngestKey
	}
	return configured, nil
}

// LoadOrCreate is like Load, but first creates random credentials if they are
// needed and there are none.
func LoadOrCreate(dir string, configured Credentials) (creds Credentials, created bool, err error) {
	creds, err = Load(dir, configured)
	if !errors.Is(err, fs.ErrNotExist) {
		return creds, false, err
	}
	if err := Reset(dir); err != nil {
		return Credentials{}, false, err
	}
	creds, err = Load(dir, configured)
	return creds, err == nil, err
}

// Reset replaces the stored credentials with new random ones. A running server
// keeps the old ones until it restarts.
func Reset(dir string) error {
	return writeJSONFile(filepath.Join(dir, fileName), Credentials{Password: rand.Text(), IngestKey: rand.Text()})
}
