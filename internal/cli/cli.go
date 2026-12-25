// Package cli implements the granola command line.
package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	granolacli "github.com/kevinngr/granola-cli"
	"github.com/kevinngr/granola-cli/internal/api"
	"github.com/kevinngr/granola-cli/internal/auth"
	"github.com/kevinngr/granola-cli/internal/config"
	"github.com/kevinngr/granola-cli/internal/output"
	"github.com/kevinngr/granola-cli/internal/store"
	"github.com/kevinngr/granola-cli/internal/version"
)

const (
	exitOK       = 0
	exitError    = 1
	exitUsage    = 2
	exitAuth     = 3
	exitNotFound = 4
)

type command struct {
	Name    string   `json:"name"`
	Usage   string   `json:"usage"`
	Summary string   `json:"summary"`
	Flags   []string `json:"flags,omitempty"`
}

var catalog = []command{
	{Name: "auth", Usage: "granola auth <login|status|logout>", Summary: "Sign in to Granola in the browser, check the session, or sign out", Flags: []string{"--provider google|microsoft", "--no-auto-callback"}},
	{Name: "meetings", Usage: "granola meetings [flags]", Summary: "List meetings, newest first (from the local copy once synced)", Flags: []string{"--limit N (default 20)", "--date DATE (one day)", "--since DATE", "--until DATE", "--search TEXT (title)", "--attendee TEXT (name or email)", "--folder ID|NAME", "--workspace ID|NAME", "--dedupe (one note per calendar event, when several people recorded it)", "--live (read Granola, not the local copy)", "--cached (read the local copy only, no network)"}},
	{Name: "meeting", Usage: "granola meeting <id> [flags]", Summary: "Show one meeting: people, your notes and the AI summary in a single call", Flags: []string{"--transcript (include the transcript)", "--cached (read the local copy, no network)"}},
	{Name: "transcript", Usage: "granola transcript <id> [flags]", Summary: "Print the full transcript of one meeting", Flags: []string{"--timestamps", "--source me|them (one side of the call)", "--cached"}},
	{Name: "search", Usage: "granola search <query> [flags]", Summary: "Search titles, notes, summaries and transcripts in the local copy: every word has to match, and \"quoted words\" as an exact phrase (run granola sync first)", Flags: []string{"--limit N (default 10)", "--in notes|transcript", "--date DATE (one day)", "--since DATE", "--until DATE", "--hits N (passages per meeting, default 3)"}},
	{Name: "sync", Usage: "granola sync [flags]", Summary: "Download meetings and transcripts to the local copy that search reads", Flags: []string{"--since DATE", "--no-transcripts", "--full (refetch every transcript)"}},
	{Name: "config", Usage: "granola config [auto-sync on|off]", Summary: "Show or change the settings. With auto sync on, meetings and search sync first " + autoSyncRule},
	{Name: "setup", Usage: "granola setup", Summary: "Ask once, and only a person at a terminal, whether to turn on auto sync. GRANOLA_AUTO_SYNC=on|off answers instead (the installer runs this)"},
	{Name: "folders", Usage: "granola folders", Summary: "List folders"},
	{Name: "workspaces", Usage: "granola workspaces", Summary: "List workspaces"},
	{Name: "commands", Usage: "granola commands", Summary: "Print this command catalog as JSON"},
	{Name: "licenses", Usage: "granola licenses", Summary: "Print the CLI's license"},
	{Name: "version", Usage: "granola version", Summary: "Print the CLI version"},
}

type app struct {
	json  bool
	agent bool
	in    io.Reader
	out   io.Writer
	err   io.Writer
}

func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	a := &app{in: stdin, out: stdout, err: stderr}
	rest := make([]string, 0, len(args))
	help := false
	for i, arg := range args {
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		switch arg {
		case "--json":
			a.json = true
		case "--agent":
			a.agent, a.json = true, true
		case "--help", "-h":
			help = true
		default:
			rest = append(rest, arg)
		}
	}
	if help || len(rest) == 0 || rest[0] == "help" {
		if a.json {
			return a.ok(map[string]any{"commands": catalog, "global_flags": []string{"--help", "--json", "--agent"}}, "")
		}
		return a.outputStatus(usage(stdout), exitOK)
	}
	// Search reads the local copy. Keep the OS's normal Ctrl+C handling
	// while loading and scanning a large archive.
	if rest[0] == "search" {
		return a.search(rest[1:])
	}
	// Setup waits for an answer, and Ctrl+C at the question has to end it.
	if rest[0] == "setup" {
		return a.setup(rest[1:])
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	switch name, rest := rest[0], rest[1:]; name {
	case "version", "--version":
		return a.ok(map[string]string{"version": version.Version}, "granola "+version.Version)
	case "commands":
		return a.ok(map[string]any{"commands": catalog}, "")
	case "licenses":
		return a.ok(map[string]string{"license": granolacli.License}, granolacli.License)
	case "auth":
		return a.auth(ctx, rest)
	case "meetings":
		return a.meetings(ctx, rest)
	case "meeting":
		return a.meeting(ctx, rest)
	case "transcript":
		return a.transcript(ctx, rest)
	case "sync":
		return a.sync(ctx, rest)
	case "config":
		return a.config(rest)
	case "folders":
		return a.folders(ctx, rest)
	case "workspaces":
		return a.workspaces(ctx, rest)
	default:
		return a.fail("UNKNOWN_COMMAND", "Unknown command: "+name, "Run granola help.", exitUsage)
	}
}

