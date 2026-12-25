package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinngr/granola-cli/internal/api"
	"github.com/kevinngr/granola-cli/internal/config"
	"github.com/kevinngr/granola-cli/internal/store"
	"github.com/kevinngr/granola-cli/internal/version"
)

const (
	ownID    = "11111111-aaaa-4aaa-8aaa-000000000001"
	sharedID = "22222222-bbbb-4bbb-8bbb-000000000002"
	// missingID is a well-formed ID of a meeting that does not exist.
	missingID = "99999999-dddd-4ddd-8ddd-000000000009"
)

// fakeGranola serves the private endpoints the CLI uses. It rejects the
// "stale" token so the refresh path runs.
type fakeGranola struct {
	refreshes    atomic.Int32
	requests     atomic.Int32
	listRequests atomic.Int32

	// failTranscripts makes transcript downloads fail with a client error.
	failTranscripts      atomic.Bool
	transcriptRetryAfter atomic.Value
	// revokeOnTranscript makes the transcript endpoint reject every token.
	revokeOnTranscript atomic.Bool
	// refreshGate, when set, holds every refresh request until released.
	refreshGate atomic.Value
	// onTranscript, when set, runs before each transcript request is answered.
	onTranscript atomic.Value
	onUserInfo   atomic.Value
	// workspacesBody, when set, replaces the workspace listing's response.
	workspacesBody atomic.Value
	// retryAfter, when set, makes the document listing answer 429 with
	// this Retry-After header.
	retryAfter atomic.Value
	// bigFolder adds a folder of 120 shared meetings to the folder listing.
	bigFolder atomic.Bool
	// largestBatch records the most IDs any batch request carried.
	largestBatch atomic.Int32
	// listBody, when set, replaces the document listing's response body.
	listBody atomic.Value
	// batchBody, when set, replaces the batch endpoint's response body.
	batchBody atomic.Value
	// foldersBody, when set, replaces the folder listing's response body.
	foldersBody atomic.Value
	// calendarOrder makes the listing return 100 recently created documents
	// for old events, then one older document for the newest event.
	calendarOrder atomic.Bool
	// failFolders makes the folder listing fail with a client error.
	failFolders atomic.Bool
	// twoPages makes the listing span two pages, with a meeting on the
	// second page that shares its 8-character prefix with ownID.
	twoPages atomic.Bool
}

// gate pauses a request inside the fake: arrived closes when the first one
// gets there, and it continues when release is closed.
type gate struct {
	once    sync.Once
	opened  sync.Once
	arrived chan struct{}
	release chan struct{}
}

