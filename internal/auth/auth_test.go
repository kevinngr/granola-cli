package auth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinngr/granola-cli/internal/config"
)

func TestReadGrant(t *testing.T) {
	const state = "abc-123"
	valid := []string{
		"https://granola.ai/app-redirect?code=C1&signInClickId=abc-123",
		"https://www.granola.ai/app-redirect#code=C1&signInClickId=abc-123",
		"https://granola.ai/app-redirect#/login-complete?code=C1&signInClickId=abc-123&sso=true",
		"granola://login-complete?code=C1&signInClickId=abc-123",
		"  https://granola.ai/app-redirect?code=C1&signInClickId=abc-123\n",
	}
	for _, input := range valid {
		g, err := readGrant(input, state)
		if err != nil || g.Code != "C1" || g.Attempt != state {
			t.Errorf("readGrant(%q) = %+v, %v", input, g, err)
		}
	}
	bare, err := readGrant("https://granola.ai/app-redirect#code=C1&signInClickId=abc-123&authContext=x?y", state)
	if err != nil || bare.AuthContext != "x?y" {
		t.Errorf("bare fragment with a literal ?: %+v, %v", bare, err)
	}
	escaped, err := readGrant("https://granola.ai/app-redirect#/login?code=abc%2Bdef%3D%3D&signInClickId=abc-123&authContext=x%26y%3Fz%2520", state)
	if err != nil || escaped.Code != "abc+def==" || escaped.AuthContext != "x&y?z%20" {
		t.Fatalf("escaped address: %+v, %v", escaped, err)
	}
	// Where the query and the fragment both carry a value, the query's is used.
	both, err := readGrant("https://granola.ai/app-redirect?code=FROM-QUERY&signInClickId=abc-123#code=FROM-FRAGMENT&sso=true&ssoCode=S1", state)
	if err != nil || both.Code != "FROM-QUERY" || !both.SSO || both.SSOCode != "S1" {
		t.Errorf("query and fragment together: %+v, %v", both, err)
	}
	refused := []struct {
		input string
		want  error
	}{
		{"https://evil.example/app-redirect?code=C1&signInClickId=abc-123", errNotLanding},
		{"https://granola.ai.evil.example/app-redirect?code=C1&signInClickId=abc-123", errNotLanding},
		{"https://user@granola.ai/app-redirect?code=C1&signInClickId=abc-123", errNotLanding},
		{"https://granola.ai:8443/app-redirect?code=C1&signInClickId=abc-123", errNotLanding},
		{"http://granola.ai/app-redirect?code=C1&signInClickId=abc-123", errNotLanding},
		{"https://granola.ai/other?code=C1&signInClickId=abc-123", errNotLanding},
		{"granola://elsewhere?code=C1&signInClickId=abc-123", errNotLanding},
		{"not a url", errNotLanding},
		{"", errNotLanding},
		{"https://granola.ai/app-redirect?signInClickId=abc-123", errNoGrant},
		{"https://granola.ai/app-redirect?code=C1", errNoGrant},
		{"https://granola.ai/app-redirect?code=C1&signInClickId=someone-else", errOtherAttempt},
	}
	for _, c := range refused {
		if _, err := readGrant(c.input, state); !errors.Is(err, c.want) {
			t.Errorf("readGrant(%q) = %v, want %v", c.input, err, c.want)
		}
	}
}

// stubChrome replaces the tab reader with one that returns each of rounds in
// turn, then an error.
func stubChrome(t *testing.T, rounds ...[]string) *atomic.Int32 {
	t.Helper()
	read, every := chromeTabs, chromeEvery
	t.Cleanup(func() { chromeTabs, chromeEvery = read, every })
	chromeEvery = time.Millisecond
	var calls atomic.Int32
	chromeTabs = func(context.Context) ([]string, error) {
		n := int(calls.Add(1))
		if n > len(rounds) {
			return nil, errors.New("Chrome's tabs cannot be read")
		}
		return rounds[n-1], nil
	}
	return &calls
}

