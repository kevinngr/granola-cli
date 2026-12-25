package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kevinngr/granola-cli/internal/config"
	"github.com/kevinngr/granola-cli/internal/store"
)

const newID = "33333333-eeee-4eee-8eee-000000000005"

// listingWithNewMeeting is a listing that holds a meeting recorded after the
// first sync, beside the one that was already there.
const listingWithNewMeeting = `{"docs":[
	{"id":"` + newID + `","title":"Budget Review","created_at":"2026-12-01T10:00:00Z","updated_at":"2026-12-01T10:00:00Z","user_id":"u-1"},
	{"id":"` + ownID + `","title":"Q4 Planning","created_at":"2026-11-20T10:00:00Z","updated_at":"2026-11-20T10:00:00Z","user_id":"u-1"}
]}`

// ageLocalCopy moves the last sync into the past.
func ageLocalCopy(t *testing.T, by time.Duration) *store.Store {
	t.Helper()
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	state := st.State()
	if state.LastSync.IsZero() {
		t.Fatal("there is no sync to age")
	}
	whole := state.Complete()
	state.LastSync = state.LastSync.Add(-by)
	if whole {
		state.FullSync = state.LastSync
	}
	if err := st.SaveState(state); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestAutoSyncIsOffUntilChosen(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync")
	ageLocalCopy(t, time.Hour)
	before := fake.requests.Load()
	mustRun(t, "meetings")
	mustRun(t, "search", "pricing")
	if after := fake.requests.Load(); after != before {
		t.Fatalf("an old local copy made %d requests with auto sync never chosen, want 0", after-before)
	}
}

func TestAutoSyncRefreshesAnOldCopyBeforeListingAndSearching(t *testing.T) {
	for _, command := range [][]string{{"meetings"}, {"search", "budget"}} {
		t.Run(command[0], func(t *testing.T) {
			fake := setup(t)
			mustRun(t, "sync")
			mustRun(t, "config", "auto-sync", "on")

			// A copy that was just synced is read as it is.
			before := fake.requests.Load()
			mustRun(t, command...)
			if after := fake.requests.Load(); after != before {
				t.Fatalf("a fresh copy made %d requests, want 0", after-before)
			}

			st := ageLocalCopy(t, time.Hour)
			fake.listBody.Store(listingWithNewMeeting)
			code, stdout, stderr := run(t, command...)
			if code != exitOK || !strings.Contains(stdout, "Budget Review") {
				t.Fatalf("exit %d, the meeting recorded since the last sync is missing:\n%s%s", code, stdout, stderr)
			}
			if !strings.Contains(stderr, "Checking Granola for new meetings") {
				t.Errorf("stderr does not say why the command waited: %q", stderr)
			}
			if age := time.Since(st.State().LastSync); age > time.Minute {
				t.Errorf("the last sync is %s old after an automatic sync", age)
			}

			// The sync that just ran is not repeated by the next command.
			before = fake.requests.Load()
			mustRun(t, command...)
			if after := fake.requests.Load(); after != before {
				t.Fatalf("the command after an automatic sync made %d requests, want 0", after-before)
			}
		})
	}
}

func TestAutoSyncKeepsCachedOffline(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync")
	mustRun(t, "config", "auto-sync", "on")
	ageLocalCopy(t, time.Hour)
	before := fake.requests.Load()
	mustRun(t, "meetings", "--cached")
	mustRun(t, "meeting", ownID, "--cached")
	mustRun(t, "transcript", ownID, "--cached")
	if after := fake.requests.Load(); after != before {
		t.Fatalf("--cached made %d requests with auto sync on, want 0", after-before)
	}
}

func TestAutoSyncJSONStaysClean(t *testing.T) {
	setup(t)
	mustRun(t, "sync")
	mustRun(t, "config", "auto-sync", "on")
	ageLocalCopy(t, time.Hour)
	code, stdout, stderr := run(t, "--agent", "search", "pricing")
	if code != exitOK || stderr != "" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(stdout), &data); err != nil {
		t.Fatalf("output is not one JSON value: %v\n%s", err, stdout)
	}
	if _, present := data["warnings"]; present {
		t.Errorf("a successful automatic sync left warnings: %v", data["warnings"])
	}
}

