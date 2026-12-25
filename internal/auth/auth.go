// Package auth signs in to Granola and keeps the session fresh.
//
// Granola has no public API for personal accounts. This talks to the same
// private endpoints the desktop app uses, so any of it can change without
// notice.
package auth

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/kevinngr/granola-cli/internal/config"
	"github.com/kevinngr/granola-cli/internal/debug"
	"github.com/kevinngr/granola-cli/internal/lock"
	"github.com/kevinngr/granola-cli/internal/version"
)

const (
	// The desktop app version the API is told about. Granola may reject old
	// versions; GRANOLA_APP_VERSION overrides it without a rebuild.
	defaultAppVersion = "7.0.0"
	defaultClientID   = "client_GranolaMac"
	loginTimeout      = 5 * time.Minute
	requestTimeout    = 15 * time.Second
)

// ErrSessionExpired means Granola rejected the refresh token and the user
// has to sign in again.
var ErrSessionExpired = errors.New("the Granola session has expired")

// ErrSessionReplaced means another sign-in replaced the stored session while
// this command was running. The command must stop: carrying on with the new
// session would read one account's meetings into work started for another.
var ErrSessionReplaced = errors.New("the Granola session was replaced by another sign-in")

func APIOrigin() string { return config.APIOrigin() }

func appVersion() string {
	if v := os.Getenv("GRANOLA_APP_VERSION"); v != "" {
		return v
	}
	return defaultAppVersion
}

func clientPlatform() string {
	switch runtime.GOOS {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	default:
		return runtime.GOOS
	}
}

// SameOriginRedirect is the redirect policy for every request that carries
// tokens. Go repeats a POST body on a 307 or 308, so a redirect to another
// scheme, host or port would hand that server the refresh token.
func SameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	first := via[0].URL
	if req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
		return fmt.Errorf("refused a redirect from %s to another origin", first.Host)
	}
	return nil
}

var tokenClient = &http.Client{CheckRedirect: SameOriginRedirect}

// cliName is how this client names itself to Granola.
const cliName = "kevinngr-granola-cli"

// SetClientHeaders tells Granola what is calling: a command-line client, the
// app version it speaks for, and the platform it runs on. The CLI does not
// pose as the desktop app.
func SetClientHeaders(h http.Header) {
	app := appVersion()
	h.Set("User-Agent", fmt.Sprintf("Granola/%s %s/%s (%s)", app, cliName, version.Version, clientPlatform()))
	h.Set("X-Client-Type", "cli")
	h.Set("X-Client-Id", cliName+"-"+version.Version)
	h.Set("X-Client-Platform", runtime.GOOS)
	h.Set("X-Client-Architecture", runtime.GOARCH)
	h.Set("X-Client-Version", app)
	h.Set("X-App-Version", app)
}

type LoginOptions struct {
	Provider string // google (default) or microsoft
	// ReadBrowser lets the CLI find the page sign-in ended on among the
	// default browser's tabs, on macOS. Without it, on other platforms, and
	// with a browser that cannot list its tabs, the address is pasted.
	ReadBrowser bool
	In          io.Reader
	Err         io.Writer
}

// A grant is what Granola hands the browser when sign-in succeeds: a one-time
// code, and the ID of the attempt it answers. It arrives in the address of
// the page the browser ends on.
type grant struct {
	Code        string
	Attempt     string
	SSO         bool
	SSOCode     string
	AuthContext string
}

var (
	errNotLanding   = errors.New("that is not the address of the page Granola ends sign-in on: paste the whole address from the browser's address bar")
	errNoGrant      = errors.New("that address has no sign-in code in it: paste the whole address, including everything after the ? or #")
	errOtherAttempt = errors.New("that address is from a different sign-in attempt: run granola auth login again")
)

// readGrant takes the address of the page sign-in ended on and returns the
// grant in it. It accepts only Granola's own landing page or app link, and
// only for the attempt this process started: anything else could hand the
// CLI a code that belongs to another sign-in.
func readGrant(address, attempt string) (grant, error) {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || !isLanding(u) {
		return grant{}, errNotLanding
	}
	values := landingValues(u)
	g := grant{
		Code:        values.Get("code"),
		Attempt:     values.Get("signInClickId"),
		SSO:         values.Get("sso") == "true",
		SSOCode:     values.Get("ssoCode"),
		AuthContext: values.Get("authContext"),
	}
	switch {
	case g.Code == "" || g.Attempt == "":
		return grant{}, errNoGrant
	case g.Attempt != attempt:
		return grant{}, errOtherAttempt
	}
	return g, nil
}

