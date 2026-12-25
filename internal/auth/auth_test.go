package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// stubTabs replaces the tab reader with one that returns each of rounds in
// turn, then an error.
func stubTabs(t *testing.T, rounds ...[]string) *atomic.Int32 {
	t.Helper()
	read, every := browserTabs, tabsEvery
	t.Cleanup(func() { browserTabs, tabsEvery = read, every })
	tabsEvery = time.Millisecond
	var calls atomic.Int32
	browserTabs = func(context.Context, string) ([]string, error) {
		n := int(calls.Add(1))
		if n > len(rounds) {
			return nil, errors.New("the browser's tabs cannot be read")
		}
		return rounds[n-1], nil
	}
	return &calls
}

// stubDefaultBrowser makes sign-in find this default browser, or none that
// can list its tabs. It returns how often sign-in looked for one.
func stubDefaultBrowser(t *testing.T, found browser, ok bool) *atomic.Int32 {
	t.Helper()
	lookup := defaultBrowser
	t.Cleanup(func() { defaultBrowser = lookup })
	var calls atomic.Int32
	defaultBrowser = func(context.Context, string) (browser, bool) {
		calls.Add(1)
		return found, ok
	}
	return &calls
}

const testBrowser = "com.example.Browser"

func TestWatchBrowserFindsOnlyThisSignInsPage(t *testing.T) {
	const mine = "https://granola.ai/app-redirect?code=C1&signInClickId=abc-123"
	calls := stubTabs(t,
		[]string{""},
		[]string{"https://example.com/", "https://granola.ai/app-redirect?code=C9&signInClickId=someone-else", "https://granola.ai/app-redirect?signInClickId=abc-123"},
		[]string{"https://example.com/?next=" + mine, mine},
	)
	found := make(chan string, 1)
	if !watchBrowser(context.Background(), testBrowser, "abc-123", found) {
		t.Fatal("watchBrowser stopped without the page")
	}
	if got := <-found; got != mine {
		t.Errorf("watchBrowser sent %q", got)
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("the browser's tabs were read %d times, want 3", n)
	}
}

func TestWatchBrowserStopsWhenTabsCannotBeReadOrSignInIsOver(t *testing.T) {
	stubTabs(t, []string{"https://example.com/"})
	found := make(chan string, 1)
	if watchBrowser(context.Background(), testBrowser, "abc-123", found) {
		t.Error("watchBrowser reported a page after the tabs could not be read")
	}
	stubTabs(t, nil, nil, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if watchBrowser(ctx, testBrowser, "abc-123", found) || len(found) != 0 {
		t.Error("watchBrowser carried on after the sign-in was over")
	}
}

func TestParseDefaultBrowser(t *testing.T) {
	cases := []struct {
		out  string
		want browser
		ok   bool
	}{
		{"com.brave.Browser\nBrave Browser.app\n", browser{Name: "Brave Browser", ID: "com.brave.Browser"}, true},
		{"com.apple.Safari\nSafari.app", browser{Name: "Safari", ID: "com.apple.Safari"}, true},
		{"com.example.app\n", browser{Name: "your browser", ID: "com.example.app"}, true},
		{"com.example.app\nRed\x1b[31m Name.app", browser{Name: "Red[31m Name", ID: "com.example.app"}, true},
		{"", browser{}, false},
		{"\nBrave Browser.app", browser{}, false},
		{"com.example app\nSpaced.app", browser{}, false},
		// A bundle ID goes into a script, so nothing that could end the
		// string it sits in is let through.
		{"com.example\" & (do shell script \"id\") & \"\nQuoted.app", browser{}, false},
	}
	for _, c := range cases {
		got, ok := parseDefaultBrowser(c.out)
		if got != c.want || ok != c.ok {
			t.Errorf("parseDefaultBrowser(%q) = %+v, %v; want %+v, %v", c.out, got, ok, c.want, c.ok)
		}
	}
}

// The real tab reader turns down anything but a bundle ID before it runs a
// script, on every platform.
func TestBrowserTabsRefusesAnythingButABundleID(t *testing.T) {
	for _, id := range []string{"", "Brave Browser", `x" & (do shell script "id") & "`} {
		if _, err := browserTabs(context.Background(), id); err == nil {
			t.Errorf("browserTabs(%q) ran", id)
		}
	}
	if got := tabsScript(testBrowser); strings.Count(got, `application id "`+testBrowser+`"`) != 2 {
		t.Errorf("tabsScript does not name the browser by its ID:\n%s", got)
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

// Sign-in opens in the default browser and takes the address from that
// browser's tabs, with nothing pasted.
func TestLoginReadsTheAddressFromTheDefaultBrowser(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/workos-auth-complete" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"access_token":"A","refresh_token":"R"}`)
	}))
	defer server.Close()
	t.Setenv("GRANOLA_API_URL", server.URL)
	stubDefaultBrowser(t, browser{Name: "Test Browser", ID: testBrowser}, true)

	var opened, asked atomic.Value
	launch := launchBrowser
	launchBrowser = func(address string) error {
		opened.Store(address)
		return nil
	}
	t.Cleanup(func() { launchBrowser = launch })

	// The browser ends on Granola's page for the attempt that was opened.
	read, every := browserTabs, tabsEvery
	t.Cleanup(func() { browserTabs, tabsEvery = read, every })
	tabsEvery = time.Millisecond
	browserTabs = func(_ context.Context, id string) ([]string, error) {
		asked.Store(id)
		address, _ := opened.Load().(string)
		u, err := url.Parse(address)
		if err != nil {
			return nil, err
		}
		return []string{"https://example.com/", "https://www.granola.ai/app-redirect?code=C1&signInClickId=" + u.Query().Get("sign_in_click_id")}, nil
	}

	// Nothing is pasted: the input stays open and silent.
	in, hold := io.Pipe()
	defer hold.Close()
	var said bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	creds, err := Login(ctx, LoginOptions{ReadBrowser: true, In: in, Err: &said})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if creds.AccessToken != "A" || creds.RefreshToken != "R" {
		t.Errorf("Login returned %+v", creds)
	}
	if address, _ := opened.Load().(string); !strings.HasPrefix(address, server.URL+"/v1/auth?") {
		t.Errorf("the default browser was sent to %q", address)
	}
	if id, _ := asked.Load().(string); id != testBrowser {
		t.Errorf("tabs were read from %q, want the default browser %q", id, testBrowser)
	}
	if !strings.Contains(said.String(), "picks up that page's address from Test Browser") {
		t.Errorf("sign-in did not name the browser it reads:\n%s", said.String())
	}
}