func usage(out io.Writer) error {
	w := bufio.NewWriter(out)
	fmt.Fprintln(w, "Granola CLI: read your Granola meetings from the terminal.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage:")
	for _, cmd := range catalog {
		fmt.Fprintf(w, "  %-34s %s\n", cmd.Usage, cmd.Summary)
		for _, f := range cmd.Flags {
			fmt.Fprintf(w, "      %s\n", f)
		}
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Global flags:")
	fmt.Fprintln(w, "  --json     Print a JSON envelope: {ok, data} or {ok, error}")
	fmt.Fprintln(w, "  --agent    Print the bare data as JSON on success, a JSON error on failure")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Dates: YYYY-MM-DD, today, yesterday, or an age such as 7d, 2w, 3m.")
	fmt.Fprintln(w, "IDs: a full meeting ID or any unique prefix of one.")
	fmt.Fprintln(w, "Reading many meetings: run granola sync once, then add --cached to meeting and")
	fmt.Fprintln(w, "transcript. They then answer from the local copy, and granola search works.")
	fmt.Fprintln(w, "Auto sync: after granola config auto-sync on, meetings and search sync first,")
	fmt.Fprintln(w, autoSyncRule+". --cached never syncs.")
	fmt.Fprintln(w, "Debugging: GRANOLA_DEBUG=1 logs each API request to stderr; 2 adds response bodies.")
	return w.Flush()
}

func (a *app) ok(data any, text string) int {
	if a.json && !a.agent {
		data = output.Success(data)
	}
	if a.json || text == "" {
		return a.outputStatus(output.JSON(a.out, data), exitOK)
	}
	_, err := fmt.Fprintln(a.out, strings.TrimRight(output.TerminalText(text), "\n"))
	return a.outputStatus(err, exitOK)
}

func (a *app) outputStatus(err error, code int) int {
	if err != nil {
		fmt.Fprintf(a.err, "Could not write command output: %v\n", err)
		return exitError
	}
	return code
}

// result prints what a command read, provided the sign-in it was read under
// is still the stored one. A command that outlives its session, because of a
// sign-out or another sign-in, reports SESSION_REPLACED and prints nothing:
// the reader asked this machine to forget that session.
func (a *app) result(generation string, data any, text string) int {
	if err := checkSession(generation); err != nil {
		return a.failErr(err)
	}
	return a.ok(data, text)
}

func checkSession(generation string) error {
	current, signedIn, err := config.LoadCredentials()
	if err != nil {
		return err
	}
	if !signedIn || !auth.SameGeneration(current.Generation, generation) {
		return auth.ErrSessionReplaced
	}
	return nil
}

func (a *app) fail(code, message, hint string, exit int) int {
	if a.json {
		return a.outputStatus(output.JSON(a.out, output.Failure(code, message, hint)), exit)
	}
	fmt.Fprintf(a.err, "%s: %s\n", code, output.TerminalText(message))
	if hint != "" {
		fmt.Fprintf(a.err, "Hint: %s\n", hint)
	}
	return exit
}

func (a *app) failErr(err error) int {
	var apiErr *api.Error
	switch {
	case errors.Is(err, api.ErrNotAuthenticated), errors.Is(err, store.ErrNoAccount):
		return a.fail("AUTH_REQUIRED", "Not signed in to Granola.", "Run granola auth login.", exitAuth)
	case errors.Is(err, auth.ErrSessionReplaced):
		return a.fail("SESSION_REPLACED", "The Granola session was signed out or replaced by another sign-in while this command was running.", "Run the command again.", exitAuth)
	case errors.Is(err, errIncompleteLookup):
		return a.fail("LOOKUP_INCOMPLETE", "Could not check every meeting for that ID prefix, so it may not be unique.", "Use the full meeting ID, or run granola sync and try again.", exitError)
	case errors.Is(err, store.ErrAmbiguous):
		return a.fail("AMBIGUOUS_ID", "That ID prefix matches more than one meeting.", "Use more characters of the ID.", exitUsage)
	case errors.Is(err, context.Canceled):
		return a.fail("CANCELLED", "Cancelled.", "", exitError)
	case api.IsRateLimited(err):
		return a.fail("RATE_LIMITED", err.Error()+".", "Wait, then run the command again.", exitError)
	case errors.As(err, &apiErr):
		return a.fail("API_ERROR", apiErr.Error(), "Granola's API is private and can change. Retry, then check for a CLI update.", exitError)
	default:
		return a.fail("ERROR", err.Error(), "", exitError)
	}
}

// endsCommand includes rate limits so bulk operations stop sending requests.
func endsCommand(ctx context.Context, err error) bool {
	return errors.Is(err, api.ErrNotAuthenticated) || errors.Is(err, auth.ErrSessionReplaced) || api.IsRateLimited(err) || ctx.Err() != nil
}

func (a *app) usageErr(err error) int {
	return a.fail("USAGE", err.Error(), "Run granola help.", exitUsage)
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func localTime(date, layout string) string {
	t, err := time.Parse(time.RFC3339, date)
	if err != nil {
		return date
	}
	return t.Local().Format(layout)
}

func personLabel(p api.Person) string {
	switch {
	case p.Name != "" && p.Email != "":
		return p.Name + " <" + p.Email + ">"
	case p.Name != "":
		return p.Name
	default:
		return p.Email
	}
}

func meetingTable(meetings []api.Meeting) string {
	if len(meetings) == 0 {
		return "No meetings found."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%-8s  %-16s  %s\n", "ID", "DATE", "TITLE")
	for _, m := range meetings {
		fmt.Fprintf(&b, "%-8s  %-16s  %s\n", shortID(m.ID), localTime(m.Date, "2006-01-02 15:04"), m.Title)
	}
	return b.String()
}

// Granola only records which audio source spoke: the recorder's microphone or
// the system audio (everyone else on the call).
const (
	sourceMe   = "microphone"
	sourceThem = "system"
)

// view is a meeting as a command prints it: the stored meeting, plus what is
// only known when it is read.
type view struct {
	api.Meeting
	// RecordedByMe is absent when the CLI cannot tell: before the first
	// sync, or for a meeting stored by an older version.
	RecordedByMe *bool `json:"recorded_by_me,omitempty"`
	// OtherRecordings lists the notes --dedupe left out in favour of this one.
	OtherRecordings []string `json:"other_recordings,omitempty"`
}

// recordedByMe compares a note's owner with the signed-in user, when both
// are known.
func recordedByMe(m api.Meeting, owner string) *bool {
	if owner == "" || m.OwnerID == "" {
		return nil
	}
	mine := m.OwnerID == owner
	return &mine
}

// micLabel names the microphone side of a transcript. The microphone is the
// recorder's, so it is "Me" only in the user's own notes. In a note someone
// else recorded and shared, it is that person, and calling them "Me" would
// swap the two sides of the call.
func micLabel(m api.Meeting, owner string) string {
	mine := recordedByMe(m, owner)
	if mine != nil && *mine {
		return "Me"
	}
	if m.Creator != nil && m.Creator.Name != "" {
		return m.Creator.Name
	}
	if m.Creator != nil && m.Creator.Email != "" {
		return m.Creator.Email
	}
	if mine == nil {
		return "Me"
	}
	return "Recorder"
}

// transcriptText prints one paragraph per speaker turn. mic labels the
// microphone side.
func transcriptText(utterances []api.Utterance, timestamps bool, source, mic string) string {
	var b strings.Builder
	last := ""
	for _, u := range utterances {
		if source != "" && u.Source != source {
			last = ""
			continue
		}
		text := strings.TrimSpace(u.Text)
		if text == "" {
			continue
		}
		if b.Len() != 0 && last == u.Source && last != "" {
			b.WriteString(" " + text)
			continue
		}
		if b.Len() != 0 {
			b.WriteString("\n\n")
		}
		last = u.Source
		speaker := "Them"
		if u.Source == sourceMe {
			speaker = mic
		}
		if timestamps && u.Start != "" {
			fmt.Fprintf(&b, "[%s] ", localTime(u.Start, "15:04:05"))
		}
		b.WriteString(speaker + ": " + text)
	}
	if b.Len() == 0 {
		return "No transcript available."
	}
	return b.String()
}

func meetingText(m api.Meeting, withTranscript bool, mic string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", m.Title)
	fmt.Fprintf(&b, "Date: %s\nID: %s\n", localTime(m.Date, "2006-01-02 15:04"), m.ID)
	if m.Creator != nil {
		fmt.Fprintf(&b, "Recorded by: %s\n", personLabel(*m.Creator))
	}
	if len(m.Attendees) > 0 {
		labels := make([]string, 0, len(m.Attendees))
		for _, p := range m.Attendees {
			labels = append(labels, personLabel(p))
		}
		fmt.Fprintf(&b, "Attendees: %s\n", strings.Join(labels, ", "))
	}
	if m.Notes != "" {
		fmt.Fprintf(&b, "\n## Notes\n\n%s\n", m.Notes)
	}
	if m.Summary != "" {
		fmt.Fprintf(&b, "\n## Summary\n\n%s\n", m.Summary)
	}
	if m.Notes == "" && m.Summary == "" {
		b.WriteString("\nNo notes or summary yet.\n")
	}
	if withTranscript {
		fmt.Fprintf(&b, "\n## Transcript\n\n%s\n", transcriptText(m.Transcript, false, "", mic))
	}
	return b.String()
}

func age(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func (a *app) auth(ctx context.Context, args []string) int {
	flags, pos, err := parseFlags(args, map[string]bool{"provider": true, "no-auto-callback": false})
	if err != nil {
		return a.usageErr(err)
	}
	if len(pos) != 1 {
		return a.usageErr(errors.New("usage: granola auth <login|status|logout>"))
	}
	switch pos[0] {
	case "login":
		creds, err := auth.Login(ctx, auth.LoginOptions{
			Provider:    flags["provider"],
			ReadBrowser: flags["no-auto-callback"] == "",
			In:          a.in,
			Err:         a.err,
		})
		if err != nil {
			return a.fail("LOGIN_FAILED", err.Error(), "", exitError)
		}
		if err := a.finishLogin(ctx, creds); err != nil {
			return a.failErr(err)
		}
		return a.ok(map[string]any{"authenticated": true}, "Signed in to Granola.")
	case "status":
		client, err := api.New()
		if err != nil {
			return a.failErr(err)
		}
		email, err := client.UserEmail(ctx)
		if err != nil {
			return a.failErr(err)
		}
		text := "Signed in to Granola."
		if email != "" {
			text = "Signed in to Granola as " + email + "."
		}
		return a.result(client.Generation(), map[string]any{"authenticated": true, "email": email}, text)
	case "logout":
		if err := a.logout(ctx); err != nil {
			return a.failErr(err)
		}
		return a.ok(map[string]any{"authenticated": false}, "Signed out and removed the local copy of your meetings.")
	default:
		return a.usageErr(fmt.Errorf("unknown auth action %q", pos[0]))
	}
}

// finishLogin stores a new session. It is given the account it belongs to,
// which selects that account's local copy, and a new generation, which stops
// commands still running under the previous sign-in.
//
// The account comes from the access token, or failing that from Granola's
// user info. If neither names one, the session gets a fallback copy of its
// own, and every earlier fallback copy is removed first, because any of them
// may hold another user's meetings.
func (a *app) finishLogin(ctx context.Context, creds config.Credentials) error {
	creds.Account = auth.AccountID(creds.AccessToken)
	if creds.Account == "" {
		if email := auth.UserEmail(ctx, creds.AccessToken); email != "" {
			creds.Account = "email:" + strings.ToLower(email)
		}
	}
	generation, err := auth.NewGeneration()
	if err != nil {
		return err
	}
	creds.Generation = generation

	release, err := auth.LockSession(ctx)
	if err != nil {
		return err
	}
	defer release()
	if creds.Account == "" {
		if err := store.ClearFallback(); err != nil {
			return fmt.Errorf("could not remove the previous local copy, so sign-in was not completed: %w", err)
		}
	}
	return config.SaveCredentials(creds)
}

// logout removes the session and its local copy as one step under the
// session lock. A token refresh in flight finishes first and is then
// removed with the rest; a sync in flight finds its sign-in gone when it
// comes to write, and writes nothing.
func (a *app) logout(ctx context.Context) error {
	release, err := auth.LockSession(ctx)
	if err != nil {
		return err
	}
	defer release()
	// The local copy goes with the session: it holds notes and transcripts,
	// and after sign-out nothing ties it to a user.
	st, err := store.Open()
	if errors.Is(err, store.ErrNoAccount) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := st.Clear(); err != nil {
		return err
	}
	return config.DeleteCredentials()
}

type meetingFilter struct {
	dates       dateRange
	search      string
	attendee    string
	workspaceID string
}

func (f meetingFilter) match(m api.Meeting) bool {
	if !f.dates.contains(m.Date) {
		return false
	}
	if f.workspaceID != "" && m.WorkspaceID != f.workspaceID {
		return false
	}
	if f.search != "" && !strings.Contains(strings.ToLower(m.Title), f.search) {
		return false
	}
	if f.attendee == "" {
		return true
	}
	people := m.Attendees
	if m.Creator != nil {
		people = append([]api.Person{*m.Creator}, people...)
	}
	for _, p := range people {
		if strings.Contains(strings.ToLower(p.Name), f.attendee) || strings.Contains(strings.ToLower(p.Email), f.attendee) {
			return true
		}
	}
	return false
}

func (a *app) meetings(ctx context.Context, args []string) int {
	flags, pos, err := parseFlags(args, map[string]bool{"limit": true, "date": true, "since": true, "until": true, "search": true, "attendee": true, "folder": true, "workspace": true, "cached": false, "live": false, "dedupe": false})
	if err != nil {
		return a.usageErr(err)
	}
	if len(pos) > 0 {
		return a.usageErr(fmt.Errorf("unexpected argument %q: to show one meeting use granola meeting <id>", pos[0]))
	}
	limit, err := intFlag(flags, "limit", 20)
	if err != nil {
		return a.usageErr(err)
	}
	dates, err := parseRange(flags)
	if err != nil {
		return a.usageErr(err)
	}
	filter := meetingFilter{dates: dates, search: strings.ToLower(flags["search"]), attendee: strings.ToLower(flags["attendee"])}
	// A workspace and a folder are each given by name, ID or ID prefix.
	workspace, folder := flags["workspace"], flags["folder"]
	cached := flags["cached"] != ""
	if cached && flags["live"] != "" {
		return a.usageErr(errors.New("use --cached or --live, not both"))
	}
	st, err := store.Open()
	if err != nil {
		return a.failErr(err)
	}
	state, index := st.State(), st.Index()
	if cached && folder != "" && !index.HasFolders {
		return a.usageErr(errors.New("the local copy has no folders yet: run granola sync, or drop --cached"))
	}
	// With neither flag, the local copy answers once a sync has filled it.
	// It is instant, where reading every shared meeting from Granola takes
	// seconds. A copy written before folders and workspaces were stored
	// cannot answer those filters, so they read Granola until the next sync.
	local := cached || (flags["live"] == "" && !state.LastSync.IsZero() && (folder == "" || index.HasFolders) && (workspace == "" || index.HasWorkspaces))
	warnings := []string{}
	// --cached promises no network, so only a plain listing syncs first.
	if local && !cached {
		due, err := autoSyncDue(st)
		if err != nil {
			return a.failErr(err)
		}
		if due {
			synced, err := a.autoSync(ctx, st)
			if err != nil {
				return a.failErr(err)
			}
			warnings = append(warnings, synced...)
			state, index = st.State(), st.Index()
		}
	}

	var (
		client     *api.Client
		generation = st.Generation()
		owner      = state.Owner
		complete   = true
		candidates []api.Meeting
	)
	if local {
		if complete = state.Complete(); !complete {
			warnings = append(warnings, "The local copy may be missing meetings. Run granola sync without a date filter for a complete listing.")
		}
		if candidates, err = st.Headers(); err != nil {
			return a.failErr(err)
		}
	} else {
		if client, err = api.New(); err != nil {
			return a.failErr(err)
		}
		generation = client.Generation()
	}

	if workspace != "" {
		known := index.Workspaces
		named := true
		switch {
		case !local:
			if known, err = client.Workspaces(ctx); err != nil {
				return a.failErr(err)
			}
		case !index.HasWorkspaces:
			// An older local copy knows workspaces only by the IDs on its
			// meetings.
			named, known = false, nil
			seen := make(map[string]bool)
			for _, m := range candidates {
				if m.WorkspaceID != "" && !seen[m.WorkspaceID] {
					seen[m.WorkspaceID] = true
					known = append(known, api.Workspace{ID: m.WorkspaceID})
				}
			}
		}
		id, matches := findWorkspace(known, workspace)
		switch {
		case matches > 1:
			return a.fail("AMBIGUOUS_WORKSPACE", "More than one workspace matches "+workspace+".", "Use the workspace ID from granola workspaces.", exitUsage)
		case matches == 0 && !named:
			return a.usageErr(errors.New("this local copy knows workspaces by ID only: run granola sync, or use a workspace ID or ID prefix from granola workspaces"))
		case matches == 0:
			return a.fail("NOT_FOUND", "No workspace matches "+workspace+".", "Run granola workspaces.", exitNotFound)
		}
		filter.workspaceID = id
	}

	var inFolder []string
	if folder != "" {
		known := index.Folders
		if !local {
			if known, err = client.Folders(ctx); err != nil {
				return a.failErr(err)
			}
		}
		match, matches := findFolder(known, filter.workspaceID, folder)
		if matches > 1 {
			return a.fail("AMBIGUOUS_FOLDER", "More than one folder matches "+folder+".", "Specify --workspace or use the folder ID.", exitUsage)
		}
		if matches == 0 {
			return a.fail("NOT_FOUND", "No folder matches "+folder+".", "Run granola folders.", exitNotFound)
		}
		inFolder = match.DocumentIDs
	}

	switch {
	case local && folder != "":
		member := make(map[string]bool, len(inFolder))
		for _, id := range inFolder {
			member[id] = true
		}
		all := candidates
		candidates = nil
		for _, m := range all {
			if member[m.ID] {
				candidates = append(candidates, m)
			}
		}
	case local:
	case folder != "":
		docs, err := client.BatchDocuments(ctx, inFolder, false)
		if err != nil {
			return a.failErr(err)
		}
		candidates = headers(reconcile(docs))
	default:
		// Granola lists only the meetings the account owns. The ones other
		// people recorded and shared are named by the folders, and fetched
		// by ID.
		pendingFolders := foldersAsync(ctx, client)
		docs, listedAll, err := listAll(ctx, client, false, nil)
		folders := <-pendingFolders
		if err != nil {
			return a.failErr(err)
		}
		if !listedAll {
			complete = false
			warnings = append(warnings, fmt.Sprintf("Stopped listing at %d meetings, the CLI's limit. Meetings may be missing from this result.", maxPages*api.PageSize))
		}
		if mine := soleOwner(docs); mine != "" {
			owner = mine
		}
		seen := make(map[string]bool, len(docs))
		for _, d := range docs {
			seen[d.ID] = true
		}
		shared, warning, err := sharedDocuments(ctx, client, folders, seen, false, func(string, ...any) {})
		if err != nil {
			return a.failErr(err)
		}
		if warning != "" {
			complete = false
			warnings = append(warnings, warning)
		}
		candidates = headers(reconcile(append(docs, shared...)))
	}

	var found []api.Meeting
	for _, m := range candidates {
		if filter.match(m) {
			found = append(found, m)
		}
	}
	hidden := 0
	var others map[string][]string
	if flags["dedupe"] != "" {
		found, others, hidden = onePerEvent(found, owner)
	}
	api.SortNewestFirst(found)
	if len(found) > limit {
		found = found[:limit]
	}
	views := make([]view, len(found))
	for i, m := range found {
		views[i] = view{Meeting: m, RecordedByMe: recordedByMe(m, owner), OtherRecordings: others[m.ID]}
	}

	var b strings.Builder
	for _, w := range warnings {
		fmt.Fprintf(&b, "Warning: %s\n\n", w)
	}
	b.WriteString(meetingTable(found))
	data := map[string]any{"meetings": views, "complete": complete, "warnings": warnings, "source": "live"}
	if flags["dedupe"] != "" {
		data["hidden_duplicates"] = hidden
		if hidden > 0 {
			fmt.Fprintf(&b, "\nLeft out %d other recordings of the same events.\n", hidden)
		}
	}
	switch {
	case local && !state.LastSync.IsZero():
		data["source"], data["last_sync"] = "local", state.LastSync
		fmt.Fprintf(&b, "\nFrom the local copy, synced %s. Add --live to read Granola directly.\n", age(state.LastSync))
	case local:
		data["source"] = "local"
	case state.LastSync.IsZero():
		b.WriteString("\nRead from Granola. Run granola sync once and listings answer at once, from a local copy.\n")
	}
	return a.result(generation, data, b.String())
}

// onePerEvent keeps one note for each calendar event. Two people recording
// the same call leave two notes of it. The user's own is kept when there is
// one, otherwise the first that was created; others maps each kept note to
// the ones left out. Notes without a calendar event are all kept.
func onePerEvent(meetings []api.Meeting, owner string) (kept []api.Meeting, others map[string][]string, hidden int) {
	at := map[string]int{}
	others = map[string][]string{}
	for _, m := range meetings {
		i, seen := at[m.CalendarEventID]
		if m.CalendarEventID == "" || !seen {
			if m.CalendarEventID != "" {
				at[m.CalendarEventID] = len(kept)
			}
			kept = append(kept, m)
			continue
		}
		hidden++
		current := kept[i]
		if !preferred(m, current, owner) {
			others[current.ID] = append(others[current.ID], m.ID)
			continue
		}
		others[m.ID] = append(others[current.ID], current.ID)
		delete(others, current.ID)
		kept[i] = m
	}
	return kept, others, hidden
}

// preferred reports whether a is the note to keep of two for one event.
func preferred(a, b api.Meeting, owner string) bool {
	if mineA, mineB := owner != "" && a.OwnerID == owner, owner != "" && b.OwnerID == owner; mineA != mineB {
		return mineA
	}
	createdA, _ := time.Parse(time.RFC3339, a.CreatedAt)
	createdB, _ := time.Parse(time.RFC3339, b.CreatedAt)
	if !createdA.Equal(createdB) {
		return createdA.Before(createdB)
	}
	return a.ID < b.ID
}

// foreignID reports an ID from Granola's MCP server, such as not_1a2b3c or
// evt_4d5e6f. Those name the same meetings in another scheme, which the API
// this CLI uses neither returns nor accepts.
func foreignID(arg string) bool {
	return strings.HasPrefix(arg, "not_") || strings.HasPrefix(arg, "evt_")
}

func (a *app) unsupportedID(arg string) int {
	return a.fail("UNSUPPORTED_ID", arg+" is an ID from Granola's MCP server. The CLI uses Granola's own meeting IDs, and one cannot be converted into the other.", "Find the meeting with granola meetings --search TITLE or --date DAY, and use the ID that prints.", exitUsage)
}

// hasCachedTranscript reports whether the local copy holds a meeting's
// transcript, as opposed to never having downloaded one.
func hasCachedTranscript(m api.Meeting) bool {
	return m.TranscriptSynced || len(m.Transcript) > 0
}

func (a *app) noCachedTranscript(arg string) int {
	return a.fail("NOT_FOUND", "No transcript for "+arg+" in the local copy.", "Run granola sync, or drop --cached.", exitNotFound)
}

func (a *app) notFound(arg string) int {
	return a.fail("NOT_FOUND", "No meeting matches "+arg+".", "Run granola meetings to list IDs.", exitNotFound)
}

func (a *app) meeting(ctx context.Context, args []string) int {
	flags, pos, err := parseFlags(args, map[string]bool{"transcript": false, "cached": false})
	if err != nil {
		return a.usageErr(err)
	}
	if len(pos) != 1 {
		return a.usageErr(errors.New("usage: granola meeting <id> [--transcript] [--cached]"))
	}
	if foreignID(pos[0]) {
		return a.unsupportedID(pos[0])
	}
	withTranscript := flags["transcript"] != ""
	st, err := store.Open()
	if err != nil {
		return a.failErr(err)
	}
	owner := st.State().Owner
	shown := func(generation string, m api.Meeting) int {
		return a.result(generation, view{Meeting: m, RecordedByMe: recordedByMe(m, owner)}, meetingText(m, withTranscript, micLabel(m, owner)))
	}

	if flags["cached"] != "" {
		m, found, err := cachedMeeting(st, pos[0])
		if err != nil {
			return a.failErr(err)
		}
		if !found {
			return a.fail("NOT_FOUND", "No meeting matches "+pos[0]+" in the local copy.", "Run granola sync, or drop --cached.", exitNotFound)
		}
		if withTranscript && !hasCachedTranscript(m) {
			return a.noCachedTranscript(pos[0])
		}
		if !withTranscript {
			m.Transcript = nil
		}
		return shown(st.Generation(), m)
	}

	client, err := api.New()
	if err != nil {
		return a.failErr(err)
	}
	id, err := resolveLiveID(ctx, client, st, pos[0])
	if err != nil {
		return a.failErr(err)
	}
	if id == "" {
		return a.notFound(pos[0])
	}

	var (
		wg            sync.WaitGroup
		docs          []api.Document
		people        api.People
		utterances    []api.Utterance
		docErr        error
		peopleErr     error
		transcriptErr error
	)
	wg.Add(2)
	go func() { defer wg.Done(); docs, docErr = client.BatchDocuments(ctx, []string{id}, true) }()
	go func() { defer wg.Done(); people, peopleErr = client.People(ctx, id) }()
	if withTranscript {
		wg.Add(1)
		go func() { defer wg.Done(); utterances, transcriptErr = client.Transcript(ctx, id) }()
	}
	wg.Wait()
	if docErr != nil {
		return a.failErr(docErr)
	}
	if transcriptErr != nil {
		return a.failErr(transcriptErr)
	}
	if peopleErr != nil && endsCommand(ctx, peopleErr) {
		return a.failErr(peopleErr)
	}
	docs = reconcile(docs)
	if len(docs) == 0 {
		return a.notFound(pos[0])
	}
	m := docs[0].Meeting()
	if peopleErr == nil {
		m.SetPeople(people)
	}
	m.Transcript = utterances
	return shown(client.Generation(), m)
}

func (a *app) transcript(ctx context.Context, args []string) int {
	flags, pos, err := parseFlags(args, map[string]bool{"timestamps": false, "source": true, "cached": false})
	if err != nil {
		return a.usageErr(err)
	}
	if len(pos) != 1 {
		return a.usageErr(errors.New("usage: granola transcript <id> [--timestamps] [--source me|them] [--cached]"))
	}
	source := ""
	switch flags["source"] {
	case "":
	case "me", sourceMe:
		source = sourceMe
	case "them", sourceThem:
		source = sourceThem
	default:
		return a.usageErr(errors.New("--source must be me or them"))
	}
	if foreignID(pos[0]) {
		return a.unsupportedID(pos[0])
	}
	st, err := store.Open()
	if err != nil {
		return a.failErr(err)
	}
	var (
		id         string
		header     api.Meeting
		utterances []api.Utterance
		generation = st.Generation()
	)
	if flags["cached"] != "" {
		m, found, err := cachedMeeting(st, pos[0])
		if err != nil {
			return a.failErr(err)
		}
		if !found || !hasCachedTranscript(m) {
			return a.noCachedTranscript(pos[0])
		}
		id, header, utterances = m.ID, m, m.Transcript
	} else {
		client, err := api.New()
		if err != nil {
			return a.failErr(err)
		}
		if id, err = resolveLiveID(ctx, client, st, pos[0]); err != nil {
			return a.failErr(err)
		}
		if id == "" {
			return a.notFound(pos[0])
		}
		// The meeting itself says who recorded it, which names the microphone
		// side. It also tells a meeting without a transcript from one that
		// is gone: the transcript endpoint answers empty for both, and a
		// prefix may have been resolved from an earlier sync.
		var (
			wg            sync.WaitGroup
			docs          []api.Document
			docErr        error
			transcriptErr error
		)
		wg.Add(2)
		go func() { defer wg.Done(); docs, docErr = client.BatchDocuments(ctx, []string{id}, false) }()
		go func() { defer wg.Done(); utterances, transcriptErr = client.Transcript(ctx, id) }()
		wg.Wait()
		if transcriptErr != nil {
			return a.failErr(transcriptErr)
		}
		switch {
		case docErr == nil:
			if docs = reconcile(docs); len(docs) == 0 {
				return a.notFound(pos[0])
			}
			header = docs[0].Header()
		case len(utterances) == 0 || endsCommand(ctx, docErr):
			return a.failErr(docErr)
		}
		generation = client.Generation()
	}
	mic := micLabel(header, st.State().Owner)
	text := transcriptText(utterances, flags["timestamps"] != "", source, mic)
	if source != "" {
		kept := make([]api.Utterance, 0, len(utterances))
		for _, u := range utterances {
			if u.Source == source {
				kept = append(kept, u)
			}
		}
		utterances = kept
	}
	if utterances == nil {
		utterances = []api.Utterance{}
	}
	// speakers says who each source value in the transcript is.
	speakers := map[string]string{sourceMe: mic, sourceThem: "Them"}
	return a.result(generation, map[string]any{"id": id, "speakers": speakers, "transcript": utterances}, text)
}

func (a *app) search(args []string) int {
	flags, pos, err := parseFlags(args, map[string]bool{"limit": true, "in": true, "date": true, "since": true, "until": true, "hits": true})
	if err != nil {
		return a.usageErr(err)
	}
	// Each argument is one term: a word, or a phrase when it was quoted.
	terms := store.Terms(pos)
	if len(terms) == 0 {
		return a.usageErr(errors.New("usage: granola search <query> [flags]"))
	}
	if in := flags["in"]; in != "" && in != "notes" && in != "transcript" {
		return a.usageErr(errors.New("--in must be notes or transcript"))
	}
	limit, err := intFlag(flags, "limit", 10)
	if err != nil {
		return a.usageErr(err)
	}
	hits, err := intFlag(flags, "hits", 3)
	if err != nil {
		return a.usageErr(err)
	}
	dates, err := parseRange(flags)
	if err != nil {
		return a.usageErr(err)
	}
	st, err := store.Open()
	if err != nil {
		return a.failErr(err)
	}
	state := st.State()
	if state.LastSync.IsZero() {
		return a.fail("NOT_SYNCED", "There is no local copy of your meetings yet.", "Run granola sync.", exitError)
	}
	due, err := autoSyncDue(st)
	if err != nil {
		return a.failErr(err)
	}
	var warnings []string
	if due {
		// Only this sync talks to Granola, so only it turns Ctrl+C into a
		// cancellation. The search after it keeps the OS's handling.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		warnings, err = a.autoSync(ctx, st)
		stop()
		if err != nil {
			return a.failErr(err)
		}
		state = st.State()
	}
	all, err := st.All()
	if err != nil {
		return a.failErr(err)
	}
	var meetings []api.Meeting
	for _, m := range all {
		if dates.contains(m.Date) {
			meetings = append(meetings, m)
		}
	}
	opts := store.SearchOptions{In: flags["in"], MaxHits: hits}
	results := store.Search(meetings, terms, opts)
	total := len(results)
	// A phrase that is found nowhere may still have its words close
	// together, which is what the same search finds without the quotes.
	hint := ""
	if total == 0 && slices.ContainsFunc(terms, store.IsPhrase) {
		words := strings.Fields(strings.Join(terms, " "))
		switch n := len(store.Search(meetings, words, opts)); n {
		case 0:
		case 1:
			hint = "Without the quotes, 1 meeting has these words close together."
		default:
			hint = fmt.Sprintf("Without the quotes, %d meetings have these words close together.", n)
		}
	}
	if len(results) > limit {
		results = results[:limit]
	}
	if results == nil {
		results = []store.Result{}
	}

	var b strings.Builder
	for _, w := range warnings {
		fmt.Fprintf(&b, "Warning: %s\n\n", w)
	}
	fmt.Fprintf(&b, "%d of %d meetings match %s (last sync %s)\n", total, len(meetings), describeTerms(terms), age(state.LastSync))
	if hint != "" {
		fmt.Fprintf(&b, "\n%s\n", hint)
	}
	for _, r := range results {
		fmt.Fprintf(&b, "\n%s  %s  %s\n", shortID(r.ID), localTime(r.Date, "2006-01-02"), r.Title)
		for _, h := range r.Hits {
			label := h.Field
			if h.Time != "" {
				label += " " + localTime(h.Time, "15:04:05")
			}
			fmt.Fprintf(&b, "  [%s] %s\n", label, h.Text)
		}
	}
	if total > len(results) {
		fmt.Fprintf(&b, "\nShowing %d. Use --limit to see more.\n", len(results))
	}
	data := map[string]any{"query": strings.Join(terms, " "), "terms": terms, "total": total, "searched": len(meetings), "last_sync": state.LastSync, "results": results}
	if hint != "" {
		data["hint"] = hint
	}
	if len(warnings) > 0 {
		data["warnings"] = warnings
	}
	return a.result(st.Generation(), data, b.String())
}

// describeTerms shows how a search was read: words as typed and phrases in
// quotes, with a plus between terms, which all have to match.
func describeTerms(terms []string) string {
	shown := make([]string, len(terms))
	for i, term := range terms {
		if store.IsPhrase(term) {
			term = `"` + term + `"`
		}
		shown[i] = term
	}
	return strings.Join(shown, " + ")
}

func (a *app) folders(ctx context.Context, args []string) int {
	if len(args) > 0 {
		return a.usageErr(fmt.Errorf("unexpected argument %q", args[0]))
	}
	client, err := api.New()
	if err != nil {
		return a.failErr(err)
	}
	folders, err := client.Folders(ctx)
	if err != nil {
		return a.failErr(err)
	}
	sort.Slice(folders, func(i, j int) bool { return strings.ToLower(folders[i].Title) < strings.ToLower(folders[j].Title) })
	var b strings.Builder
	if len(folders) == 0 {
		b.WriteString("No folders found.")
	} else {
		fmt.Fprintf(&b, "%-8s  %8s  %s\n", "ID", "MEETINGS", "NAME")
		for _, f := range folders {
			fmt.Fprintf(&b, "%-8s  %8d  %s\n", shortID(f.ID), len(f.DocumentIDs), f.Title)
		}
	}
	return a.result(client.Generation(), map[string]any{"folders": folders}, b.String())
}

func (a *app) workspaces(ctx context.Context, args []string) int {
	if len(args) > 0 {
		return a.usageErr(fmt.Errorf("unexpected argument %q", args[0]))
	}
	client, err := api.New()
	if err != nil {
		return a.failErr(err)
	}
	workspaces, err := client.Workspaces(ctx)
	if err != nil {
		return a.failErr(err)
	}
	var b strings.Builder
	if len(workspaces) == 0 {
		b.WriteString("No workspaces found.")
	} else {
		fmt.Fprintf(&b, "%-8s  %-10s  %s\n", "ID", "ROLE", "NAME")
		for _, w := range workspaces {
			fmt.Fprintf(&b, "%-8s  %-10s  %s\n", shortID(w.ID), w.Role, w.Name)
		}
	}
	return a.result(client.Generation(), map[string]any{"workspaces": workspaces}, b.String())
}