// isLanding reports whether u is where Granola sends the browser after
// sign-in: the web page that opens the desktop app, or the app link itself.
// An address that carries a user name is refused: Granola never sends one.
func isLanding(u *url.URL) bool {
	if u.User != nil {
		return false
	}
	switch u.Scheme {
	case "granola":
		return u.Host == "login-complete"
	case "https":
		return (u.Host == "granola.ai" || u.Host == "www.granola.ai") && u.Path == "/app-redirect"
	}
	return false
}

// landingValues collects the sign-in values from the address. Granola has
// put them in the query, in the fragment, and in the fragment behind a route
// ("#/login?code=..."). Where the query and the fragment both carry a name,
// the query's value is the one used.
func landingValues(u *url.URL) url.Values {
	values := u.Query()
	tail := u.EscapedFragment()
	// What precedes a "?" is a route only if it holds no value of its own.
	// Otherwise the "?" is part of a value.
	if route, rest, found := strings.Cut(tail, "?"); found && !strings.Contains(route, "=") {
		tail = rest
	}
	inFragment, err := url.ParseQuery(tail)
	if err != nil {
		return values
	}
	for name, value := range inFragment {
		if !values.Has(name) {
			values[name] = value
		}
	}
	return values
}

// Login runs the browser sign-in (PKCE) and returns a new session. It does
// not store it.
func Login(ctx context.Context, o LoginOptions) (config.Credentials, error) {
	provider := o.Provider
	if provider == "" {
		provider = "google"
	}
	if provider != "google" && provider != "microsoft" {
		return config.Credentials{}, fmt.Errorf("unknown provider %q: use google or microsoft", provider)
	}
	verifier, err := randomToken(32)
	if err != nil {
		return config.Credentials{}, err
	}
	sum := sha256.Sum256([]byte(verifier))
	attempt, err := uuid4()
	if err != nil {
		return config.Credentials{}, err
	}
	query := url.Values{
		"dev":              {"false"},
		"code_challenge":   {base64.RawURLEncoding.EncodeToString(sum[:])},
		"platform":         {clientPlatform()},
		"version":          {appVersion()},
		"sign_in_click_id": {attempt},
		"intent":           {"download"},
		"provider":         {provider},
		"redirect":         {"https://notes.granola.ai/#/login-in-progress"},
	}
	authURL := APIOrigin() + "/v1/auth?" + query.Encode()

	ctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	// Sign-in opens in the default browser, whichever that is. Where that
	// browser can list its tabs the address is read from it, and otherwise
	// it is pasted.
	var reads browser
	auto := false
	if o.ReadBrowser {
		reads, auto = defaultBrowser(ctx, authURL)
		if ctx.Err() != nil {
			return config.Credentials{}, ctx.Err()
		}
	}
	if err := launchBrowser(authURL); err != nil {
		fmt.Fprintln(o.Err, "Could not open a browser. Open this address yourself:")
	}
	fmt.Fprintf(o.Err, "Sign-in address:\n  %s\n\n", authURL)
	if auto {
		fmt.Fprintf(o.Err, "Sign in using %s. The last page is titled \"Opening Granola\": keep it open.\n", reads.Name)
		fmt.Fprintf(o.Err, "granola picks up that page's address from %s. The first time, macOS asks whether to allow that.\n", reads.Name)
		fmt.Fprintln(o.Err, "Should it not, copy the page's address, paste it here and press Enter:")
	} else {
		fmt.Fprintln(o.Err, "Sign in using the browser. The last page is titled \"Opening Granola\".")
		fmt.Fprintln(o.Err, "Copy that page's address, paste it here and press Enter:")
	}

	// The address can come from the browser or from pasted input. Each
	// source reports when it ends without one, so sign-in stops as soon as
	// none is left instead of waiting out the timeout.
	results := make(chan string, 2)
	ended := make(chan struct{}, 2)
	sources := 1
	if auto {
		sources++
		go func() {
			if !watchBrowser(ctx, reads.ID, attempt, results) {
				ended <- struct{}{}
			}
		}()
	}
	go func() {
		reader := bufio.NewReader(o.In)
		for {
			line, err := reader.ReadString('\n')
			if line = strings.TrimSpace(line); line != "" {
				results <- line
				return
			}
			if err != nil {
				ended <- struct{}{}
				return
			}
		}
	}()

	var raw string
	for raw == "" {
		select {
		case raw = <-results:
		case <-ended:
			if sources--; sources == 0 {
				return config.Credentials{}, errors.New("sign-in ended without an address: run granola auth login again and paste the address of the \"Opening Granola\" page")
			}
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return config.Credentials{}, errors.New("gave up waiting for sign-in after five minutes: run granola auth login again")
			}
			return config.Credentials{}, ctx.Err()
		}
	}
	g, err := readGrant(raw, attempt)
	if err != nil {
		return config.Credentials{}, err
	}

	body := map[string]any{
		"code":          g.Code,
		"codeVerifier":  verifier,
		"platform":      clientPlatform(),
		"isDev":         false,
		"sso":           g.SSO,
		"ssoCode":       g.SSOCode,
		"signInClickId": g.Attempt,
	}
	if g.AuthContext != "" {
		body["authContext"] = g.AuthContext
	}
	status, data, err := postJSON(ctx, "/v1/workos-auth-complete", "", body)
	if err != nil {
		return config.Credentials{}, fmt.Errorf("Granola could not be reached to finish sign-in: check the network and run granola auth login again (%w)", err)
	}
	if status < 200 || status > 299 {
		return config.Credentials{}, fmt.Errorf("Granola turned the sign-in down (HTTP %d): run granola auth login again", status)
	}
	creds, ok := parseTokens(data)
	if !ok || creds.AccessToken == "" || creds.RefreshToken == "" {
		return config.Credentials{}, errors.New("sign-in went through, but Granola's reply held no session: run granola auth login again")
	}
	return creds, nil
}

