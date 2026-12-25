package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/kevinngr/granola-cli/internal/api"
	"github.com/kevinngr/granola-cli/internal/auth"
	"github.com/kevinngr/granola-cli/internal/config"
	"github.com/kevinngr/granola-cli/internal/store"
)

// autoSyncAfter is how old the local copy may get before a command that
// reads it syncs first, when auto sync is on. A failed attempt waits as long.
const autoSyncAfter = 5 * time.Minute

// errNotDue and errScopeUnknown stop an automatic sync that holds the sync
// lock and finds that it must not run.
var (
	errNotDue       = errors.New("the local copy is no longer due for a sync")
	errScopeUnknown = errors.New("the last sync did not save its scope")
)

// autoSyncVar answers the install question without asking it.
const autoSyncVar = "GRANOLA_AUTO_SYNC"

// autoSyncDue reports whether a command that reads the local copy should
// sync first: auto sync is on, a first sync has filled the copy, and neither
// a sync nor a failed attempt happened in the last autoSyncAfter.
func autoSyncDue(st *store.Store) (bool, error) {
	settings, err := config.LoadSettings()
	if err != nil {
		return false, err
	}
	state := st.State()
	if settings.AutoSync == nil || !*settings.AutoSync || state.LastSync.IsZero() {
		return false, nil
	}
	return time.Since(state.LastSync) >= autoSyncAfter && time.Since(state.AutoTried) >= autoSyncAfter, nil
}

// autoSync brings the local copy up to date before a command reads it. It
// repeats the scope of the last sync. A failure does not stop the command:
// it comes back as a warning, and the command answers from the copy it has.
// The warnings of a sync that succeeded only partly come back the same way.
// Only Ctrl+C and a replaced session end the command.
func (a *app) autoSync(ctx context.Context, st *store.Store) (warnings []string, err error) {
	state := st.State()
	scopeUnknown := func() []string {
		return []string{fmt.Sprintf("Auto sync is waiting for you to run granola sync once, because the last sync was made by an older version that did not record what it covered. This shows the local copy synced %s.", age(state.LastSync))}
	}
	if !state.ScopeSaved {
		return scopeUnknown(), nil
	}
	if !a.json {
		fmt.Fprintln(a.err, "Checking Granola for new meetings...")
	}
	start := time.Now()
	progress := func(format string, v ...any) {
		// A quick check stays quiet. A long one, such as the transcripts of
		// a week away, shows where it is.
		if !a.json && time.Since(start) > 2*time.Second {
			fmt.Fprintf(a.err, format+"\n", v...)
		}
	}
	// Another sync may have finished since the state was read, so what to do
	// is decided again under the sync lock.
	lockedScope := func() (syncScope, error) {
		due, err := autoSyncDue(st)
		if err != nil {
			return syncScope{}, err
		}
		if !due {
			return syncScope{}, errNotDue
		}
		state = st.State()
		if !state.ScopeSaved {
			return syncScope{}, errScopeUnknown
		}
		return syncScope{since: state.Since, noTranscripts: state.NoTranscripts}, nil
	}
	var result *syncResult
	client, err := api.New()
	if err == nil {
		result, err = syncAccount(ctx, client, st, lockedScope, progress)
	}
	switch {
	case ctx.Err() != nil:
		// Also after a sync that succeeded: Ctrl+C can arrive as it commits.
		return nil, ctx.Err()
	case err == nil:
		return result.Warnings, nil
	case errors.Is(err, errNotDue):
		return nil, nil
	case errors.Is(err, errScopeUnknown):
		return scopeUnknown(), nil
	case errors.Is(err, auth.ErrSessionReplaced):
		return nil, err
	case errors.Is(err, store.ErrSyncRunning):
		return []string{fmt.Sprintf("Another granola sync is running, so this shows the local copy synced %s.", age(state.LastSync))}, nil
	}
	noteFailedAutoSync(ctx, st)
	cause := err.Error()
	if errors.Is(err, api.ErrNotAuthenticated) {
		cause = "the Granola session has ended. Run granola auth login."
	}
	return []string{fmt.Sprintf("Auto sync failed, so this shows the local copy synced %s. Cause: %s", age(state.LastSync), cause)}, nil
}

// noteFailedAutoSync records the attempt, so a machine that is offline waits
// for one failed sync every autoSyncAfter, and not for one in every command.
func noteFailedAutoSync(ctx context.Context, st *store.Store) {
	release, err := lockSignIn(ctx, st.Generation())
	if err != nil {
		return
	}
	defer release()
	state := st.State()
	state.AutoTried = time.Now()
	_ = st.SaveState(state)
}

