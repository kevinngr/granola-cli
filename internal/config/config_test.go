package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRelativeXDGConfigHomeIsIgnored(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("XDG paths are not used on Windows")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GRANOLA_HOME", "")
	want := filepath.Join(home, ".config", "granola-cli")
	for _, relative := range []string{"config", "./config", "../config"} {
		t.Setenv("XDG_CONFIG_HOME", relative)
		if dir, err := Dir(); err != nil || dir != want {
			t.Errorf("XDG_CONFIG_HOME=%q: Dir() = %q, %v, want %q", relative, dir, err, want)
		}
	}
	absolute := filepath.Join(home, "xdg")
	t.Setenv("XDG_CONFIG_HOME", absolute)
	if dir, err := Dir(); err != nil || dir != filepath.Join(absolute, "granola-cli") {
		t.Errorf("absolute XDG_CONFIG_HOME: Dir() = %q, %v", dir, err)
	}
}

func TestRelativeXDGCacheHomeIsIgnored(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("XDG cache paths are not used on this platform")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GRANOLA_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "cache")
	if dir, err := CacheDir(); err != nil || dir != filepath.Join(home, ".cache", "granola-cli") {
		t.Errorf("relative XDG_CACHE_HOME: CacheDir() = %q, %v", dir, err)
	}
	absolute := filepath.Join(home, "xdg")
	t.Setenv("XDG_CACHE_HOME", absolute)
	if dir, err := CacheDir(); err != nil || dir != filepath.Join(absolute, "granola-cli") {
		t.Errorf("absolute XDG_CACHE_HOME: CacheDir() = %q, %v", dir, err)
	}
}

func TestSessionIsStoredPerAPIOrigin(t *testing.T) {
	t.Setenv("GRANOLA_HOME", t.TempDir())
	t.Setenv("GRANOLA_API_URL", "")
	real := Credentials{AccessToken: "real-access", RefreshToken: "real-refresh"}
	if err := SaveCredentials(real); err != nil {
		t.Fatal(err)
	}
	// Another origin never sees the session stored for Granola's own API.
	t.Setenv("GRANOLA_API_URL", "http://127.0.0.1:9/")
	if creds, ok, err := LoadCredentials(); err != nil || ok {
		t.Fatalf("another origin loaded a session: %+v, %v", creds, err)
	}
	other := Credentials{AccessToken: "test-access", RefreshToken: "test-refresh"}
	if err := SaveCredentials(other); err != nil {
		t.Fatal(err)
	}
	if err := DeleteCredentials(); err != nil {
		t.Fatal(err)
	}
	// Signing in and out there leaves the real session alone.
	t.Setenv("GRANOLA_API_URL", "")
	if creds, ok, err := LoadCredentials(); err != nil || !ok || creds != real {
		t.Fatalf("the session for Granola's own API = %+v, %v, %v", creds, ok, err)
	}
}

func TestSettingsAreStoredAndASpoiledFileIsNamed(t *testing.T) {
	home := filepath.Join(t.TempDir(), "granola")
	t.Setenv("GRANOLA_HOME", home)
	if s, err := LoadSettings(); err != nil || s.AutoSync != nil {
		t.Fatalf("settings before any were stored = %+v, error %v", s, err)
	}
	on := true
	if err := SaveSettings(Settings{AutoSync: &on}); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadSettings(); err != nil || s.AutoSync == nil || !*s.AutoSync {
		t.Fatalf("stored settings = %+v, error %v", s, err)
	}
	path := filepath.Join(home, "settings.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSettings(); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("a spoiled settings file: error %v, want one that names %s", err, path)
	}
}