// Without a browser to read, sign-in asks for the address and reads no tabs.
func TestLoginAsksForTheAddressWithoutABrowserToRead(t *testing.T) {
	launch := launchBrowser
	launchBrowser = func(string) error { return nil }
	t.Cleanup(func() { launchBrowser = launch })
	read := browserTabs
	t.Cleanup(func() { browserTabs = read })
	var tabReads atomic.Int32
	browserTabs = func(context.Context, string) ([]string, error) {
		tabReads.Add(1)
		return nil, errors.New("no tabs should be read")
	}
	cases := []struct {
		name        string
		readBrowser bool
		found       bool
		wantLookups int32
	}{
		{"the default browser cannot list its tabs", true, false, 1},
		{"reading the browser is turned off", false, true, 0},
	}
	for _, c := range cases {
		lookups := stubDefaultBrowser(t, browser{Name: "Test Browser", ID: testBrowser}, c.found)
		var said bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := Login(ctx, LoginOptions{ReadBrowser: c.readBrowser, In: strings.NewReader(""), Err: &said})
		cancel()
		if err == nil || !strings.Contains(err.Error(), "without an address") {
			t.Errorf("%s: Login: %v", c.name, err)
		}
		if n := lookups.Load(); n != c.wantLookups {
			t.Errorf("%s: looked for the default browser %d times, want %d", c.name, n, c.wantLookups)
		}
		if n := tabReads.Load(); n != 0 {
			t.Errorf("%s: read the browser's tabs %d times", c.name, n)
		}
		if out := said.String(); !strings.Contains(out, "paste it here") || strings.Contains(out, "picks up") {
			t.Errorf("%s: sign-in said:\n%s", c.name, out)
		}
	}
}

// Cancelling while the default browser is looked up ends sign-in before a
// page opens.
func TestLoginCancelledDuringTheBrowserLookupOpensNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lookup := defaultBrowser
	t.Cleanup(func() { defaultBrowser = lookup })
	defaultBrowser = func(context.Context, string) (browser, bool) {
		cancel()
		return browser{}, false
	}
	launched := false
	launch := launchBrowser
	t.Cleanup(func() { launchBrowser = launch })
	launchBrowser = func(string) error {
		launched = true
		return nil
	}
	_, err := Login(ctx, LoginOptions{ReadBrowser: true, In: strings.NewReader(""), Err: io.Discard})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Login: %v, want %v", err, context.Canceled)
	}
	if launched {
		t.Error("the browser was opened after sign-in was cancelled")
	}
}

// The browser that is looked up is the one that opens the sign-in address,
// which macOS can choose differently for http and https.
func TestLoginLooksUpTheBrowserForTheAddressItOpens(t *testing.T) {
	t.Setenv("GRANOLA_API_URL", "http://127.0.0.1:1")
	var lookedUp, opened string
	lookup := defaultBrowser
	t.Cleanup(func() { defaultBrowser = lookup })
	defaultBrowser = func(_ context.Context, address string) (browser, bool) {
		lookedUp = address
		return browser{}, false
	}
	launch := launchBrowser
	t.Cleanup(func() { launchBrowser = launch })
	launchBrowser = func(address string) error {
		opened = address
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = Login(ctx, LoginOptions{ReadBrowser: true, In: strings.NewReader(""), Err: io.Discard})
	if opened == "" || lookedUp != opened {
		t.Errorf("looked up the browser for %q, but opened %q", lookedUp, opened)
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