// LockSession takes the lock that every change to the stored session holds:
// sign-in, sign-out, token refresh, and writing synced meetings into the
// session's local copy. Holding it means the stored session cannot change
// until it is released. Do not call the API through a Client while holding
// it: a token refresh would wait for the same lock.
func LockSession(ctx context.Context) (release func(), err error) {
	dir, err := config.Dir()
	if err != nil {
		return nil, err
	}
	release, err = lock.Acquire(ctx, filepath.Join(dir, "session.lock"), 30*time.Second)
	if errors.Is(err, lock.ErrBusy) {
		return nil, errors.New("another granola command is using the session: try again")
	}
	return release, err
}

// SameGeneration reports whether two generations name one sign-in. An empty
// generation is never the same as anything: a session stored without one
// cannot be told apart from another user's.
func SameGeneration(a, b string) bool {
	return a != "" && a == b
}

// NewGeneration returns the random ID a new sign-in is stored under.
func NewGeneration() (string, error) {
	return randomToken(16)
}

// Refresh exchanges the refresh token for a new session and stores it. It
// holds the session lock from reading the stored session to saving the new
// one, so a sign-in or sign-out cannot land in between and be undone by the
// save. Refresh tokens are single-use: a process that waited for the lock
// reuses what the winner stored.
func Refresh(ctx context.Context, stale config.Credentials) (config.Credentials, error) {
	unlock, err := LockSession(ctx)
	if err != nil {
		return config.Credentials{}, err
	}
	defer unlock()

	current, ok, err := config.LoadCredentials()
	if err != nil {
		return config.Credentials{}, err
	}
	if !ok {
		return config.Credentials{}, ErrSessionReplaced
	}
	if !SameGeneration(current.Generation, stale.Generation) {
		return config.Credentials{}, ErrSessionReplaced
	}
	if current.AccessToken != stale.AccessToken || current.RefreshToken != stale.RefreshToken {
		return current, nil
	}
	if current.RefreshToken == "" {
		return config.Credentials{}, ErrSessionExpired
	}
	status, data, err := postJSON(ctx, "/v1/refresh-access-token", current.AccessToken, map[string]any{"refresh_token": current.RefreshToken})
	if err != nil {
		return config.Credentials{}, fmt.Errorf("the Granola session could not be renewed: %w", err)
	}
	if status == 400 || status == 401 || status == 403 {
		return config.Credentials{}, ErrSessionExpired
	}
	if status < 200 || status > 299 {
		return config.Credentials{}, fmt.Errorf("the Granola session could not be renewed (HTTP %d)", status)
	}
	fresh, ok := parseTokens(data)
	if !ok || fresh.AccessToken == "" {
		return config.Credentials{}, errors.New("Granola answered the session renewal without a new session")
	}
	if fresh.RefreshToken == "" {
		fresh.RefreshToken = current.RefreshToken
	}
	if current.ClientID != "" {
		fresh.ClientID = current.ClientID
	}
	fresh.Account = current.Account
	fresh.Generation = current.Generation
	// The refresh token just used is spent. If the new one cannot be stored
	// the session is lost, so the save is retried before giving up.
	var saveErr error
	for attempt := range 3 {
		if attempt > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		if saveErr = config.SaveCredentials(fresh); saveErr == nil {
			return fresh, nil
		}
	}
	return config.Credentials{}, fmt.Errorf("the session was refreshed but could not be saved, so it is lost: run granola auth login (%w)", saveErr)
}