// autoSyncRule says when auto sync acts, for the places that explain it.
var autoSyncRule = fmt.Sprintf("when the local copy is more than %d minutes old", int(autoSyncAfter.Minutes()))

func autoSyncLine(on bool) string {
	if on {
		return "Auto sync is on. granola meetings and granola search check Granola for new meetings first, " + autoSyncRule + ".\nTurn it off with: granola config auto-sync off"
	}
	return "Auto sync is off. granola meetings and granola search read the local copy as it is.\nTurn it on with: granola config auto-sync on"
}

func parseOnOff(raw string) (on, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "on":
		return true, true
	case "off":
		return false, true
	}
	return false, false
}

func setAutoSync(on bool) error {
	settings, err := config.LoadSettings()
	if err != nil {
		return err
	}
	settings.AutoSync = &on
	return config.SaveSettings(settings)
}

func (a *app) autoSyncResult(on bool) int {
	return a.ok(map[string]bool{"auto_sync": on}, autoSyncLine(on))
}

// autoSyncAnswered confirms an answer to the question that just explained
// what auto sync does, so it does not say it again.
func (a *app) autoSyncAnswered(on bool) int {
	text := "Auto sync is off. Turn it on with: granola config auto-sync on"
	if on {
		text = "Auto sync is on. Turn it off with: granola config auto-sync off"
	}
	return a.ok(map[string]bool{"auto_sync": on}, text)
}

// config shows the settings, or changes one. Auto sync is the only setting.
func (a *app) config(args []string) int {
	_, pos, err := parseFlags(args, nil)
	if err != nil {
		return a.usageErr(err)
	}
	if len(pos) > 2 || len(pos) > 0 && pos[0] != "auto-sync" {
		return a.usageErr(errors.New("usage: granola config [auto-sync on|off]"))
	}
	if len(pos) == 2 {
		on, ok := parseOnOff(pos[1])
		if !ok {
			return a.usageErr(errors.New("auto-sync is on or off"))
		}
		if err := setAutoSync(on); err != nil {
			return a.failErr(err)
		}
		return a.autoSyncResult(on)
	}
	settings, err := config.LoadSettings()
	if err != nil {
		return a.failErr(err)
	}
	return a.autoSyncResult(settings.AutoSync != nil && *settings.AutoSync)
}

// isTerminal reports whether a stream is a terminal, as far as the standard
// library can tell: it is a character device other than /dev/null, where
// nobody would see the question. On Windows os.SameFile cannot tell a console
// from the null device, so there every character device counts.
var isTerminal = func(stream any) bool {
	f, ok := stream.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(info, null)
}

// setup asks the one question an install has, whether to turn on auto sync,
// and stores the answer. The installers run it. GRANOLA_AUTO_SYNC answers
// without a question. It asks only a person at a terminal and only once: a
// choice that was made before is kept, so an update does not ask again.
func (a *app) setup(args []string) int {
	_, pos, err := parseFlags(args, nil)
	if err != nil {
		return a.usageErr(err)
	}
	if len(pos) > 0 {
		return a.usageErr(fmt.Errorf("unexpected argument %q", pos[0]))
	}
	settings, err := config.LoadSettings()
	if err != nil {
		return a.failErr(err)
	}
	choice, answered := settings.AutoSync, false
	switch raw := os.Getenv(autoSyncVar); {
	case raw != "":
		on, ok := parseOnOff(raw)
		if !ok {
			return a.usageErr(errors.New(autoSyncVar + " is on or off"))
		}
		choice = &on
	case choice != nil:
	case !a.json && isTerminal(a.in) && isTerminal(a.out):
		if _, err := fmt.Fprintf(a.out, "\nAuto sync: before granola meetings or granola search answers, check Granola for\nnew meetings, %s.\nTurn it on? [Y/n] ", autoSyncRule); err != nil {
			return a.outputStatus(err, exitOK)
		}
		line, err := bufio.NewReader(a.in).ReadString('\n')
		// Input that ends without a line is no answer, and leaves the
		// question for the next install. Enter alone takes the default.
		switch answer := strings.ToLower(strings.TrimSpace(line)); {
		case err != nil:
			fmt.Fprintln(a.out)
		case answer == "", answer == "y", answer == "yes":
			on := true
			choice, answered = &on, true
		case answer == "n", answer == "no":
			off := false
			choice, answered = &off, true
		}
	}
	if choice != nil && (settings.AutoSync == nil || *settings.AutoSync != *choice) {
		if err := setAutoSync(*choice); err != nil {
			return a.failErr(err)
		}
	}
	if answered {
		return a.autoSyncAnswered(*choice)
	}
	return a.autoSyncResult(choice != nil && *choice)
}