func TestWatchChromeFindsOnlyThisSignInsPage(t *testing.T) {
	const mine = "https://granola.ai/app-redirect?code=C1&signInClickId=abc-123"
	calls := stubChrome(t,
		[]string{""},
		[]string{"https://example.com/", "https://granola.ai/app-redirect?code=C9&signInClickId=someone-else", "https://granola.ai/app-redirect?signInClickId=abc-123"},
		[]string{"https://example.com/?next=" + mine, mine},
	)
	found := make(chan string, 1)
	if !watchChrome(context.Background(), "abc-123", found) {
		t.Fatal("watchChrome stopped without the page")
	}
	if got := <-found; got != mine {
		t.Errorf("watchChrome sent %q", got)
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("Chrome's tabs were read %d times, want 3", n)
	}
}

func TestWatchChromeStopsWhenTabsCannotBeReadOrSignInIsOver(t *testing.T) {
	stubChrome(t, []string{"https://example.com/"})
	found := make(chan string, 1)
	if watchChrome(context.Background(), "abc-123", found) {
		t.Error("watchChrome reported a page after the tabs could not be read")
	}
	stubChrome(t, nil, nil, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if watchChrome(ctx, "abc-123", found) || len(found) != 0 {
		t.Error("watchChrome carried on after the sign-in was over")
	}
}

func TestParseTokens(t *testing.T) {
	cases := []string{
		`{"access_token":"a","refresh_token":"r"}`,
		`{"workos_tokens":{"access_token":"a","refresh_token":"r"}}`,
		`{"workos_tokens":"{\"access_token\":\"a\",\"refresh_token\":\"r\"}"}`,
		`{"tokens":{"access_token":"a","refresh_token":"r"}}`,
	}
	for _, input := range cases {
		creds, ok := parseTokens([]byte(input))
		if !ok || creds.AccessToken != "a" || creds.RefreshToken != "r" {
			t.Errorf("parseTokens(%s) = %+v, %v", input, creds, ok)
		}
	}
	for _, input := range []string{`{}`, `[]`, `not json`, `{"workos_tokens":null}`} {
		if _, ok := parseTokens([]byte(input)); ok {
			t.Errorf("parseTokens(%s) accepted input without tokens", input)
		}
	}
}

func TestTokenExpired(t *testing.T) {
	jwt := func(exp int64) string {
		payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, exp)))
		return "header." + payload + ".signature"
	}
	if !TokenExpired(jwt(time.Now().Add(-time.Hour).Unix()), time.Minute) {
		t.Error("an expired token was reported as valid")
	}
	if !TokenExpired(jwt(time.Now().Add(30*time.Second).Unix()), time.Minute) {
		t.Error("a token inside the skew window was reported as valid")
	}
	if TokenExpired(jwt(time.Now().Add(time.Hour).Unix()), time.Minute) {
		t.Error("a valid token was reported as expired")
	}
	if TokenExpired("opaque-token", time.Minute) {
		t.Error("an unreadable token must be left to the API to reject")
	}
}

func TestAccountID(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"user_01ABC","exp":1}`))
	if got := AccountID("h." + payload + ".s"); got != "user_01ABC" {
		t.Errorf("AccountID = %q", got)
	}
	for _, token := range []string{"", "opaque", "a.b.c", "h." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1}`)) + ".s"} {
		if got := AccountID(token); got != "" {
			t.Errorf("AccountID(%q) = %q, want empty", token, got)
		}
	}
}