// parseTokens reads a token response. Granola has returned the tokens at the
// top level, under "workos_tokens" and under "tokens", sometimes as a JSON
// string inside the JSON.
func parseTokens(data []byte) (config.Credentials, bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return config.Credentials{}, false
	}
	for _, key := range []string{"workos_tokens", "tokens"} {
		if raw, ok := top[key]; ok {
			if creds, ok := tokensIn(raw); ok && creds.AccessToken != "" {
				return creds, true
			}
		}
	}
	return tokensIn(data)
}

// tokensIn reads one set of tokens, given as a JSON object or as a JSON
// string that holds one.
func tokensIn(raw json.RawMessage) (config.Credentials, bool) {
	var nested string
	if json.Unmarshal(raw, &nested) == nil {
		raw = json.RawMessage(nested)
	}
	var tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ClientID     string `json:"client_id"`
	}
	if err := json.Unmarshal(raw, &tokens); err != nil {
		return config.Credentials{}, false
	}
	if tokens.AccessToken == "" && tokens.RefreshToken == "" {
		return config.Credentials{}, false
	}
	if tokens.ClientID == "" {
		tokens.ClientID = defaultClientID
	}
	return config.Credentials{AccessToken: tokens.AccessToken, RefreshToken: tokens.RefreshToken, ClientID: tokens.ClientID}, true
}

// UserEmail asks Granola who an access token belongs to. It returns "" when
// that cannot be determined. It talks to the API directly, with no refresh,
// so it is safe during sign-in, before the session is stored.
func UserEmail(ctx context.Context, accessToken string) string {
	status, data, err := postJSON(ctx, "/v1/get-user-info", accessToken, map[string]any{})
	if err != nil || status < 200 || status > 299 {
		return ""
	}
	return EmailFromUserInfo(data)
}

// EmailFromUserInfo reads the account email from a user-info response.
func EmailFromUserInfo(data []byte) string {
	var res map[string]json.RawMessage
	if json.Unmarshal(data, &res) != nil {
		return ""
	}
	var email string
	if json.Unmarshal(res["email"], &email) == nil && email != "" {
		return email
	}
	var user struct {
		Email string `json:"email"`
	}
	_ = json.Unmarshal(res["user"], &user)
	return user.Email
}

// TokenExpired reports whether a JWT access token expires within skew. A
// token that cannot be read is treated as valid: the API's 401 is then the
// authority.
func TokenExpired(token string, skew time.Duration) bool {
	claims, ok := tokenClaims(token)
	if !ok || claims.Exp == 0 {
		return false
	}
	return time.Now().Add(skew).After(time.Unix(int64(claims.Exp), 0))
}

// AccountID returns the user the access token was issued to, or "" when the
// token cannot be read.
func AccountID(token string) string {
	claims, _ := tokenClaims(token)
	return claims.Sub
}

type jwtClaims struct {
	Exp float64 `json:"exp"`
	Sub string  `json:"sub"`
}

// tokenClaims reads a JWT's payload without verifying it. That is enough
// here: the claims only schedule a refresh and name a cache directory, and
// the API remains the authority on whether the token is valid.
func tokenClaims(token string) (jwtClaims, bool) {
	var claims jwtClaims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return claims, false
	}
	if json.Unmarshal(payload, &claims) != nil {
		return jwtClaims{}, false
	}
	return claims, true
}

func postJSON(ctx context.Context, path, bearer string, body any) (int, []byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, APIOrigin()+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	SetClientHeaders(req.Header)
	req.Header.Set("X-Granola-Platform", clientPlatform())
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := tokenClient.Do(req)
	if err != nil {
		debug.Logf("POST %s failed: %v", path, err)
		return 0, nil, err
	}
	defer res.Body.Close()
	// Status only: these responses carry tokens.
	debug.Logf("POST %s -> %d", path, res.StatusCode)
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, data, err
}

// launchBrowser is a variable so tests do not open a browser.
var launchBrowser = openBrowser

