// Package auth handles iSync's stored login: where the master passphrase
// comes from, and loading/saving the Apple session inside the encrypted
// credential file (internal/credstore).
package auth

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Stinger911/iSync/internal/apiclient"
	"github.com/Stinger911/iSync/internal/credstore"
)

// ErrNoPassphrase means no non-interactive passphrase source is configured.
var ErrNoPassphrase = errors.New("auth: no master passphrase: set ISYNC_MASTER_PASSPHRASE, ISYNC_MASTER_PASSPHRASE_FILE, or create ~/.config/isync/master-passphrase (mode 0600)")

// Passphrase returns the master passphrase for non-interactive use, from
// the first available source:
//
//  1. $ISYNC_MASTER_PASSPHRASE
//  2. the file named by $ISYNC_MASTER_PASSPHRASE_FILE
//  3. $CREDENTIALS_DIRECTORY/master-passphrase (systemd LoadCredential=)
//  4. ~/.config/isync/master-passphrase (beside the credential file)
//
// File contents have trailing newlines removed, since editors add them.
func Passphrase(credPath string) (string, error) {
	if v := os.Getenv("ISYNC_MASTER_PASSPHRASE"); v != "" {
		return v, nil
	}
	var files []string
	if f := os.Getenv("ISYNC_MASTER_PASSPHRASE_FILE"); f != "" {
		files = append(files, f)
	}
	if dir := os.Getenv("CREDENTIALS_DIRECTORY"); dir != "" {
		files = append(files, filepath.Join(dir, "master-passphrase"))
	}
	if credPath != "" {
		files = append(files, filepath.Join(filepath.Dir(credPath), "master-passphrase"))
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		if fi, err := os.Stat(f); err == nil && fi.Mode().Perm()&0o077 != 0 && os.Getenv("CREDENTIALS_DIRECTORY") == "" {
			return "", fmt.Errorf("auth: %s is readable by other users (mode %v); run chmod 600 on it", f, fi.Mode().Perm())
		}
		if p := strings.TrimRight(string(data), "\r\n"); p != "" {
			return p, nil
		}
	}
	return "", ErrNoPassphrase
}

// Store loads and saves the Apple session in the encrypted credential
// file. Saving costs about a second of scrypt, so Remember batches
// frequent session updates (cookie rotation) and Flush writes them.
type Store struct {
	Path       string
	Passphrase string
	// MinInterval spaces out saves from Remember (default 10 minutes).
	MinInterval time.Duration

	mu        sync.Mutex
	pending   *apiclient.Session
	lastSaved time.Time
}

// NewStore returns a Store for the credential file at path.
func NewStore(path, passphrase string) *Store {
	return &Store{Path: path, Passphrase: passphrase, MinInterval: 10 * time.Minute}
}

// Load decrypts the credential file and returns the Apple ID and session.
func (s *Store) Load() (appleID string, session apiclient.Session, err error) {
	creds, err := credstore.Load(s.Path, s.Passphrase)
	if err != nil {
		if os.IsNotExist(errors.Unwrap(err)) || errors.Is(err, os.ErrNotExist) {
			return "", apiclient.Session{}, fmt.Errorf("no stored login at %s; run `isync login`", s.Path)
		}
		return "", apiclient.Session{}, err
	}
	raw := creds.Extra["session"]
	if raw == "" {
		return creds.AppleID, apiclient.Session{}, fmt.Errorf("%w: no session stored; run `isync login`", apiclient.ErrSessionExpired)
	}
	// Sessions written by cmd/isync-import keep cookies in a separate field.
	if cookies := creds.Extra["cookies"]; cookies != "" {
		var state map[string]any
		if json.Unmarshal([]byte(raw), &state) == nil {
			if _, has := state["cookies"]; !has {
				var m map[string]any
				if json.Unmarshal([]byte(cookies), &m) == nil {
					state["cookies"] = m
					if merged, err := json.Marshal(state); err == nil {
						raw = string(merged)
					}
				}
			}
		}
	}
	return creds.AppleID, apiclient.Session{Raw: []byte(raw)}, nil
}

// Save writes a fresh login, replacing any stored session.
func (s *Store) Save(appleID string, session apiclient.Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := credstore.Save(s.Path, s.Passphrase, credstore.Credentials{
		AppleID: appleID,
		Extra:   map[string]string{"session": string(session.Raw)},
	})
	if err == nil {
		s.pending, s.lastSaved = nil, time.Now()
	}
	return err
}

// update rewrites the session inside the existing credential file.
// Caller holds s.mu.
func (s *Store) updateLocked(session apiclient.Session) error {
	creds, err := credstore.Load(s.Path, s.Passphrase)
	if err != nil {
		return err
	}
	if creds.Extra == nil {
		creds.Extra = map[string]string{}
	}
	creds.Extra["session"] = string(session.Raw)
	delete(creds.Extra, "cookies")
	if err := credstore.Save(s.Path, s.Passphrase, creds); err != nil {
		return err
	}
	s.pending, s.lastSaved = nil, time.Now()
	return nil
}

// Remember records an updated session; it is written now if the last
// save is older than MinInterval, otherwise on a later Remember or Flush.
func (s *Store) Remember(session apiclient.Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = &session
	if time.Since(s.lastSaved) < s.MinInterval {
		return nil
	}
	return s.updateLocked(session)
}

// Flush writes a pending session update, if any.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		return nil
	}
	return s.updateLocked(*s.pending)
}

// ModTime reports when the credential file last changed (zero if absent),
// so a running daemon can notice `isync login`.
func (s *Store) ModTime() time.Time {
	fi, err := os.Stat(s.Path)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}