// A session stored by someone else is adopted as a refresh only when it is
// the same sign-in. No request is made in any of these cases: the API URL
// points nowhere.
func TestRefreshAdoptsOnlyTheSameSignIn(t *testing.T) {
	t.Setenv("GRANOLA_API_URL", "http://127.0.0.1:1")
	stored := func(generation string) config.Credentials {
		return config.Credentials{AccessToken: "new-access", RefreshToken: "new-refresh", Account: "user-1", Generation: generation}
	}
	held := func(generation string) config.Credentials {
		return config.Credentials{AccessToken: "old-access", RefreshToken: "old-refresh", Account: "user-1", Generation: generation}
	}
	cases := []struct {
		name         string
		held, stored config.Credentials
		wantReplaced bool
	}{
		{"same sign-in, rotated by another process", held("g1"), stored("g1"), false},
		{"signed in again, even as the same account", held("g1"), stored("g2"), true},
		{"no generation on either side", held(""), stored(""), true},
		{"held session has no generation", held(""), stored("g1"), true},
		{"stored session has no generation", held("g1"), stored(""), true},
	}
	for _, c := range cases {
		t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
		if err := config.SaveCredentials(c.stored); err != nil {
			t.Fatal(err)
		}
		got, err := Refresh(context.Background(), c.held)
		if c.wantReplaced {
			if !errors.Is(err, ErrSessionReplaced) {
				t.Errorf("%s: err = %v, want ErrSessionReplaced", c.name, err)
			}
			continue
		}
		if err != nil || got != c.stored {
			t.Errorf("%s: got %+v, %v; want the stored session", c.name, got, err)
		}
	}

	// Signed out meanwhile: there is nothing to refresh into.
	t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
	if _, err := Refresh(context.Background(), held("g1")); !errors.Is(err, ErrSessionReplaced) {
		t.Errorf("signed out: err = %v, want ErrSessionReplaced", err)
	}
}

func TestLoginEndsWhenPastedInputCloses(t *testing.T) {
	launch := launchBrowser
	launchBrowser = func(string) error { return nil }
	t.Cleanup(func() { launchBrowser = launch })
	// The deadline ends a sign-in that keeps waiting, with another error.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := Login(ctx, LoginOptions{In: strings.NewReader(""), Err: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "without an address") {
		t.Fatalf("Login with closed input: %v", err)
	}
}

func TestTokenRequestsNeverFollowARedirectToAnotherOrigin(t *testing.T) {
	var received atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
	}))
	t.Cleanup(other.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusPermanentRedirect)
	}))
	t.Cleanup(server.Close)
	t.Setenv("GRANOLA_API_URL", server.URL)
	if _, _, err := postJSON(context.Background(), "/v1/refresh-access-token", "access", map[string]any{"refresh_token": "refresh"}); err == nil || !strings.Contains(err.Error(), "another origin") {
		t.Fatalf("postJSON across a redirect: %v", err)
	}
	if n := received.Load(); n != 0 {
		t.Fatalf("the other origin received %d requests", n)
	}
}

func TestRefreshThatCannotBeSavedSaysTheSessionIsLost(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the test cannot write to")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"new-refresh"}`)
	}))
	t.Cleanup(server.Close)
	t.Setenv("GRANOLA_API_URL", server.URL)
	home := filepath.Join(t.TempDir(), "granola")
	t.Setenv("GRANOLA_HOME", home)
	held := config.Credentials{AccessToken: "old-access", RefreshToken: "old-refresh", Account: "user-1", Generation: "g1"}
	if err := config.SaveCredentials(held); err != nil {
		t.Fatal(err)
	}
	// Create the lock file, then make the directory read-only: the refresh
	// succeeds and its result cannot be stored.
	release, err := LockSession(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
	if _, err := Refresh(context.Background(), held); err == nil || !strings.Contains(err.Error(), "granola auth login") {
		t.Fatalf("Refresh with an unwritable session file: %v", err)
	}
}

func TestClientHeadersNameACommandLineClient(t *testing.T) {
	t.Setenv("GRANOLA_APP_VERSION", "9.9.9")
	h := http.Header{}
	SetClientHeaders(h)
	want := map[string]string{
		"X-App-Version":         "9.9.9",
		"X-Client-Version":      "9.9.9",
		"X-Client-Type":         "cli",
		"X-Client-Platform":     runtime.GOOS,
		"X-Client-Architecture": runtime.GOARCH,
	}
	for name, value := range want {
		if got := h.Get(name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
	if id := h.Get("X-Client-Id"); !strings.HasPrefix(id, "kevinngr-granola-cli-") {
		t.Errorf("X-Client-Id = %q", id)
	}
	if agent := h.Get("User-Agent"); !strings.HasPrefix(agent, "Granola/9.9.9 kevinngr-granola-cli/") {
		t.Errorf("User-Agent = %q", agent)
	}
	if len(h) != 7 {
		t.Errorf("%d headers set, want 7: %v", len(h), h)
	}
}