// openBrowser starts the system's opener and does not wait for it: xdg-open
// can stay attached until the browser itself exits. An error means the
// opener could not be started.
func openBrowser(target string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// A browser is an application that opens web addresses and can be asked for
// the addresses of its open tabs.
type browser struct {
	Name string // as the user knows it, such as "Brave Browser"
	ID   string // its bundle ID, such as "com.brave.Browser"
}

// defaultBrowserScript prints the bundle ID and the file name of the
// application macOS opens the address in its first argument with. It asks
// macOS, not the application, so it starts nothing and needs no permission.
const defaultBrowserScript = `ObjC.import("AppKit");
function run(argv) {
	var app = $.NSWorkspace.sharedWorkspace.URLForApplicationToOpenURL($.NSURL.URLWithString(argv[0]));
	return app.isNil() ? "" : $.NSBundle.bundleWithURL(app).bundleIdentifier.js + "\n" + app.lastPathComponent.js;
}`

// canListTabsScript only defines a handler. Running it compiles the request
// for tabs against the application's own vocabulary and sends the
// application nothing, so it fails for an application with no tabs to ask
// for, without starting it or asking the user for anything.
func canListTabsScript(id string) string {
	return fmt.Sprintf(`on tabAddresses()
	tell application id %q to return URL of every tab of every window
end tabAddresses`, id)
}

// tabsScript prints the address of every open tab of an application, one per
// line. It only asks: which tab matters is decided in Go, by the check a
// pasted address goes through. The application is not started if it is not
// running.
func tabsScript(id string) string {
	return fmt.Sprintf(`if application id %q is running then
	tell application id %q to set addresses to URL of every tab of every window
	set AppleScript's text item delimiters to linefeed
	return addresses as text
end if`, id, id)
}

// validBundleID reports whether id can go into a script as it is: letters,
// digits, dots and hyphens, which is all a bundle ID may hold.
func validBundleID(id string) bool {
	if id == "" || len(id) > 155 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-':
		default:
			return false
		}
	}
	return true
}

// parseDefaultBrowser reads what defaultBrowserScript printed.
func parseDefaultBrowser(out string) (browser, bool) {
	id, file, _ := strings.Cut(strings.TrimSpace(out), "\n")
	id = strings.TrimSpace(id)
	if !validBundleID(id) {
		return browser{}, false
	}
	// The name is only shown to the user, so it keeps what can be printed.
	name := strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.TrimSuffix(strings.TrimSpace(file), ".app"))
	if name == "" {
		name = "your browser"
	}
	return browser{Name: name, ID: id}, true
}

// browserCheck bounds finding the default browser, which runs before the
// sign-in page opens.
const browserCheck = 5 * time.Second

// defaultBrowser returns the application macOS opens address with, when it
// can list its tabs. It reports false on other platforms, and for a browser
// that cannot. It is a variable so tests do not run scripts.
var defaultBrowser = func(ctx context.Context, address string) (browser, bool) {
	if runtime.GOOS != "darwin" {
		return browser{}, false
	}
	// macOS picks the browser by scheme, so a fixed address with the same
	// scheme stands in for the real one.
	u, err := url.Parse(address)
	if err != nil {
		return browser{}, false
	}
	var sample string
	switch u.Scheme {
	case "https":
		sample = "https://www.granola.ai/"
	case "http":
		sample = "http://www.granola.ai/"
	default:
		return browser{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, browserCheck)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", defaultBrowserScript, sample).Output()
	if err != nil {
		return browser{}, false
	}
	found, ok := parseDefaultBrowser(string(out))
	if !ok {
		return browser{}, false
	}
	if exec.CommandContext(ctx, "/usr/bin/osascript", "-e", canListTabsScript(found.ID)).Run() != nil {
		return browser{}, false
	}
	return found, true
}

// browserTabs returns the address of every open tab of the browser with this
// bundle ID. It is a variable so tests do not run AppleScript. It waits as
// long as the sign-in does: the first call blocks while macOS asks the user
// whether to allow it.
var browserTabs = func(ctx context.Context, id string) ([]string, error) {
	if !validBundleID(id) {
		return nil, fmt.Errorf("%q is not a bundle ID", id)
	}
	out, err := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", tabsScript(id)).Output()
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n"), nil
}

// tabsEvery is how often the browser's tabs are read.
var tabsEvery = time.Second

// watchBrowser reads the browser's tabs until one of them is the page this
// sign-in ended on, and sends that page's address. It reports false when it
// stops without one: the tabs cannot be read (the user declined, or
// AppleScript failed), or the sign-in is over. Pasting the address still
// works then.
func watchBrowser(ctx context.Context, id, attempt string, found chan<- string) bool {
	tick := time.NewTicker(tabsEvery)
	defer tick.Stop()
	for {
		tabs, err := browserTabs(ctx, id)
		if err != nil {
			return false
		}
		for _, address := range tabs {
			if _, err := readGrant(address, attempt); err == nil {
				found <- address
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
}

func randomToken(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func uuid4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