func TestAutoSyncRepeatsTheScopeOfTheLastSync(t *testing.T) {
	setup(t)
	mustRun(t, "sync", "--no-transcripts", "--since", "2026-11-01")
	mustRun(t, "config", "auto-sync", "on")
	st := ageLocalCopy(t, time.Hour)
	mustRun(t, "meetings")

	state := st.State()
	if time.Since(state.LastSync) > time.Minute {
		t.Fatal("the automatic sync did not run")
	}
	if !state.NoTranscripts || state.Since != "2026-11-01" {
		t.Errorf("scope after the automatic sync = since %q, no transcripts %v; want the last sync's", state.Since, state.NoTranscripts)
	}
	m, err := st.Get(ownID)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Transcript) != 0 {
		t.Error("an automatic sync downloaded a transcript after a sync that asked for none")
	}

	// A plain sync widens the scope again, for itself and for what follows.
	mustRun(t, "sync")
	if state := st.State(); state.NoTranscripts || state.Since != "" {
		t.Errorf("scope after a plain sync = since %q, no transcripts %v", state.Since, state.NoTranscripts)
	}
}

func TestAutoSyncFailureAnswersFromTheLocalCopy(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync")
	mustRun(t, "config", "auto-sync", "on")
	st := ageLocalCopy(t, time.Hour)
	synced := st.State().LastSync
	// Longer than the CLI waits, so the listing fails at once.
	fake.retryAfter.Store("3600")

	code, stdout, stderr := run(t, "meetings")
	if code != exitOK || !strings.Contains(stdout, "Q4 Planning") || !strings.Contains(stdout, "Warning: Auto sync failed") || !strings.Contains(stdout, "synced 1h ago") {
		t.Fatalf("exit %d, want the old listing under a warning:\n%s%s", code, stdout, stderr)
	}
	if !st.State().LastSync.Equal(synced) {
		t.Error("a failed automatic sync moved the last sync")
	}

	// The failure is not tried again by the next command.
	before := fake.requests.Load()
	out := mustRun(t, "--agent", "search", "pricing")
	if after := fake.requests.Load(); after != before {
		t.Fatalf("the command after a failed automatic sync made %d requests, want 0", after-before)
	}
	if strings.Contains(out, "warnings") {
		t.Errorf("a command that did not try to sync carries a warning: %s", out)
	}

	// Once the wait is over it is, and search reports it the same way.
	state := st.State()
	state.AutoTried = state.AutoTried.Add(-time.Hour)
	if err := st.SaveState(state); err != nil {
		t.Fatal(err)
	}
	var data struct {
		Total    int      `json:"total"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(mustRun(t, "--agent", "search", "pricing")), &data); err != nil {
		t.Fatal(err)
	}
	if data.Total != 1 || len(data.Warnings) != 1 || !strings.Contains(data.Warnings[0], "Auto sync failed") {
		t.Fatalf("search after a failed automatic sync = %+v", data)
	}
}

// wantWarning runs a command as text and as JSON, and requires the one
// warning in both. prepare runs before each.
func wantWarning(t *testing.T, want string, prepare func(), command ...string) {
	t.Helper()
	prepare()
	if out := mustRun(t, command...); strings.Count(out, "Warning: ") != 1 || !strings.Contains(out, want) {
		t.Errorf("granola %s: want one warning with %q:\n%s", strings.Join(command, " "), want, out)
	}
	prepare()
	var data struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(mustRun(t, append([]string{"--agent"}, command...)...)), &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Warnings) != 1 || !strings.Contains(data.Warnings[0], want) {
		t.Errorf("granola %s as JSON: warnings = %q, want one with %q", strings.Join(command, " "), data.Warnings, want)
	}
}

func TestAutoSyncWaitsWhenTheLastSyncDidNotSaveItsScope(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync", "--no-transcripts")
	mustRun(t, "config", "auto-sync", "on")
	st := ageLocalCopy(t, time.Hour)
	// What an older version leaves behind after the same sync.
	state := st.State()
	state.NoTranscripts, state.ScopeSaved = false, false
	if err := st.SaveState(state); err != nil {
		t.Fatal(err)
	}

	before := fake.requests.Load()
	for _, command := range [][]string{{"meetings"}, {"search", "planning"}} {
		wantWarning(t, "run granola sync once", func() {}, command...)
	}
	if after := fake.requests.Load(); after != before {
		t.Fatalf("a copy of unknown scope made %d requests, want 0", after-before)
	}

	mustRun(t, "sync", "--no-transcripts")
	ageLocalCopy(t, time.Hour)
	if out := mustRun(t, "meetings"); strings.Contains(out, "Warning") {
		t.Errorf("listing after a manual sync still warns:\n%s", out)
	}
	if time.Since(st.State().LastSync) > time.Minute {
		t.Error("the automatic sync did not run after a manual sync")
	}
}

func TestAutoSyncShowsTheWarningsOfAPartialSync(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync")
	mustRun(t, "config", "auto-sync", "on")
	fake.listBody.Store(listingWithNewMeeting)
	fake.failTranscripts.Store(true)
	for _, command := range [][]string{{"meetings"}, {"search", "budget"}} {
		wantWarning(t, "1 transcripts failed to download", func() { ageLocalCopy(t, time.Hour) }, command...)
	}
}

func TestAutoSyncYieldsToARunningSync(t *testing.T) {
	setup(t)
	mustRun(t, "sync")
	mustRun(t, "config", "auto-sync", "on")
	st := ageLocalCopy(t, time.Hour)
	release, err := st.LockSync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := mustRun(t, "meetings")
	release()
	if !strings.Contains(out, "Warning: Another granola sync is running") || !strings.Contains(out, "Q4 Planning") {
		t.Fatalf("output beside a running sync:\n%s", out)
	}
	// The other sync is the attempt. This one must not delay the next.
	if !st.State().AutoTried.IsZero() {
		t.Error("yielding to a running sync was recorded as a failed attempt")
	}
}

func TestAutoSyncLooksAgainUnderTheSyncLock(t *testing.T) {
	fake := setup(t)
	mustRun(t, "config", "auto-sync", "on")
	// The command found an old copy, and this sync finished before the
	// automatic one took the lock.
	mustRun(t, "sync", "--no-transcripts", "--since", "2026-11-01")
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	synced := st.State().LastSync
	before := fake.requests.Load()
	a := &app{in: strings.NewReader(""), out: io.Discard, err: io.Discard}
	warnings, err := a.autoSync(t.Context(), st)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("warnings %q, error %v; want neither", warnings, err)
	}
	if after := fake.requests.Load(); after != before {
		t.Errorf("a copy synced in the meantime made %d requests, want 0", after-before)
	}
	if state := st.State(); !state.LastSync.Equal(synced) || !state.NoTranscripts || state.Since != "2026-11-01" {
		t.Errorf("state after the automatic sync = %+v, want the manual sync's", state)
	}
}

func TestAutoSyncWaitsForAFirstSync(t *testing.T) {
	setup(t)
	mustRun(t, "config", "auto-sync", "on")
	if code, _, stderr := run(t, "search", "pricing"); code != exitError || !strings.Contains(stderr, "NOT_SYNCED") {
		t.Fatalf("search before a first sync: exit %d, %s", code, stderr)
	}
	out := mustRun(t, "meetings")
	if !strings.Contains(out, "Read from Granola") {
		t.Fatalf("listing before a first sync: %s", out)
	}
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	if !st.State().LastSync.IsZero() {
		t.Error("a listing started the first sync by itself")
	}
}

func TestConfigShowsAndChangesAutoSync(t *testing.T) {
	setup(t)
	if out := mustRun(t, "config"); !strings.Contains(out, "Auto sync is off") {
		t.Fatalf("config before a choice: %s", out)
	}
	if out := mustRun(t, "config", "auto-sync", "on"); !strings.Contains(out, "Auto sync is on") {
		t.Fatalf("turning it on: %s", out)
	}
	if out := mustRun(t, "--agent", "config", "auto-sync"); strings.TrimSpace(out) != `{"auto_sync":true}` && !strings.Contains(out, `"auto_sync": true`) {
		t.Fatalf("config as JSON: %s", out)
	}
	if out := mustRun(t, "config", "auto-sync", "off"); !strings.Contains(out, "Auto sync is off") {
		t.Fatalf("turning it off: %s", out)
	}
	settings, err := config.LoadSettings()
	if err != nil || settings.AutoSync == nil || *settings.AutoSync {
		t.Fatalf("stored settings = %+v, error %v; want auto sync chosen off", settings, err)
	}
	for _, args := range [][]string{{"config", "auto-sync", "maybe"}, {"config", "colour"}, {"config", "auto-sync", "on", "now"}, {"config", "--force"}} {
		if code, _, _ := run(t, args...); code != exitUsage {
			t.Errorf("granola %s: exit %d, want a usage error", strings.Join(args, " "), code)
		}
	}
}

// setupAt runs granola setup the way an installer does, with what the
// person types, at a terminal or not.
func setupAt(t *testing.T, terminal bool, typed string) (int, string) {
	t.Helper()
	previous := isTerminal
	isTerminal = func(any) bool { return terminal }
	t.Cleanup(func() { isTerminal = previous })
	var stdout, stderr bytes.Buffer
	code := Run([]string{"setup"}, strings.NewReader(typed), &stdout, &stderr)
	return code, stdout.String() + stderr.String()
}

func chosen(t *testing.T) string {
	t.Helper()
	settings, err := config.LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case settings.AutoSync == nil:
		return "not chosen"
	case *settings.AutoSync:
		return "on"
	}
	return "off"
}

func TestSetupAsksAPersonOnce(t *testing.T) {
	for _, c := range []struct {
		name, typed, want string
	}{
		{"enter takes the default", "\n", "on"},
		{"yes", "Yes\n", "on"},
		{"no", "n\n", "off"},
		{"input that ends is no answer", "", "not chosen"},
		{"a line that ends without enter is no answer", " ", "not chosen"},
		{"another word is no answer", "later\n", "not chosen"},
	} {
		t.Run(c.name, func(t *testing.T) {
			setup(t)
			t.Setenv(autoSyncVar, "")
			code, out := setupAt(t, true, c.typed)
			if code != exitOK || !strings.Contains(out, "Turn it on? [Y/n]") {
				t.Fatalf("exit %d, output: %s", code, out)
			}
			if got := chosen(t); got != c.want {
				t.Errorf("after typing %q auto sync is %s, want %s", c.typed, got, c.want)
			}
			if c.want == "not chosen" {
				return
			}
			// An update runs setup again. The choice stands and is not asked.
			code, out = setupAt(t, true, "n\n")
			if code != exitOK || strings.Contains(out, "Turn it on?") || !strings.Contains(out, "Auto sync is "+c.want) {
				t.Fatalf("second setup: exit %d, output: %s", code, out)
			}
			if got := chosen(t); got != c.want {
				t.Errorf("a second setup changed auto sync to %s", got)
			}
		})
	}
}

func TestSetupStoresNothingWhenTheQuestionCannotBeWritten(t *testing.T) {
	setup(t)
	t.Setenv(autoSyncVar, "")
	previous := isTerminal
	isTerminal = func(any) bool { return true }
	t.Cleanup(func() { isTerminal = previous })
	failed := writerFunc(func([]byte) (int, error) { return 0, io.ErrClosedPipe })
	typed := strings.NewReader("\n")
	var stderr bytes.Buffer
	if code := Run([]string{"setup"}, typed, failed, &stderr); code != exitError || !strings.Contains(stderr.String(), io.ErrClosedPipe.Error()) {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if typed.Len() != 1 {
		t.Error("setup read an answer to a question nobody saw")
	}
	if got := chosen(t); got != "not chosen" {
		t.Errorf("auto sync is %s after a question nobody saw", got)
	}
}

func TestSetupNeverAsksWithoutATerminal(t *testing.T) {
	setup(t)
	t.Setenv(autoSyncVar, "")
	// What is waiting on stdin is not an answer: under `curl | sh` it is the
	// rest of the install script.
	code, out := setupAt(t, false, "y\n")
	if code != exitOK || strings.Contains(out, "Turn it on?") || !strings.Contains(out, "granola config auto-sync on") {
		t.Fatalf("exit %d, output: %s", code, out)
	}
	if got := chosen(t); got != "not chosen" {
		t.Errorf("auto sync is %s without a question or a variable", got)
	}
}

func TestTheNullDeviceIsNotATerminal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the standard library cannot tell a console from the null device on Windows")
	}
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	if isTerminal(null) {
		t.Error("output sent to the null device counts as a terminal, so setup would ask a question nobody sees")
	}
}

func TestSetupTakesTheAnswerFromTheVariable(t *testing.T) {
	setup(t)
	t.Setenv(autoSyncVar, "on")
	if code, out := setupAt(t, true, "n\n"); code != exitOK || strings.Contains(out, "Turn it on?") || chosen(t) != "on" {
		t.Fatalf("exit %d, auto sync %s, output: %s", code, chosen(t), out)
	}
	// The variable also overrules a choice made earlier.
	t.Setenv(autoSyncVar, "off")
	if code, out := setupAt(t, false, ""); code != exitOK || chosen(t) != "off" {
		t.Fatalf("exit %d, auto sync %s, output: %s", code, chosen(t), out)
	}
	t.Setenv(autoSyncVar, "sometimes")
	if code, out := setupAt(t, true, "y\n"); code != exitUsage || !strings.Contains(out, autoSyncVar) || chosen(t) != "off" {
		t.Fatalf("an unreadable value: exit %d, auto sync %s, output: %s", code, chosen(t), out)
	}
}
