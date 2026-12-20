// Package config resolves where the CLI keeps its files and stores the
// Granola session.
package config

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// DefaultAPIOrigin is Granola's own API.
const DefaultAPIOrigin = "https://api.granola.ai"

// APIOrigin is where requests are sent. GRANOLA_API_URL overrides it, for
// tests and for debugging through a proxy.
func APIOrigin() string {
	if v := strings.TrimRight(os.Getenv("GRANOLA_API_URL"), "/"); v != "" {
		return v
	}
	return DefaultAPIOrigin
}

// OriginScope separates everything stored for one API origin from what is
// stored for another. It is empty for Granola's own API, so the default
// locations are unchanged.
//
// A session is only ever loaded for the origin it was stored under. Pointing
// the CLI at another server therefore finds no session there, instead of
// sending that server the tokens Granola issued.
func OriginScope() string {
	origin := APIOrigin()
	if origin == DefaultAPIOrigin {
		return ""
	}
	sum := sha256.Sum256([]byte(origin))
	return hex.EncodeToString(sum[:8])
}

// Credentials is the Granola session, stored privately in the config directory.
type Credentials struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ClientID     string `json:"client_id,omitempty"`
	// Account identifies the Granola user the session belongs to. The local
	// copy of meetings is kept per account, so one user's notes are never
	// served to another who signs in on the same machine.
	Account string `json:"account,omitempty"`
	// Generation is a random ID given to the session at sign-in and kept
	// through every token refresh. Two credentials with the same generation
	// are the same sign-in; a command that started under one generation must
	// not continue, or write to the local copy, under another.
	Generation string `json:"generation,omitempty"`
}

// Dir is the config directory. GRANOLA_HOME overrides it (used by tests and
// for running several accounts side by side).
func Dir() (string, error) {
	if home := os.Getenv("GRANOLA_HOME"); home != "" {
		return privateRoot(home)
	}
	if runtime.GOOS == "windows" {
		base, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		return privateRoot(filepath.Join(base, "granola-cli"))
	}
	// A relative XDG path is invalid by the XDG specification, and would
	// put the session in whatever directory the command runs from.
	base := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "granola-cli"), nil
}

// CacheDir holds the synced meetings that `granola search` reads.
func CacheDir() (string, error) {
	if home := os.Getenv("GRANOLA_HOME"); home != "" {
		root, err := privateRoot(home)
		if err != nil {
			return "", err
		}
		return privateRoot(filepath.Join(root, "cache"))
	}
	base, err := os.UserCacheDir()
	if err != nil {
		// Go refuses a relative XDG_CACHE_HOME. The XDG specification says
		// to ignore one, as Dir does for XDG_CONFIG_HOME.
		xdg := os.Getenv("XDG_CACHE_HOME")
		home, homeErr := os.UserHomeDir()
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" || xdg == "" || filepath.IsAbs(xdg) || homeErr != nil {
			return "", err
		}
		base = filepath.Join(home, ".cache")
	}
	return privateRoot(filepath.Join(base, "granola-cli"))
}

func credentialsPath() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	name := "credentials.json"
	if scope := OriginScope(); scope != "" {
		name = "credentials-" + scope + ".json"
	}
	return filepath.Join(dir, name), nil
}

// LoadCredentials reports false when no session is stored.
func LoadCredentials() (Credentials, bool, error) {
	path, err := credentialsPath()
	if err != nil {
		return Credentials{}, false, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Credentials{}, false, nil
	}
	if err != nil {
		return Credentials{}, false, err
	}
	var creds Credentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return Credentials{}, false, err
	}
	if creds.AccessToken == "" && creds.RefreshToken == "" {
		return Credentials{}, false, errors.New("stored credentials contain no session tokens")
	}
	return creds, true, nil
}

func SaveCredentials(creds Credentials) error {
	path, err := credentialsPath()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, append(data, '\n'))
}

func DeleteCredentials() error {
	path, err := credentialsPath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// WriteFileAtomic writes through a temp file and a rename, so a crash or a
// concurrent reader never sees a half-written file.
func WriteFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmpPath := filepath.Join(filepath.Dir(path), ".tmp-"+rand.Text())
	if err := WriteNewFile(tmpPath, data); err != nil {
		return err
	}
	defer os.Remove(tmpPath)
	return ReplaceFile(tmpPath, path)
}

// WriteNewFile creates a private file exclusively. The directory must already
// exist.
func WriteNewFile(path string, data []byte) error {
	tmp, err := createPrivateFile(path)
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(path)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}