// newGate returns a gate that opens by the end of the test at the latest,
// so a failing test cannot leave a request, and the fake's shutdown, hanging.
func newGate(t *testing.T) *gate {
	g := &gate{arrived: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

// wait blocks until a request reaches the gate. A command that finishes
// first never made that request, and the test fails instead of hanging.
func (g *gate) wait(t *testing.T, command <-chan int) {
	t.Helper()
	select {
	case <-g.arrived:
	case code := <-command:
		t.Fatalf("the command finished with exit %d before its request reached the gate", code)
	case <-time.After(10 * time.Second):
		t.Fatal("no request reached the gate")
	}
}

func (g *gate) open() { g.opened.Do(func() { close(g.release) }) }

const (
	clashingID = "11111111-dddd-4ddd-8ddd-000000000004"
	deletedID  = "11111111-cccc-4ccc-8ccc-000000000003"
)

func (f *fakeGranola) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }

		if r.URL.Path == "/v1/refresh-access-token" {
			f.refreshes.Add(1)
			if g, ok := f.refreshGate.Load().(*gate); ok && g != nil {
				g.once.Do(func() { close(g.arrived) })
				<-g.release
			}
			if body["refresh_token"] != "refresh-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			reply(map[string]any{"access_token": "fresh", "refresh_token": "refresh-2"})
			return
		}
		if r.Header.Get("Authorization") != "Bearer fresh" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		doc := func(id, title, created string) map[string]any {
			return map[string]any{
				"id": id, "title": title, "created_at": created, "updated_at": created, "workspace_id": "w1",
				// The signed-in user's own note, unless a case says otherwise.
				"user_id":               "u-1",
				"google_calendar_event": map[string]any{"id": "event-" + id},
				"notes_markdown":        "Follow up on the **budget**",
				"people": map[string]any{
					"creator":   map[string]any{"name": "Kevin", "email": "kevin@example.com"},
					"attendees": []any{map[string]any{"email": "sarah@example.com", "details": map[string]any{"person": map[string]any{"name": map[string]any{"fullName": "Sarah Chen"}}}}},
				},
				"last_viewed_panel": map[string]any{"content": map[string]any{"type": "doc", "content": []any{
					map[string]any{"type": "heading", "attrs": map[string]any{"level": 3}, "content": []any{map[string]any{"type": "text", "text": "Decisions"}}},
					map[string]any{"type": "bulletList", "content": []any{
						map[string]any{"type": "listItem", "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "Launch moved to January"}}}}},
					}},
				}}},
			}
		}
		switch r.URL.Path {
		case "/v1/get-user-info":
			if hook, ok := f.onUserInfo.Load().(func()); ok {
				hook()
			}
			reply(map[string]any{"email": "kevin@example.com"})
		case "/v2/get-documents":
			f.listRequests.Add(1)
			if wait, ok := f.retryAfter.Load().(string); ok && wait != "" {
				w.Header().Set("Retry-After", wait)
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if raw, ok := f.listBody.Load().(string); ok && raw != "" {
				_, _ = io.WriteString(w, raw)
				return
			}
			if f.calendarOrder.Load() {
				event := func(d map[string]any, start string) map[string]any {
					d["google_calendar_event"] = map[string]any{"start": map[string]any{"dateTime": start}}
					return d
				}
				switch body["offset"].(float64) {
				case 0:
					var docs []any
					for i := 0; i < 100; i++ {
						docs = append(docs, event(doc(fmt.Sprintf("a%07d-eeee-4eee-8eee-000000000000", i), "Old Event", "2026-11-30T10:00:00Z"), "2026-10-01T09:00:00Z"))
					}
					reply(map[string]any{"docs": docs})
				case 100:
					reply(map[string]any{"docs": []any{event(doc(clashingID, "Newest Event", "2026-11-01T10:00:00Z"), "2026-12-01T09:00:00Z")}})
				default:
					reply(map[string]any{"docs": []any{}})
				}
				return
			}
			if f.twoPages.Load() {
				switch body["offset"].(float64) {
				case 0:
					docs := []any{doc(ownID, "Q4 Planning", "2026-11-20T10:00:00Z")}
					for i := 1; i < 100; i++ {
						docs = append(docs, doc(fmt.Sprintf("f%07d-eeee-4eee-8eee-000000000000", i), "Filler", "2026-10-01T10:00:00Z"))
					}
					reply(map[string]any{"docs": docs})
				case 100:
					reply(map[string]any{"docs": []any{doc(clashingID, "Clash", "2026-09-01T10:00:00Z")}})
				default:
					reply(map[string]any{"docs": []any{}})
				}
				return
			}
			if body["offset"].(float64) > 0 {
				reply(map[string]any{"docs": []any{}})
				return
			}
			// Deleted, and sharing ownID's 8-character prefix: it must never
			// be listed, synced or counted as a prefix match.
			deleted := doc(deletedID, "Deleted", "2026-11-01T10:00:00Z")
			deleted["deleted_at"] = "2026-11-02T10:00:00Z"
			reply(map[string]any{"docs": []any{doc(ownID, "Q4 Planning", "2026-11-20T10:00:00Z"), deleted}})
		case "/v1/get-documents-batch":
			if raw, ok := f.batchBody.Load().(string); ok && raw != "" {
				_, _ = io.WriteString(w, raw)
				return
			}
			requested := body["document_ids"].([]any)
			for {
				seen := f.largestBatch.Load()
				if int32(len(requested)) <= seen || f.largestBatch.CompareAndSwap(seen, int32(len(requested))) {
					break
				}
			}
			// The live service rejects more than 50 IDs per request.
			if len(requested) > 50 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"message":"Bad Request"}`)
				return
			}
			// Like the live service: an empty list when none of the IDs exist.
			docs := []any{}
			for _, id := range requested {
				// Meetings reached through a folder were recorded by a
				// teammate.
				teammate := func(d map[string]any) map[string]any {
					d["user_id"] = "u-2"
					d["people"].(map[string]any)["creator"] = map[string]any{"name": "Maria Lopez", "email": "maria@example.com"}
					return d
				}
				if s, _ := id.(string); strings.HasPrefix(s, "b") {
					docs = append(docs, teammate(doc(s, "Big folder meeting", "2026-08-01T10:00:00Z")))
					continue
				}
				switch id {
				case ownID:
					docs = append(docs, doc(ownID, "Q4 Planning", "2026-11-20T10:00:00Z"))
				case sharedID:
					docs = append(docs, teammate(doc(sharedID, "Shared Standup", "2026-11-25T09:00:00Z")))
				}
			}
			reply(map[string]any{"docs": docs})
		case "/v1/get-document-metadata":
			reply(map[string]any{"attendees": []any{map[string]any{"name": "Sarah Chen", "email": "sarah@example.com"}}})
		case "/v1/get-document-transcript":
			if wait, ok := f.transcriptRetryAfter.Load().(string); ok {
				w.Header().Set("Retry-After", wait)
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if hook, ok := f.onTranscript.Load().(func()); ok {
				hook()
			}
			if f.revokeOnTranscript.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if f.failTranscripts.Load() {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// The live service answers 404 both for a meeting without a
			// transcript and for one that does not exist.
			if body["document_id"] == sharedID || body["document_id"] == missingID {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			reply([]any{
				map[string]any{"source": "microphone", "text": "Let's talk about pricing.", "start_timestamp": "2026-11-20T10:00:05Z"},
				map[string]any{"source": "system", "text": "The enterprise tier needs a discount.", "start_timestamp": "2026-11-20T10:00:09Z"},
				map[string]any{"source": "system", "text": "Agreed.", "start_timestamp": "2026-11-20T10:00:12Z"},
			})
		case "/v1/get-document-lists-metadata":
			if f.failFolders.Load() {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if raw, ok := f.foldersBody.Load().(string); ok && raw != "" {
				_, _ = io.WriteString(w, raw)
				return
			}
			lists := map[string]any{"f1": map[string]any{"id": "f1", "title": "Team", "document_ids": []any{ownID, sharedID}}}
			if f.bigFolder.Load() {
				var ids []any
				for i := 0; i < 120; i++ {
					ids = append(ids, fmt.Sprintf("b%07d-eeee-4eee-8eee-000000000000", i))
				}
				lists["f2"] = map[string]any{"id": "f2", "title": "Big", "document_ids": ids}
			}
			reply(map[string]any{"lists": lists})
		case "/v1/get-workspaces":
			if raw, ok := f.workspacesBody.Load().(string); ok && raw != "" {
				_, _ = io.WriteString(w, raw)
				return
			}
			reply(map[string]any{"workspaces": []any{map[string]any{"role": "admin", "workspace": map[string]any{"workspace_id": "w1", "display_name": "Acme"}}}})
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// Dates are printed and filtered in local time. It is pinned once, before
// any test starts, so the tests mean the same in every timezone.
func TestMain(m *testing.M) {
	time.Local = time.UTC
	os.Exit(m.Run())
}

func setup(t *testing.T) *fakeGranola {
	t.Helper()
	fake := &fakeGranola{}
	server := httptest.NewServer(fake.handler(t))
	t.Cleanup(server.Close)
	t.Setenv("GRANOLA_API_URL", server.URL)
	t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
	if err := config.SaveCredentials(config.Credentials{AccessToken: "stale", RefreshToken: "refresh-1", Account: "user-1", Generation: "gen-1"}); err != nil {
		t.Fatal(err)
	}
	return fake
}

// seed writes a meeting to the local copy the way a sync does: staged, then
// committed.
func seed(st *store.Store, m api.Meeting) error {
	stage, err := st.BeginStage()
	if err != nil {
		return err
	}
	defer stage.Close()
	if err := stage.Put(m); err != nil {
		return err
	}
	return stage.Commit()
}

// capPages sets the listing cap for the rest of the test.
func capPages(t *testing.T, pages int) {
	t.Helper()
	previous := maxPages
	maxPages = pages
	t.Cleanup(func() { maxPages = previous })
}

func run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(args, strings.NewReader(""), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func mustRun(t *testing.T, args ...string) string {
	t.Helper()
	code, stdout, stderr := run(t, args...)
	if code != 0 {
		t.Fatalf("granola %s: exit %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), code, stdout, stderr)
	}
	return stdout
}

func TestRefreshesRejectedTokenOnceAndStoresIt(t *testing.T) {
	fake := setup(t)
	out := mustRun(t, "auth", "status")
	if !strings.Contains(out, "kevin@example.com") {
		t.Fatalf("status output: %s", out)
	}
	mustRun(t, "workspaces")
	if got := fake.refreshes.Load(); got != 1 {
		t.Fatalf("refreshes = %d, want 1 (the rotated token must be stored and reused)", got)
	}
	creds, _, _ := config.LoadCredentials()
	if creds.AccessToken != "fresh" || creds.RefreshToken != "refresh-2" || creds.Account != "user-1" {
		t.Fatalf("stored credentials = %+v", creds)
	}
}

func TestStatusRejectsSignOutDuringUserInfo(t *testing.T) {
	fake := setup(t)
	fake.onUserInfo.Store(func() {
		if code, out := quiet("auth", "logout"); code != exitOK {
			t.Errorf("logout failed: %s", out)
		}
	})
	code, out, _ := run(t, "--json", "auth", "status")
	if code != exitAuth || !strings.Contains(out, "SESSION_REPLACED") || strings.Contains(out, "kevin@example.com") {
		t.Errorf("status after logout: exit %d, %s", code, out)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestFailedOutputReturnsError(t *testing.T) {
	setup(t)
	failed := writerFunc(func(p []byte) (int, error) { return len(p) / 2, io.ErrClosedPipe })
	for _, args := range [][]string{{"--json", "meetings"}, {"--agent", "meetings"}, {"meetings"}, {"commands"}, {"version"}, {"--help"}, {"--json", "unknown"}} {
		var stderr bytes.Buffer
		if code := Run(args, nil, failed, &stderr); code == exitOK || !strings.Contains(stderr.String(), io.ErrClosedPipe.Error()) {
			t.Errorf("failed write for %v: exit %d, stderr %q", args, code, stderr.String())
		}
	}
}

func TestExpiredSessionAsksForLogin(t *testing.T) {
	setup(t)
	_ = config.SaveCredentials(config.Credentials{AccessToken: "stale", RefreshToken: "revoked", Account: "user-1", Generation: "gen-1"})
	code, stdout, _ := run(t, "--json", "meetings")
	if code != exitAuth || !strings.Contains(stdout, "AUTH_REQUIRED") {
		t.Fatalf("exit %d, stdout %s", code, stdout)
	}
}

func TestNotSignedIn(t *testing.T) {
	t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
	code, _, stderr := run(t, "meetings")
	if code != exitAuth || !strings.Contains(stderr, "granola auth login") {
		t.Fatalf("exit %d, stderr %s", code, stderr)
	}
}

func TestMeetingsListSkipsDeletedAndFilters(t *testing.T) {
	fake := setup(t)
	out := mustRun(t, "meetings")
	if fake.listRequests.Load() != 1 {
		t.Fatal("short first page triggered additional requests")
	}
	if !strings.Contains(out, "Q4 Planning") || strings.Contains(out, "Deleted") {
		t.Fatalf("list output: %s", out)
	}
	if out := mustRun(t, "meetings", "--attendee", "sarah", "--search", "planning"); !strings.Contains(out, "Q4 Planning") {
		t.Fatalf("filtered output: %s", out)
	}
	// Each filter also has to reject: the only meeting has no such attendee
	// and no such title. "budget" is in its notes, which a listing neither
	// searches nor prints.
	for _, filter := range [][]string{{"--attendee", "nobody"}, {"--search", "budget"}} {
		if out := mustRun(t, append([]string{"meetings"}, filter...)...); !strings.Contains(out, "No meetings found") {
			t.Fatalf("meetings %v listed a meeting that does not match: %s", filter, out)
		}
	}
	if out := mustRun(t, "--agent", "meetings"); strings.Contains(out, "budget") || strings.Contains(out, "Decisions") {
		t.Fatalf("a listing carried notes or a summary: %s", out)
	}
	if out := mustRun(t, "meetings", "--until", "2026-11-19"); !strings.Contains(out, "No meetings found") {
		t.Fatalf("date filter output: %s", out)
	}
	// --until names a day and includes it.
	if out := mustRun(t, "meetings", "--since", "2026-11-20", "--until", "2026-11-20"); !strings.Contains(out, "Q4 Planning") {
		t.Fatalf("inclusive --until output: %s", out)
	}
	if out := mustRun(t, "meetings", "--folder", "team"); !strings.Contains(out, "Shared Standup") {
		t.Fatalf("folder output: %s", out)
	}
	if out := mustRun(t, "meetings", "--date", "2026-11-20"); !strings.Contains(out, "Q4 Planning") {
		t.Fatalf("--date output: %s", out)
	}
	if out := mustRun(t, "meetings", "--date", "2026-11-21"); !strings.Contains(out, "No meetings found") {
		t.Fatalf("--date on another day: %s", out)
	}
	if code, _, _ := run(t, "meetings", "--date", "today", "--since", "7d"); code != exitUsage {
		t.Fatalf("--date with --since: exit %d, want usage error", code)
	}
}

func TestWorkspaceFilterAcceptsNameOrID(t *testing.T) {
	fake := setup(t)
	// The fake's own meeting is in workspace w1, named Acme.
	for _, workspace := range []string{"acme", "w1"} {
		if out := mustRun(t, "meetings", "--workspace", workspace); !strings.Contains(out, "Q4 Planning") {
			t.Fatalf("--workspace %s output: %s", workspace, out)
		}
	}
	if code, _, _ := run(t, "meetings", "--workspace", "nope"); code != exitNotFound {
		t.Fatalf("unknown workspace: exit %d", code)
	}
	// A sync stores the workspaces' names, so the local copy answers by
	// name as well, without the network.
	mustRun(t, "sync", "--no-transcripts")
	before := fake.requests.Load()
	for _, workspace := range []string{"Acme", "w1"} {
		if out := mustRun(t, "meetings", "--cached", "--workspace", workspace); !strings.Contains(out, "Q4 Planning") {
			t.Fatalf("offline --workspace %s: %s", workspace, out)
		}
	}
	if code, _, _ := run(t, "meetings", "--cached", "--workspace", "nope"); code != exitNotFound {
		t.Fatalf("unknown workspace offline: exit %d", code)
	}
	if n := fake.requests.Load() - before; n != 0 {
		t.Fatalf("offline workspace filters sent %d requests", n)
	}
	fake.foldersBody.Store(fmt.Sprintf(`{"lists":[{"id":"a","workspace_id":"w2","title":"Team","document_ids":[]},{"id":"b","workspace_id":"w1","title":"Team","document_ids":[%q]}]}`, ownID))
	if out := mustRun(t, "meetings", "--live", "--workspace", "Acme", "--folder", "Team"); !strings.Contains(out, "Q4 Planning") || strings.Contains(out, "Shared Standup") {
		t.Fatal(out)
	}
	if code, _, msg := run(t, "meetings", "--live", "--folder", "Team"); code != exitUsage || !strings.Contains(msg, "AMBIGUOUS_FOLDER") {
		t.Fatalf("ambiguous folder: %d %s", code, msg)
	}
}

func TestTranscriptSourceFilter(t *testing.T) {
	setup(t)
	out := mustRun(t, "transcript", "11111111", "--source", "them")
	if strings.Contains(out, "pricing") || !strings.Contains(out, "Them: The enterprise tier needs a discount. Agreed.") {
		t.Fatalf("--source them output: %s", out)
	}
	// Before the first sync the CLI cannot tell whose note this is, so the
	// microphone side carries the recorder's name.
	if out := mustRun(t, "transcript", "11111111", "--source", "me"); out != "Kevin: Let's talk about pricing.\n" {
		t.Fatalf("--source me output: %q", out)
	}
	if code, _, _ := run(t, "transcript", "11111111", "--source", "everyone"); code != exitUsage {
		t.Fatalf("bad --source: exit %d", code)
	}
}

func TestDebugLogsRequestsButNeverTokens(t *testing.T) {
	setup(t)
	t.Setenv("GRANOLA_DEBUG", "2")
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	realStderr := os.Stderr
	os.Stderr = write
	t.Cleanup(func() {
		os.Stderr = realStderr
		_ = write.Close()
		_ = read.Close()
	})
	mustRun(t, "workspaces")
	os.Stderr = realStderr
	_ = write.Close()
	logged, _ := io.ReadAll(read)
	log := string(logged)
	for _, want := range []string{"POST /v1/get-workspaces -> 200", "POST /v1/refresh-access-token -> 200", "Acme"} {
		if !strings.Contains(log, want) {
			t.Errorf("debug log is missing %q:\n%s", want, log)
		}
	}
	for _, secret := range []string{"refresh-1", "refresh-2", "fresh\"", "Bearer"} {
		if strings.Contains(log, secret) {
			t.Errorf("debug log leaked %q:\n%s", secret, log)
		}
	}
}

func TestMeetingShowsEverythingInOneCall(t *testing.T) {
	setup(t)
	out := mustRun(t, "meeting", "11111111", "--transcript")
	for _, want := range []string{"# Q4 Planning", "Sarah Chen <sarah@example.com>", "**budget**", "### Decisions", "- Launch moved to January", "Recorded by: Kevin <kevin@example.com>", "Kevin: Let's talk about pricing.", "Them: The enterprise tier needs a discount. Agreed."} {
		if !strings.Contains(out, want) {
			t.Errorf("meeting output is missing %q:\n%s", want, out)
		}
	}
	code, _, stderr := run(t, "meeting", "99999999")
	if code != exitNotFound {
		t.Fatalf("unknown meeting: exit %d, stderr %s", code, stderr)
	}
}

func TestParseFlags(t *testing.T) {
	flags, pos, err := parseFlags([]string{"a", "--limit", "5", "b", "--cached", "--since=7d"}, map[string]bool{"limit": true, "cached": false, "since": true})
	if err != nil || flags["limit"] != "5" || flags["cached"] != "true" || flags["since"] != "7d" || strings.Join(pos, ",") != "a,b" {
		t.Fatalf("flags=%v pos=%v err=%v", flags, pos, err)
	}
	// A value that starts with -- needs the = form; separated, it is the
	// next flag, and the value was left out.
	if flags, _, err := parseFlags([]string{"--since=--x"}, map[string]bool{"since": true}); err != nil || flags["since"] != "--x" {
		t.Errorf("--since=--x: %v, %v", flags, err)
	}
	for _, bad := range [][]string{{"--nope"}, {"--limit"}, {"--cached=yes"}, {"--limit", "--cached"}, {"--limit", "--"}} {
		if _, _, err := parseFlags(bad, map[string]bool{"limit": true, "cached": false}); err == nil {
			t.Errorf("parseFlags(%v) accepted bad input", bad)
		}
	}
}

func TestParseDate(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 30, 0, 0, time.UTC)
	cases := map[string]string{
		"today":      "2026-12-02",
		"yesterday":  "2026-12-01",
		"7d":         "2026-11-25",
		"2w":         "2026-11-18",
		"1m":         "2026-11-02",
		"2026-01-05": "2026-01-05",
	}
	for input, want := range cases {
		got, dateOnly, err := parseDate(input, now)
		if err != nil || !dateOnly || got.Format("2006-01-02") != want {
			t.Errorf("parseDate(%q) = %v, %v, %v; want %s", input, got, dateOnly, err, want)
		}
	}
	for _, bad := range []string{"next tuesday", "99999999999d", "1317624576693539402w"} {
		if _, _, err := parseDate(bad, now); err == nil {
			t.Errorf("parseDate accepted %q", bad)
		}
	}
	// A month that lacks the day ends on its last day.
	endOfMarch := time.Date(2026, 3, 31, 9, 0, 0, 0, time.UTC)
	for input, want := range map[string]string{"1m": "2026-02-28", "2m": "2026-01-31", "13m": "2025-02-28"} {
		if got, _, err := parseDate(input, endOfMarch); err != nil || got.Format("2006-01-02") != want {
			t.Errorf("parseDate(%q) on March 31 = %v, %v; want %s", input, got, err, want)
		}
	}
	// --date excludes --since and --until even when they are given empty.
	for _, other := range []string{"since", "until"} {
		if _, err := parseRange(map[string]string{"date": "today", other: ""}); err == nil {
			t.Errorf("--date with an empty --%s was accepted", other)
		}
	}
}

func TestVersionOutput(t *testing.T) {
	if out := mustRun(t, "version"); out != "granola "+version.Version+"\n" {
		t.Fatalf("text version: %q", out)
	}
	var envelope struct {
		OK   bool
		Data struct{ Version string }
	}
	if err := json.Unmarshal([]byte(mustRun(t, "--json", "version")), &envelope); err != nil || !envelope.OK || envelope.Data.Version != version.Version {
		t.Fatalf("JSON version: %+v, error %v", envelope, err)
	}
	var data struct{ Version string }
	if err := json.Unmarshal([]byte(mustRun(t, "--version", "--agent")), &data); err != nil || data.Version != version.Version {
		t.Fatalf("agent version: %+v, error %v", data, err)
	}
}

func TestHelpInMachineModes(t *testing.T) {
	for _, args := range [][]string{{"--agent", "--help"}, {"--json", "help"}, {"--json"}} {
		var result struct {
			OK       bool
			Data     struct{ Commands []command }
			Commands []command
		}
		if err := json.Unmarshal([]byte(mustRun(t, args...)), &result); err != nil {
			t.Fatal(err)
		}
		if args[0] == "--json" && (!result.OK || len(result.Data.Commands) != len(catalog)) || args[0] == "--agent" && len(result.Commands) != len(catalog) {
			t.Fatalf("%v: %+v", args, result)
		}
	}
}

func TestTerminalTextAndFilteredTurns(t *testing.T) {
	setup(t)
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	m := api.Meeting{ID: ownID, Title: "A\x1b[2JB\rC\a", TranscriptSynced: true, Transcript: []api.Utterance{
		{Source: "system", Text: "First.", Start: "2026-12-01T10:00:00Z"},
		{Source: "microphone", Text: "Middle."},
		{Source: "system", Text: "Last.", Start: "2026-12-01T10:05:00Z"},
	}}
	if err := seed(st, m); err != nil {
		t.Fatal(err)
	}
	out := mustRun(t, "meeting", ownID, "--cached")
	if strings.ContainsAny(out, "\x1b\r\a") {
		t.Fatalf("terminal controls in %q", out)
	}
	var data api.Meeting
	if err := json.Unmarshal([]byte(mustRun(t, "--agent", "meeting", ownID, "--cached")), &data); err != nil || data.Title != m.Title {
		t.Fatal("machine output changed the title")
	}
	out = mustRun(t, "transcript", ownID, "--cached", "--timestamps", "--source", "them")
	if strings.Count(out, "] Them:") != 2 || !strings.Contains(out, "First.\n\n[") || strings.Contains(out, "Middle.") {
		t.Fatalf("filtered turns: %s", out)
	}
}

func TestLogoutKeepsUnreadableSessionForCleanup(t *testing.T) {
	setup(t)
	mustRun(t, "sync", "--no-transcripts")
	path := filepath.Join(os.Getenv("GRANOLA_HOME"), "credentials-"+config.OriginScope()+".json")
	for _, malformed := range []string{"{", "{}", "null"} {
		if err := os.WriteFile(path, []byte(malformed), 0600); err != nil {
			t.Fatal(err)
		}
		if code, _, _ := run(t, "auth", "logout"); code != exitError {
			t.Fatalf("logout exit %d for %q", code, malformed)
		}
		if d, err := os.ReadFile(path); err != nil || string(d) != malformed {
			t.Fatal("logout discarded credentials before clearing the cache")
		}
	}
}

func TestCorruptMeetingFailsCachedReadsAndCanBeResynced(t *testing.T) {
	setup(t)
	mustRun(t, "sync")
	files, err := filepath.Glob(filepath.Join(os.Getenv("GRANOLA_HOME"), "cache", "accounts", "*", "meetings", ownID+".json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one cached meeting file for %s: %v, %v", ownID, files, err)
	}
	if err := os.WriteFile(files[0], []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"meetings", "--cached"}, {"search", "pricing"}, {"meeting", ownID, "--cached"}, {"transcript", ownID, "--cached"}} {
		code, out, _ := run(t, append([]string{"--json"}, args...)...)
		var response struct {
			OK    bool
			Error struct{ Message string }
		}
		if err := json.Unmarshal([]byte(out), &response); err != nil || code != exitError || response.OK || !strings.Contains(response.Error.Message, ownID) {
			t.Errorf("%v with a corrupt entry: exit %d, %s", args, code, out)
		}
	}
	mustRun(t, "sync")
	if out := mustRun(t, "transcript", ownID, "--cached"); !strings.Contains(out, "pricing") {
		t.Errorf("cached transcript after repair: %s", out)
	}
}

func TestUnknownCommandAndCatalog(t *testing.T) {
	if code, _, _ := run(t, "nope"); code != exitUsage {
		t.Fatalf("unknown command exit = %d", code)
	}
	var data struct {
		Commands []command `json:"commands"`
	}
	if err := json.Unmarshal([]byte(mustRun(t, "--agent", "commands")), &data); err != nil || len(data.Commands) != len(catalog) {
		t.Fatalf("commands = %+v, err %v", data, err)
	}
}

func TestFailedRefreshKeepsTheOldTranscriptSearchable(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync")
	fake.failTranscripts.Store(true)
	out := mustRun(t, "sync", "--full")
	if !strings.Contains(out, "transcripts failed to download") {
		t.Fatalf("sync --full output: %s", out)
	}
	if out := mustRun(t, "search", "enterprise", "--in", "transcript"); !strings.Contains(out, "1 of 2 meetings match") {
		t.Fatalf("the old transcript was dropped: %s", out)
	}
	if out := mustRun(t, "transcript", ownID, "--cached"); !strings.Contains(out, "enterprise tier") {
		t.Fatalf("cannot read the retained transcript: %s", out)
	}
	// It is only marked stale, so the next sync downloads it again.
	fake.failTranscripts.Store(false)
	if out := mustRun(t, "sync"); !strings.Contains(out, "fetched 2 transcripts") {
		t.Fatalf("sync after recovery: %s", out)
	}
}

func TestMeetingsSortByInstantNotText(t *testing.T) {
	t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
	if err := config.SaveCredentials(config.Credentials{AccessToken: "token", Account: "user-1", Generation: "gen-1"}); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	// 10:00+02:00 is 08:00 UTC: earlier than 09:00Z, though it sorts later
	// as text. The fractional timestamp is the newest of the three.
	for id, date := range map[string]string{
		"aaaaaaaa-0000-4000-8000-000000000001": "2026-12-02T10:00:00+02:00",
		"bbbbbbbb-0000-4000-8000-000000000002": "2026-12-02T09:00:00Z",
		"cccccccc-0000-4000-8000-000000000003": "2026-12-02T09:00:00.500Z",
	} {
		if err := seed(st, api.Meeting{ID: id, Title: "pricing " + id[:8], Date: date}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SaveState(store.State{LastSync: time.Now()}); err != nil {
		t.Fatal(err)
	}
	order := func(out string) string {
		var ids []string
		for _, line := range strings.Split(out, "\n") {
			for _, id := range []string{"aaaaaaaa", "bbbbbbbb", "cccccccc"} {
				if strings.HasPrefix(line, id) {
					ids = append(ids, id)
				}
			}
		}
		return strings.Join(ids, " ")
	}
	const want = "cccccccc bbbbbbbb aaaaaaaa"
	if got := order(mustRun(t, "meetings", "--cached")); got != want {
		t.Errorf("meetings --cached order = %q, want %q", got, want)
	}
	// Equal scores fall back to the same chronological order.
	if got := order(mustRun(t, "search", "pricing")); got != want {
		t.Errorf("search order = %q, want %q", got, want)
	}
	if out := mustRun(t, "meetings", "--cached", "--limit", "1"); !strings.Contains(out, "cccccccc") {
		t.Errorf("--limit 1 returned the wrong meeting: %s", out)
	}
}

func TestUnreadableFolderListNeverPrunesTheCache(t *testing.T) {
	for _, body := range []string{
		`{"lists":"unexpected shape"}`, `{"lists":null}`, `{}`, `{"lists":[{"id":7}]}`,
		`{"lists":{"f1":{"title":"Team"}}}`, `{"lists":[{"id":"f1","document_ids":null}]}`,
		`{"lists":[{"id":"f1","documents":[{}]}]}`,
	} {
		fake := setup(t)
		mustRun(t, "sync", "--no-transcripts")
		fake.foldersBody.Store(body)
		out := mustRun(t, "sync", "--no-transcripts")
		if !strings.Contains(out, "removed 0 deleted") || !strings.Contains(out, "shared meetings were skipped") {
			t.Errorf("%s: sync output: %s", body, out)
		}
		if out := mustRun(t, "meeting", sharedID, "--cached"); !strings.Contains(out, "# Shared Standup") {
			t.Errorf("%s: the cached shared meeting was pruned: %s", body, out)
		}
		// The same unreadable list must not pass for "no shared meetings"
		// when resolving a prefix either.
		if code, stdout, _ := run(t, "--json", "meeting", "1111"); code != exitError || !strings.Contains(stdout, "LOOKUP_INCOMPLETE") {
			t.Errorf("%s: prefix lookup: exit %d, stdout %s", body, code, stdout)
		}
	}
	for _, body := range []string{`{"lists":{}}`, `{"lists":{"f1":{"document_ids":[]}}}`, `{"lists":[{"id":"f1","documents":[]}]}`} {
		fake := setup(t)
		mustRun(t, "sync", "--no-transcripts")
		fake.foldersBody.Store(body)
		if out := mustRun(t, "sync", "--no-transcripts"); !strings.Contains(out, "removed 1 deleted") || strings.Contains(out, "Warning") {
			t.Errorf("%s: empty folder membership: %s", body, out)
		}
	}
}

func TestLimitAppliesAfterSortingByCalendarDate(t *testing.T) {
	fake := setup(t)
	fake.calendarOrder.Store(true)
	out := mustRun(t, "meetings", "--limit", "1")
	if !strings.Contains(out, "Newest Event") || strings.Contains(out, "Old Event") {
		t.Fatalf("meetings --limit 1 output: %s", out)
	}
	if out := mustRun(t, "meetings", "--limit", "1", "--search", "event"); !strings.Contains(out, "Newest Event") {
		t.Fatalf("filtered --limit 1 output: %s", out)
	}
}

func TestInvalidDocumentListingNeverPrunesTheCache(t *testing.T) {
	for _, body := range []string{`{}`, `{"docs":null}`, `{"documents":[]}`, `{"docs":[null]}`, `{"docs":[{"id":"valid"},{"title":"Q4 Planning"}]}`} {
		fake := setup(t)
		mustRun(t, "sync", "--no-transcripts")
		fake.listBody.Store(body)
		code, stdout, _ := run(t, "--json", "sync", "--no-transcripts")
		if code != exitError || !strings.Contains(stdout, "unexpected response") {
			t.Errorf("%s: sync exit %d, stdout %s", body, code, stdout)
		}
		if code, stdout, _ := run(t, "--json", "meetings", "--live"); code != exitError {
			t.Errorf("%s: meetings exit %d, stdout %s", body, code, stdout)
		}
		fake.listBody.Store("")
		if out := mustRun(t, "meetings", "--cached"); !strings.Contains(out, "Q4 Planning") || !strings.Contains(out, "Shared Standup") {
			t.Errorf("%s: cached meetings were pruned: %s", body, out)
		}
	}
	// A real empty account is a present, empty collection.
	fake := setup(t)
	fake.listBody.Store(`{"docs":[]}`)
	fake.foldersBody.Store(`{"lists":{}}`)
	if out := mustRun(t, "meetings"); !strings.Contains(out, "No meetings found") {
		t.Errorf("empty account: %s", out)
	}
}

func TestInvalidBatchNeverPrunesSharedMeetings(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync", "--no-transcripts")
	for _, body := range []string{`{}`, `{"docs":[{}]}`, `{"documents":[{"title":"Shared Standup"}]}`} {
		fake.batchBody.Store(body)
		out := mustRun(t, "sync", "--no-transcripts")
		if !strings.Contains(out, "removed 0 deleted") || !strings.Contains(out, "Could not fetch shared meetings") {
			t.Fatalf("%s: sync output: %s", body, out)
		}
	}
	fake.batchBody.Store("")
	if out := mustRun(t, "meeting", sharedID, "--cached"); !strings.Contains(out, "# Shared Standup") {
		t.Fatalf("the cached shared meeting was pruned: %s", out)
	}
}

func TestLocalCopyBelongsToOneAccount(t *testing.T) {
	setup(t)
	mustRun(t, "sync")
	if out := mustRun(t, "search", "pricing"); !strings.Contains(out, "1 of 2 meetings match") {
		t.Fatalf("first account search: %s", out)
	}

	// Another account signs in on the same machine.
	if err := config.SaveCredentials(config.Credentials{AccessToken: "fresh", RefreshToken: "r", Account: "user-2", Generation: "gen-2"}); err != nil {
		t.Fatal(err)
	}
	if code, stdout, _ := run(t, "--json", "search", "pricing"); code != exitError || !strings.Contains(stdout, "NOT_SYNCED") {
		t.Errorf("second account search: exit %d, stdout %s", code, stdout)
	}
	if out := mustRun(t, "meetings", "--cached"); !strings.Contains(out, "No meetings found") {
		t.Errorf("second account sees the first account's meetings: %s", out)
	}
	if code, _, _ := run(t, "meeting", ownID, "--cached"); code != exitNotFound {
		t.Errorf("second account read a cached meeting by ID: exit %d", code)
	}

	// The first account's copy is still there for the first account.
	if err := config.SaveCredentials(config.Credentials{AccessToken: "fresh", RefreshToken: "r", Account: "user-1", Generation: "gen-1"}); err != nil {
		t.Fatal(err)
	}
	if out := mustRun(t, "search", "pricing"); !strings.Contains(out, "1 of 2 meetings match") {
		t.Errorf("first account after switching back: %s", out)
	}
}

func TestLogoutRemovesTheLocalCopy(t *testing.T) {
	setup(t)
	mustRun(t, "sync")
	mustRun(t, "auth", "logout")
	if code, _, stderr := run(t, "search", "pricing"); code != exitAuth {
		t.Fatalf("search after logout: exit %d, stderr %s", code, stderr)
	}
	// Signing back in as the same account finds nothing left over.
	if err := config.SaveCredentials(config.Credentials{AccessToken: "fresh", RefreshToken: "r", Account: "user-1", Generation: "gen-1"}); err != nil {
		t.Fatal(err)
	}
	if code, stdout, _ := run(t, "--json", "search", "pricing"); code != exitError || !strings.Contains(stdout, "NOT_SYNCED") {
		t.Fatalf("search after signing back in: exit %d, stdout %s", code, stdout)
	}
}

func TestFinishLoginSelectsOrClearsTheLocalCopy(t *testing.T) {
	jwt := func(sub string) string {
		payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + sub + `"}`))
		return "h." + payload + ".s"
	}
	a := &app{in: strings.NewReader(""), out: io.Discard, err: io.Discard}

	// The account comes from the token.
	t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
	t.Setenv("GRANOLA_API_URL", "http://127.0.0.1:1")
	if err := a.finishLogin(t.Context(), config.Credentials{AccessToken: jwt("user-9"), RefreshToken: "r"}); err != nil {
		t.Fatal(err)
	}
	first, _, _ := config.LoadCredentials()
	if first.Account != "user-9" || first.Generation == "" {
		t.Fatalf("stored session = %+v, want account user-9 and a generation", first)
	}
	// Signing in again, even as the same account, is a new sign-in.
	if err := a.finishLogin(t.Context(), config.Credentials{AccessToken: jwt("user-9"), RefreshToken: "r"}); err != nil {
		t.Fatal(err)
	}
	if second, _, _ := config.LoadCredentials(); second.Generation == "" || second.Generation == first.Generation {
		t.Fatalf("generation after a second sign-in = %q, first was %q", second.Generation, first.Generation)
	}

	// Unreadable token: user info names the account.
	setup(t)
	if err := a.finishLogin(t.Context(), config.Credentials{AccessToken: "fresh", RefreshToken: "r"}); err != nil {
		t.Fatal(err)
	}
	if creds, _, _ := config.LoadCredentials(); creds.Account != "email:kevin@example.com" {
		t.Fatalf("account = %q, want the email from user info", creds.Account)
	}

	// Neither works: the shared fallback copy is cleared, because it may
	// belong to whoever was signed in before.
	t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
	t.Setenv("GRANOLA_API_URL", "http://127.0.0.1:1")
	if err := config.SaveCredentials(config.Credentials{AccessToken: "opaque-old", RefreshToken: "r"}); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := seed(st, api.Meeting{ID: ownID, Title: "Someone else's meeting"}); err != nil {
		t.Fatal(err)
	}
	if err := a.finishLogin(t.Context(), config.Credentials{AccessToken: "opaque-new", RefreshToken: "r"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ownID); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the fallback copy survived a sign-in whose account is unknown")
	}
}

func TestTruncatedListingIsVisibleInJSON(t *testing.T) {
	fake := setup(t)
	read := func(args ...string) (complete bool, warnings []string, meetings int) {
		var data struct {
			Complete *bool    `json:"complete"`
			Warnings []string `json:"warnings"`
			Meetings []any    `json:"meetings"`
		}
		if err := json.Unmarshal([]byte(mustRun(t, args...)), &data); err != nil {
			t.Fatal(err)
		}
		if data.Complete == nil || data.Warnings == nil {
			t.Fatalf("granola %s: output lacks complete or warnings", strings.Join(args, " "))
		}
		return *data.Complete, data.Warnings, len(data.Meetings)
	}
	if complete, warnings, _ := read("--agent", "meetings"); !complete || len(warnings) != 0 {
		t.Errorf("whole listing: complete=%v warnings=%v", complete, warnings)
	}

	fake.twoPages.Store(true)
	capPages(t, 1)
	// The only September meeting is beyond the cap: the empty result is
	// not authoritative, and the output must say so.
	complete, warnings, meetings := read("--agent", "meetings", "--until", "2026-09-30")
	if complete || len(warnings) != 1 || meetings != 0 {
		t.Errorf("truncated listing: complete=%v warnings=%v meetings=%d", complete, warnings, meetings)
	}
	if out := mustRun(t, "meetings"); !strings.Contains(out, "Warning: Stopped listing at 100 meetings") {
		t.Errorf("truncated listing, text output: %s", out)
	}
}

// firstCallOnly returns a hook that runs fn on its first call and does
// nothing afterwards, including on calls made while fn is still running.
// A sync.Once would block those, and fn itself can cause more requests.
func firstCallOnly(fn func()) func() {
	var called atomic.Bool
	return func() {
		if called.CompareAndSwap(false, true) {
			fn()
		}
	}
}

// quiet runs a command from a goroutine, where t.Fatal must not be called.
func quiet(args ...string) (int, string) {
	var stdout, stderr bytes.Buffer
	code := Run(args, strings.NewReader(""), &stdout, &stderr)
	return code, stdout.String() + stderr.String()
}

func TestSignOutWaitsForARefreshInFlight(t *testing.T) {
	fake := setup(t)
	g := newGate(t)
	fake.refreshGate.Store(g)

	// A command starts refreshing its token and the request hangs.
	command := make(chan int, 1)
	go func() { code, _ := quiet("workspaces"); command <- code }()
	g.wait(t, command)

	// Sign-out must not complete while that refresh could still save.
	signOut := make(chan int, 1)
	go func() { code, _ := quiet("auth", "logout"); signOut <- code }()
	select {
	case <-signOut:
		t.Fatal("sign-out finished while a refresh was in flight")
	case <-time.After(200 * time.Millisecond):
	}

	g.open()
	if code := <-signOut; code != exitOK {
		t.Fatalf("sign-out: exit %d", code)
	}
	<-command
	// The refresh saved its tokens first and sign-out removed them: the
	// session is gone, not resurrected.
	if _, ok, _ := config.LoadCredentials(); ok {
		t.Fatal("the refresh recreated the session after sign-out")
	}
}

func TestSignInWaitsForARefreshInFlight(t *testing.T) {
	fake := setup(t)
	g := newGate(t)
	fake.refreshGate.Store(g)
	command := make(chan int, 1)
	go func() { code, _ := quiet("workspaces"); command <- code }()
	g.wait(t, command)

	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"user-9"}`))
	a := &app{in: strings.NewReader(""), out: io.Discard, err: io.Discard}
	signIn := make(chan error, 1)
	go func() {
		signIn <- a.finishLogin(context.Background(), config.Credentials{AccessToken: "h." + payload + ".s", RefreshToken: "r9"})
	}()
	select {
	case <-signIn:
		t.Fatal("sign-in finished while a refresh was in flight")
	case <-time.After(200 * time.Millisecond):
	}

	g.open()
	if err := <-signIn; err != nil {
		t.Fatal(err)
	}
	<-command
	// The new sign-in is what remains, not the older session's refresh.
	if creds, _, _ := config.LoadCredentials(); creds.Account != "user-9" || creds.RefreshToken != "r9" {
		t.Fatalf("stored session = %+v, want the new sign-in", creds)
	}
}

func TestSharedMeetingsAreFetchedInBatchesTheServiceAccepts(t *testing.T) {
	fake := setup(t)
	fake.bigFolder.Store(true)

	var listed struct {
		Meetings []struct {
			ID string `json:"id"`
		} `json:"meetings"`
	}
	if err := json.Unmarshal([]byte(mustRun(t, "--agent", "meetings", "--folder", "Big", "--limit", "500")), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Meetings) != 120 {
		t.Fatalf("folder listing returned %d meetings, want 120", len(listed.Meetings))
	}
	seen := map[string]bool{}
	for _, m := range listed.Meetings {
		seen[m.ID] = true
	}
	if len(seen) != 120 {
		t.Fatalf("folder listing returned %d distinct meetings, want 120", len(seen))
	}

	out := mustRun(t, "sync", "--no-transcripts")
	if !strings.Contains(out, "Synced 122 meetings") || strings.Contains(out, "Warning") {
		t.Fatalf("sync output: %s", out)
	}
	if got := fake.largestBatch.Load(); got != 50 {
		t.Fatalf("largest batch request carried %d IDs, want 50", got)
	}
}

func TestSignInFailsClosedWhenTheOldFallbackCopyCannotBeRemoved(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the test cannot write to")
	}
	t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
	t.Setenv("GRANOLA_API_URL", "http://127.0.0.1:1") // the account stays unknown
	previous := config.Credentials{AccessToken: "opaque-old", RefreshToken: "r", Generation: "gen-old"}
	if err := config.SaveCredentials(previous); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := seed(st, api.Meeting{ID: ownID, Title: "The previous user's meeting"}); err != nil {
		t.Fatal(err)
	}
	// Make the previous user's copy impossible to delete.
	cache, _ := config.CacheDir()
	var locked []string
	_ = filepath.WalkDir(filepath.Join(cache, "accounts"), func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			locked = append(locked, path)
		}
		return nil
	})
	for _, dir := range locked {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, dir := range locked {
			_ = os.Chmod(dir, 0o700)
		}
	})

	a := &app{in: strings.NewReader(""), out: io.Discard, err: io.Discard}
	err = a.finishLogin(context.Background(), config.Credentials{AccessToken: "opaque-new", RefreshToken: "r2"})
	if err == nil {
		t.Fatal("sign-in succeeded although the previous copy could not be removed")
	}
	// The new session was never stored.
	if stored, _, _ := config.LoadCredentials(); stored != previous {
		t.Fatalf("stored session = %+v, want the previous one untouched", stored)
	}
}

func TestFallbackCopiesAreSeparatePerSignIn(t *testing.T) {
	t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
	open := func(generation string) *store.Store {
		t.Helper()
		if err := config.SaveCredentials(config.Credentials{AccessToken: "opaque", Generation: generation}); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open()
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if err := seed(open("gen-a"), api.Meeting{ID: ownID, Title: "A's meeting"}); err != nil {
		t.Fatal(err)
	}
	// Even without the clean-up at sign-in, another sign-in opens another copy.
	if _, err := open("gen-b").Get(ownID); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a second unknown-account sign-in opened the first one's copy")
	}
	if _, err := open("gen-a").Get(ownID); err != nil {
		t.Fatal("the first sign-in lost its own copy")
	}
	if err := store.ClearFallback(); err != nil {
		t.Fatal(err)
	}
	if _, err := open("gen-a").Get(ownID); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("ClearFallback left a fallback copy behind")
	}
}

func TestReadsReturnNothingAfterTheSessionIsGone(t *testing.T) {
	fake := setup(t)
	// Sign out while the transcript request is in flight. The access token
	// stays valid, so the request itself succeeds.
	signOut := func() {
		fake.onTranscript.Store(firstCallOnly(func() {
			if code, out := quiet("auth", "logout"); code != exitOK {
				t.Errorf("sign-out: exit %d: %s", code, out)
			}
		}))
	}
	signIn := func() {
		t.Helper()
		if err := config.SaveCredentials(config.Credentials{AccessToken: "fresh", RefreshToken: "refresh-1", Account: "user-1", Generation: "gen-1"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"transcript", ownID},
		{"meeting", ownID, "--transcript"},
		{"--agent", "transcript", ownID},
	} {
		signIn()
		signOut()
		code, stdout, stderr := run(t, args...)
		if code != exitAuth || !strings.Contains(stdout+stderr, "SESSION_REPLACED") {
			t.Errorf("granola %s across a sign-out: exit %d", strings.Join(args, " "), code)
		}
		if strings.Contains(stdout, "pricing") || strings.Contains(stdout, "enterprise") {
			t.Errorf("granola %s printed the transcript after sign-out: %s", strings.Join(args, " "), stdout)
		}
	}

	// A new sign-in during the read is treated the same way.
	signIn()
	fake.onTranscript.Store(firstCallOnly(func() {
		_ = config.SaveCredentials(config.Credentials{AccessToken: "fresh", RefreshToken: "r", Account: "user-2", Generation: "gen-2"})
	}))
	if code, stdout, _ := run(t, "transcript", ownID); code != exitAuth || strings.Contains(stdout, "pricing") {
		t.Errorf("transcript across a sign-in: exit %d, stdout %s", code, stdout)
	}

	// Undisturbed, the same commands print.
	signIn()
	fake.onTranscript.Store(func() {})
	if out := mustRun(t, "transcript", ownID); !strings.Contains(out, "pricing") {
		t.Errorf("undisturbed transcript: %s", out)
	}
}

// Words all have to be there, close together. A quoted argument is a phrase:
// its words have to follow each other. The first line of the result says
// which of the two a search was read as.
func TestSearchReadsAQuotedArgumentAsAPhrase(t *testing.T) {
	setup(t)
	mustRun(t, "sync")
	first := func(args ...string) string {
		line, _, _ := strings.Cut(mustRun(t, append([]string{"search"}, args...)...), " (last sync")
		return line
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"pricing", "discount"}, `1 of 2 meetings match pricing + discount`},
		{[]string{"pricing discount"}, `0 of 2 meetings match "pricing discount"`},
		{[]string{"enterprise tier"}, `1 of 2 meetings match "enterprise tier"`},
		// From the end of one utterance into the next.
		{[]string{"about pricing. The enterprise"}, `1 of 2 meetings match "about pricing. The enterprise"`},
		{[]string{"enterprise tier", "pricing"}, `1 of 2 meetings match "enterprise tier" + pricing`},
		{[]string{"tier enterprise", "pricing"}, `0 of 2 meetings match "tier enterprise" + pricing`},
	} {
		if got := first(c.args...); got != c.want {
			t.Errorf("search %q: %q, want %q", c.args, got, c.want)
		}
	}

	// A phrase that is nowhere points at the search without the quotes,
	// when that one finds something.
	const hint = "Without the quotes, 1 meeting has these words close together."
	if out := mustRun(t, "search", "pricing discount"); !strings.Contains(out, "\n\n"+hint) {
		t.Errorf("no hint for a phrase whose words are close together: %s", out)
	}
	for _, args := range [][]string{{"search", "nowhere at all"}, {"search", "nowhere"}, {"search", "enterprise tier"}} {
		if out := mustRun(t, args...); strings.Contains(out, "Without the quotes") {
			t.Errorf("%v: a hint that does not apply: %s", args, out)
		}
	}

	var data struct {
		Query string   `json:"query"`
		Terms []string `json:"terms"`
		Total int      `json:"total"`
		Hint  string   `json:"hint"`
	}
	if err := json.Unmarshal([]byte(mustRun(t, "--agent", "search", "Enterprise  tier", "pricing")), &data); err != nil {
		t.Fatal(err)
	}
	if data.Query != "Enterprise tier pricing" || !slices.Equal(data.Terms, []string{"Enterprise tier", "pricing"}) || data.Total != 1 || data.Hint != "" {
		t.Errorf("JSON for a phrase and a word: %+v", data)
	}
	data.Hint = ""
	if err := json.Unmarshal([]byte(mustRun(t, "--agent", "search", "pricing discount")), &data); err != nil {
		t.Fatal(err)
	}
	if data.Total != 0 || data.Hint != hint {
		t.Errorf("JSON for a phrase that is nowhere: %+v", data)
	}
}

func TestEndOfOptionsMarkerKeepsLiteralArguments(t *testing.T) {
	setup(t)
	mustRun(t, "sync")
	for _, literal := range []string{"--json", "--agent", "--help", "-h"} {
		code, stdout, stderr := run(t, "search", "--", literal)
		want := "0 of 2 meetings match " + literal + " ("
		if code != exitOK || !strings.Contains(stdout, want) {
			t.Errorf("search -- %s: exit %d, stdout %q, stderr %q", literal, code, stdout, stderr)
		}
	}
	// Before the marker they are still flags, wherever they stand.
	if out := mustRun(t, "search", "pricing", "--json", "--", "--help"); !strings.HasPrefix(out, "{") || !strings.Contains(out, `"query": "pricing --help"`) {
		t.Errorf("--json before the marker: %s", out)
	}
	if out := mustRun(t, "search", "pricing", "--help"); !strings.Contains(out, "Usage:") {
		t.Errorf("--help before the marker: %s", out)
	}
}

func TestAnotherAPIOriginNeverReceivesTheSession(t *testing.T) {
	setup(t)
	var received atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(other.Close)
	// The session was stored for the first server. Under another origin
	// there is none, so nothing, and no token, is sent there.
	t.Setenv("GRANOLA_API_URL", other.URL)
	for _, args := range [][]string{{"meetings"}, {"auth", "status"}, {"sync"}, {"transcript", ownID}, {"meetings", "--cached"}} {
		if code, stdout, stderr := run(t, args...); code != exitAuth || !strings.Contains(stderr, "AUTH_REQUIRED") {
			t.Errorf("granola %s under another origin: exit %d, %s%s", strings.Join(args, " "), code, stdout, stderr)
		}
	}
	if n := received.Load(); n != 0 {
		t.Fatalf("the other origin received %d requests", n)
	}
}

func TestBatchDocumentThatWasNotRequestedIsRefused(t *testing.T) {
	fake := setup(t)
	fake.batchBody.Store(fmt.Sprintf(`{"docs":[{"id":%q,"title":"Someone else's meeting","created_at":"2026-11-25T09:00:00Z"}]}`, sharedID))
	code, stdout, stderr := run(t, "meeting", ownID)
	if code != exitError || !strings.Contains(stderr, "unexpected response") || strings.Contains(stdout, "Someone else") {
		t.Fatalf("meeting answered with another document: exit %d, stdout %s, stderr %s", code, stdout, stderr)
	}
}

func TestMissingMeetingIsNotAnEmptyTranscript(t *testing.T) {
	fake := setup(t)
	if code, stdout, stderr := run(t, "transcript", missingID); code != exitNotFound || !strings.Contains(stderr, "NOT_FOUND") {
		t.Fatalf("transcript of a meeting that does not exist: exit %d, %s%s", code, stdout, stderr)
	}
	// A meeting that exists and has no transcript is still a success.
	if out := mustRun(t, "transcript", sharedID); !strings.Contains(out, "No transcript available") {
		t.Fatalf("transcript of a meeting without one: %s", out)
	}
	mustRun(t, "sync", "--no-transcripts")
	fake.batchBody.Store(`{"docs":[]}`)
	for _, id := range []string{sharedID, sharedID[:8]} {
		if code, _, stderr := run(t, "transcript", id); code != exitNotFound || !strings.Contains(stderr, "NOT_FOUND") {
			t.Errorf("after the cached meeting disappeared, transcript %s: exit %d, %s", id, code, stderr)
		}
	}
}

func TestDeletedSharedCopyWinsInBatchLookups(t *testing.T) {
	fake := setup(t)
	fake.batchBody.Store(fmt.Sprintf(`{"docs":[{"id":%q},{"id":%q,"deleted_at":"2026-12-01T00:00:00Z"}]}`, sharedID, sharedID))
	for _, args := range [][]string{{"meeting", sharedID}, {"meeting", sharedID[:8]}, {"transcript", sharedID[:8]}} {
		if code, _, stderr := run(t, args...); code != exitNotFound || !strings.Contains(stderr, "NOT_FOUND") {
			t.Errorf("%v: exit %d, %s", args, code, stderr)
		}
	}
}

func TestFallbackCleanupBelongsToOneOrigin(t *testing.T) {
	t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
	origins := []string{"", "https://example.invalid"}
	stores := make([]*store.Store, 0, len(origins))
	for _, origin := range origins {
		t.Setenv("GRANOLA_API_URL", origin)
		if err := config.SaveCredentials(config.Credentials{AccessToken: "fixture", Generation: "same-generation"}); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open()
		if err != nil {
			t.Fatal(err)
		}
		if err := seed(st, api.Meeting{ID: ownID, Title: origin}); err != nil {
			t.Fatal(err)
		}
		stores = append(stores, st)
	}
	if err := store.ClearFallback(); err != nil {
		t.Fatal(err)
	}
	if _, err := stores[1].Get(ownID); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("custom origin's fallback survived cleanup", err)
	}
	if m, err := stores[0].Get(ownID); err != nil || m.Title != origins[0] {
		t.Fatal("custom origin changed the default origin's fallback", err)
	}
}

func TestCachedMeetingSaysWhenItsTranscriptWasNeverDownloaded(t *testing.T) {
	setup(t)
	mustRun(t, "sync", "--no-transcripts")
	if out := mustRun(t, "meeting", ownID, "--cached"); !strings.Contains(out, "# Q4 Planning") {
		t.Fatalf("cached meeting without --transcript: %s", out)
	}
	code, stdout, stderr := run(t, "meeting", ownID, "--cached", "--transcript")
	if code != exitNotFound || !strings.Contains(stderr, "No transcript for") || !strings.Contains(stderr, "granola sync") {
		t.Fatalf("cached meeting with a transcript that was never downloaded: exit %d, %s%s", code, stdout, stderr)
	}
	mustRun(t, "sync")
	if out := mustRun(t, "meeting", ownID, "--cached", "--transcript"); !strings.Contains(out, "Me: Let's talk about pricing.") {
		t.Fatalf("cached meeting after a full sync: %s", out)
	}
}

func TestListingCountsADocumentOnceAndDropsDeletedCopies(t *testing.T) {
	fake := setup(t)
	const removedID = "33333333-cccc-4ccc-8ccc-000000000003"
	doc := func(id, title, created, deleted string) string {
		return fmt.Sprintf(`{"id":%q,"title":%q,"created_at":%q,"deleted_at":%s}`, id, title, created, deleted)
	}
	// The newest meeting appears twice, as when a page boundary moves, and
	// another appears both live and deleted.
	fake.listBody.Store(`{"docs":[` + strings.Join([]string{
		doc(ownID, "Newest", "2026-11-20T10:00:00Z", "null"),
		doc(ownID, "Newest", "2026-11-20T10:00:00Z", "null"),
		doc(removedID, "Removed", "2026-11-19T10:00:00Z", "null"),
		doc(sharedID, "Older", "2026-11-01T10:00:00Z", "null"),
		doc(removedID, "Removed", "2026-11-19T10:00:00Z", `"2026-11-21T10:00:00Z"`),
	}, ",") + `]}`)
	out := mustRun(t, "meetings", "--limit", "2")
	if strings.Count(out, "Newest") != 1 || !strings.Contains(out, "Older") || strings.Contains(out, "Removed") {
		t.Fatalf("meetings --limit 2: %s", out)
	}
	if code, _, _ := run(t, "meeting", "33333333"); code != exitNotFound {
		t.Fatalf("a prefix of the deleted meeting: exit %d, want not found", code)
	}
}

func TestWorkspaceNameSharedByTwoWorkspacesIsRefused(t *testing.T) {
	fake := setup(t)
	fake.workspacesBody.Store(`{"workspaces":[
		{"role":"admin","workspace":{"workspace_id":"w2","display_name":"Acme"}},
		{"role":"member","workspace":{"workspace_id":"w1","display_name":"acme"}},
		{"role":"member","workspace":{"workspace_id":"x9","display_name":"w1"}}]}`)
	code, _, stderr := run(t, "meetings", "--workspace", "Acme")
	if code != exitUsage || !strings.Contains(stderr, "AMBIGUOUS_WORKSPACE") {
		t.Fatalf("shared workspace name: exit %d, %s", code, stderr)
	}
	// An exact ID is never ambiguous, even when another workspace is named
	// after it.
	if out := mustRun(t, "meetings", "--workspace", "w1"); !strings.Contains(out, "Q4 Planning") {
		t.Fatalf("--workspace w1: %s", out)
	}
	if out := mustRun(t, "meetings", "--workspace", "w2"); !strings.Contains(out, "No meetings found") {
		t.Fatalf("--workspace w2: %s", out)
	}
}

func TestLongRetryAfterEndsTheCommandInsteadOfRetryingEarly(t *testing.T) {
	fake := setup(t)
	fake.retryAfter.Store("60")
	started := time.Now()
	code, _, stderr := run(t, "meetings")
	if code != exitError || !strings.Contains(stderr, "RATE_LIMITED") || !strings.Contains(stderr, "1m0s") {
		t.Fatalf("rate-limited listing: exit %d, %s", code, stderr)
	}
	if waited := time.Since(started); waited > 5*time.Second {
		t.Errorf("waited %s for a retry the service forbade", waited)
	}
	if n := fake.listRequests.Load(); n != 1 {
		t.Errorf("%d listing requests, want 1: the others would all be too early", n)
	}
}

func TestFolderWithoutAWorkspaceIsFoundByItsID(t *testing.T) {
	fake := setup(t)
	fake.foldersBody.Store(fmt.Sprintf(`{"lists":[{"id":"loose","title":"Loose","document_ids":[%q]}]}`, ownID))
	if out := mustRun(t, "meetings", "--workspace", "w1", "--folder", "loose"); !strings.Contains(out, "Q4 Planning") {
		t.Fatalf("folder by ID under a workspace filter: %s", out)
	}
	// By name it is still not in that workspace.
	if code, _, _ := run(t, "meetings", "--workspace", "w1", "--folder", "Loose"); code != exitNotFound {
		t.Fatalf("folder by name under a workspace filter: exit %d", code)
	}
}

// listing decodes what granola --agent meetings prints.
type listing struct {
	Meetings []struct {
		ID              string   `json:"id"`
		Title           string   `json:"title"`
		OwnerID         string   `json:"owner_id"`
		CalendarEventID string   `json:"calendar_event_id"`
		RecordedByMe    *bool    `json:"recorded_by_me"`
		OtherRecordings []string `json:"other_recordings"`
	} `json:"meetings"`
	Complete         bool       `json:"complete"`
	Warnings         []string   `json:"warnings"`
	Source           string     `json:"source"`
	LastSync         *time.Time `json:"last_sync"`
	HiddenDuplicates *int       `json:"hidden_duplicates"`
}

func list(t *testing.T, args ...string) listing {
	t.Helper()
	var l listing
	if err := json.Unmarshal([]byte(mustRun(t, append([]string{"--agent", "meetings"}, args...)...)), &l); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l listing) titles() string {
	var titles []string
	for _, m := range l.Meetings {
		titles = append(titles, m.Title)
	}
	return strings.Join(titles, ", ")
}

func TestLiveListingIncludesMeetingsOtherPeopleShared(t *testing.T) {
	fake := setup(t)
	// Granola lists only the account's own meeting. The teammate's is named
	// by a folder, and must not be missing from a listing that says it is
	// complete.
	l := list(t)
	if l.titles() != "Shared Standup, Q4 Planning" || !l.Complete || l.Source != "live" || l.LastSync != nil {
		t.Fatalf("live listing: %+v", l)
	}
	shared, own := l.Meetings[0], l.Meetings[1]
	if own.RecordedByMe == nil || !*own.RecordedByMe || shared.RecordedByMe == nil || *shared.RecordedByMe {
		t.Errorf("recorded_by_me: own %v, shared %v", own.RecordedByMe, shared.RecordedByMe)
	}
	if own.OwnerID != "u-1" || shared.OwnerID != "u-2" || own.CalendarEventID != "event-"+ownID {
		t.Errorf("owner and event: %+v, %+v", own, shared)
	}
	// Without the folders the shared meetings are unknown, and the listing
	// says so instead of passing for whole.
	fake.failFolders.Store(true)
	if l := list(t); l.titles() != "Q4 Planning" || l.Complete || len(l.Warnings) != 1 || !strings.Contains(l.Warnings[0], "shared meetings were skipped") {
		t.Fatalf("listing without folders: %+v", l)
	}
	if out := mustRun(t, "meetings"); !strings.Contains(out, "Warning: Could not list folders") || !strings.Contains(out, "Q4 Planning") {
		t.Fatalf("listing without folders, as text: %s", out)
	}
}

func TestListingReadsTheLocalCopyOnceSynced(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync", "--no-transcripts")
	before := fake.requests.Load()
	l := list(t)
	if l.Source != "local" || l.LastSync == nil || !l.Complete || l.titles() != "Shared Standup, Q4 Planning" {
		t.Fatalf("listing after a sync: %+v", l)
	}
	if out := mustRun(t, "meetings"); !strings.Contains(out, "From the local copy, synced just now. Add --live") {
		t.Fatalf("listing after a sync, as text: %s", out)
	}
	if n := fake.requests.Load() - before; n != 0 {
		t.Fatalf("the local listing sent %d requests", n)
	}
	// The sync learned which notes are the user's own.
	if shared, own := l.Meetings[0], l.Meetings[1]; own.RecordedByMe == nil || !*own.RecordedByMe || shared.RecordedByMe == nil || *shared.RecordedByMe {
		t.Errorf("recorded_by_me after a sync: own %v, shared %v", own.RecordedByMe, shared.RecordedByMe)
	}

	// The sync stored the folders and the workspaces' names, so those
	// filters are answered locally as well.
	for _, args := range [][]string{{"--folder", "Team"}, {"--folder", "f1", "--cached"}, {"--workspace", "Acme"}, {"--workspace", "acme", "--folder", "f1"}} {
		if l := list(t, args...); l.Source != "local" || l.titles() != "Shared Standup, Q4 Planning" {
			t.Errorf("meetings %v: %+v", args, l)
		}
	}
	if code, _, stderr := run(t, "meetings", "--folder", "nope"); code != exitNotFound || !strings.Contains(stderr, "No folder matches") {
		t.Errorf("unknown folder: exit %d, %s", code, stderr)
	}
	if n := fake.requests.Load() - before; n != 0 {
		t.Fatalf("the local listing sent %d requests", n)
	}

	// --live reads Granola.
	if l := list(t, "--live"); l.Source != "live" || l.LastSync != nil || l.titles() != "Shared Standup, Q4 Planning" {
		t.Errorf("meetings --live: %+v", l)
	}
	if fake.requests.Load() == before {
		t.Error("meetings --live sent no request")
	}
	if code, _, stderr := run(t, "meetings", "--live", "--cached"); code != exitUsage || !strings.Contains(stderr, "not both") {
		t.Fatalf("--live --cached: exit %d, %s", code, stderr)
	}
}

func TestLocalCopyWithoutAnIndexAsksGranolaForFoldersAndWorkspaces(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync", "--no-transcripts")
	// A local copy written by a version that stored no folders or workspaces.
	indexes, err := filepath.Glob(filepath.Join(os.Getenv("GRANOLA_HOME"), "cache", "accounts", "*", "index.json"))
	if err != nil || len(indexes) != 1 {
		t.Fatal("expected one stored index", indexes, err)
	}
	if err := os.Remove(indexes[0]); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--folder", "Team"}, {"--workspace", "Acme"}} {
		before := fake.requests.Load()
		if l := list(t, args...); l.Source != "live" || l.titles() != "Shared Standup, Q4 Planning" {
			t.Errorf("meetings %v: %+v", args, l)
		}
		if fake.requests.Load() == before {
			t.Errorf("meetings %v sent no request", args)
		}
	}
	// Offline it can only say what it lacks, or go by the IDs it has.
	if code, _, stderr := run(t, "meetings", "--cached", "--folder", "Team"); code != exitUsage || !strings.Contains(stderr, "granola sync") {
		t.Errorf("--cached --folder without an index: exit %d, %s", code, stderr)
	}
	if code, _, stderr := run(t, "meetings", "--cached", "--workspace", "Acme"); code != exitUsage || !strings.Contains(stderr, "by ID only") {
		t.Errorf("--cached --workspace by name without an index: exit %d, %s", code, stderr)
	}
	if out := mustRun(t, "meetings", "--cached", "--workspace", "w1"); !strings.Contains(out, "Q4 Planning") {
		t.Errorf("--cached --workspace by ID without an index: %s", out)
	}
	if l := list(t); l.Source != "local" {
		t.Errorf("an unfiltered listing still reads the local copy: %+v", l)
	}
}

func TestTranscriptNamesWhoRecordedASharedMeeting(t *testing.T) {
	setup(t)
	mustRun(t, "sync")
	// The user's own note: the microphone is theirs.
	for _, args := range [][]string{{"transcript", ownID}, {"transcript", ownID, "--cached"}, {"meeting", ownID, "--transcript"}} {
		if out := mustRun(t, args...); !strings.Contains(out, "Me: Let's talk about pricing.") {
			t.Errorf("granola %s: %s", strings.Join(args, " "), out)
		}
	}

	// A teammate's note: the microphone is the teammate's, so "Me" would
	// put the user's name on the other side's words.
	const teammateID = "44444444-eeee-4eee-8eee-000000000004"
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := seed(st, api.Meeting{
		ID: teammateID, Title: "Demo", Date: "2026-11-26T09:00:00Z", OwnerID: "u-2",
		Creator:          &api.Person{Name: "Maria Lopez", Email: "maria@example.com"},
		Transcript:       []api.Utterance{{Source: "microphone", Text: "Thanks for joining."}, {Source: "system", Text: "Happy to be here."}},
		TranscriptSynced: true,
	}); err != nil {
		t.Fatal(err)
	}
	const want = "Maria Lopez: Thanks for joining.\n\nThem: Happy to be here.\n"
	if out := mustRun(t, "transcript", teammateID, "--cached"); out != want {
		t.Fatalf("teammate's transcript: %q", out)
	}
	out := mustRun(t, "meeting", teammateID, "--cached", "--transcript")
	if !strings.Contains(out, "Recorded by: Maria Lopez <maria@example.com>") || !strings.Contains(out, "Maria Lopez: Thanks for joining.") || strings.Contains(out, "Me:") {
		t.Fatalf("teammate's meeting: %s", out)
	}
	var data struct {
		Speakers map[string]string `json:"speakers"`
	}
	if err := json.Unmarshal([]byte(mustRun(t, "--agent", "transcript", teammateID, "--cached")), &data); err != nil {
		t.Fatal(err)
	}
	if data.Speakers["microphone"] != "Maria Lopez" || data.Speakers["system"] != "Them" {
		t.Fatalf("speakers: %v", data.Speakers)
	}
	var m struct {
		RecordedByMe *bool `json:"recorded_by_me"`
	}
	if err := json.Unmarshal([]byte(mustRun(t, "--agent", "meeting", teammateID, "--cached")), &m); err != nil || m.RecordedByMe == nil || *m.RecordedByMe {
		t.Fatalf("recorded_by_me for a teammate's meeting: %v, %v", m.RecordedByMe, err)
	}
}

func TestDedupeKeepsOneNotePerCalendarEvent(t *testing.T) {
	setup(t)
	mustRun(t, "sync", "--no-transcripts")
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	note := func(id, title, owner, created, event string) api.Meeting {
		return api.Meeting{ID: id, Title: title, Date: "2026-12-01T09:00:00Z", CreatedAt: created, OwnerID: owner, CalendarEventID: event}
	}
	for _, m := range []api.Meeting{
		// Recorded by a teammate first and by the user second: the user's is kept.
		note("a1", "Demo (theirs)", "u-2", "2026-12-01T09:00:00Z", "demo"),
		note("a2", "Demo (mine)", "u-1", "2026-12-01T09:01:00Z", "demo"),
		// Recorded by two teammates: the first one is kept.
		note("b1", "Review (second)", "u-3", "2026-12-01T09:05:00Z", "review"),
		note("b2", "Review (first)", "u-2", "2026-12-01T09:00:30.500Z", "review"),
		// Not on a calendar: never merged with another.
		note("c1", "Ad hoc", "u-2", "2026-12-01T09:00:00Z", ""),
		note("c2", "Ad hoc", "u-2", "2026-12-01T09:00:00Z", ""),
	} {
		if err := seed(st, m); err != nil {
			t.Fatal(err)
		}
	}
	all := list(t, "--date", "2026-12-01")
	if len(all.Meetings) != 6 || all.HiddenDuplicates != nil {
		t.Fatalf("without --dedupe: %+v", all)
	}
	l := list(t, "--date", "2026-12-01", "--dedupe")
	others := map[string]string{}
	for _, m := range l.Meetings {
		others[m.ID] = strings.Join(m.OtherRecordings, ",")
	}
	want := map[string]string{"a2": "a1", "b2": "b1", "c1": "", "c2": ""}
	if fmt.Sprint(others) != fmt.Sprint(want) || l.HiddenDuplicates == nil || *l.HiddenDuplicates != 2 {
		t.Fatalf("with --dedupe: kept %v, hidden %v; want %v", others, l.HiddenDuplicates, want)
	}
	if out := mustRun(t, "meetings", "--date", "2026-12-01", "--dedupe"); !strings.Contains(out, "Left out 2 other recordings of the same events.") || strings.Contains(out, "theirs") {
		t.Fatalf("with --dedupe, as text: %s", out)
	}
}

func TestMCPIDsAreRefusedWithAnExplanation(t *testing.T) {
	fake := setup(t)
	for _, args := range [][]string{{"meeting", "not_rrdrh0cn8i2t0a"}, {"meeting", "not_rrdrh0cn8i2t0a", "--cached"}, {"transcript", "evt_310bnouffpr36b"}} {
		code, _, stderr := run(t, args...)
		if code != exitUsage || !strings.Contains(stderr, "UNSUPPORTED_ID") || !strings.Contains(stderr, "MCP") || !strings.Contains(stderr, "granola meetings --search") {
			t.Errorf("granola %s: exit %d, %s", strings.Join(args, " "), code, stderr)
		}
	}
	if n := fake.requests.Load(); n != 0 {
		t.Fatalf("an MCP ID sent %d requests", n)
	}
}

func TestLicensesPrintsTheNoticesTheBinaryMustCarry(t *testing.T) {
	// A release is a bare executable, so the notices travel inside it. No
	// session is needed to read them.
	t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
	out := mustRun(t, "licenses")
	for _, want := range []string{"MIT License", "Permission is hereby granted", "golang.org/x/sys", "Copyright 2009 The Go Authors", "Redistribution and use in source and binary forms"} {
		if !strings.Contains(out, want) {
			t.Errorf("licenses output is missing %q", want)
		}
	}
	var data map[string]string
	if err := json.Unmarshal([]byte(mustRun(t, "--agent", "licenses")), &data); err != nil || data["license"] == "" || data["third_party_notices"] == "" {
		t.Fatalf("licenses as JSON: %v, %v", data, err)
	}
}
