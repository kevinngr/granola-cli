package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kevinngr/granola-cli/internal/api"
	"github.com/kevinngr/granola-cli/internal/auth"
	"github.com/kevinngr/granola-cli/internal/config"
	"github.com/kevinngr/granola-cli/internal/store"
)

func TestSyncReleasesLocksBeforeOutputAndReportsPruneFailure(t *testing.T) {
	setup(t)
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	// Try both locks inside Write, while the command is still printing.
	var out bytes.Buffer
	writer := writerFunc(func(p []byte) (int, error) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		for _, acquire := range []func(context.Context) (func(), error){auth.LockSession, st.LockSync} {
			release, err := acquire(ctx)
			if err != nil {
				t.Errorf("lock held during output: %v", err)
			} else {
				release()
			}
		}
		return out.Write(p)
	})
	args := []string{"--json", "sync", "--no-transcripts"}
	if code := Run(args, nil, writer, io.Discard); code != exitOK {
		t.Fatalf("initial sync: exit %d, %s", code, out.String())
	}
	// A read command checks the session and then prints outside the lock.
	if code := Run([]string{"--json", "workspaces"}, nil, writer, io.Discard); code != exitOK {
		t.Fatalf("workspaces: exit %d, %s", code, out.String())
	}
	state := st.State()
	// A nonempty directory in place of a stale meeting cannot be unlinked,
	// including on systems where tests can bypass file permissions.
	files, err := filepath.Glob(filepath.Join(os.Getenv("GRANOLA_HOME"), "cache", "accounts", "*", "meetings", ownID+".json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("cached meeting paths %v, error %v", files, err)
	}
	stuck := filepath.Join(filepath.Dir(files[0]), "stuck.json")
	if err := os.Mkdir(stuck, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stuck, "child"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := Run(args, nil, writer, io.Discard); code != exitError || !strings.Contains(out.String(), "stuck.json") {
		t.Fatalf("failed prune: exit %d, %s", code, out.String())
	}
	if st.State() != state {
		t.Error("failed prune advanced the sync state")
	}
}

func TestSyncThenSearchOffline(t *testing.T) {
	fake := setup(t)
	out := mustRun(t, "sync")
	if !strings.Contains(out, "Synced 2 meetings, fetched 2 transcripts") {
		t.Fatalf("sync output: %s", out)
	}

	// A second sync reuses the stored transcripts.
	out = mustRun(t, "sync")
	if !strings.Contains(out, "fetched 0 transcripts") {
		t.Fatalf("second sync output: %s", out)
	}

	before := fake.requests.Load()
	var result struct {
		Total   int `json:"total"`
		Results []struct {
			ID   string `json:"id"`
			Hits []struct {
				Field string `json:"field"`
				Text  string `json:"text"`
			} `json:"hits"`
		} `json:"results"`
	}
	// Terms spoken in neighbouring utterances match as one passage.
	if err := json.Unmarshal([]byte(mustRun(t, "--agent", "search", "pricing", "discount")), &result); err != nil {
		t.Fatal(err)
	}
	if result.Total != 1 || result.Results[0].ID != ownID || result.Results[0].Hits[0].Field != "transcript" {
		t.Fatalf("transcript search = %+v", result)
	}
	if out := mustRun(t, "search", "january", "--in", "notes"); !strings.Contains(out, "2 of 2 meetings match") || !strings.Contains(out, "[summary]") {
		t.Fatalf("notes search output: %s", out)
	}
	if out := mustRun(t, "search", "pricing", "--in", "notes"); !strings.Contains(out, "0 of 2") {
		t.Fatalf("scoped search output: %s", out)
	}
	if out := mustRun(t, "meeting", "22222222", "--cached"); !strings.Contains(out, "# Shared Standup") {
		t.Fatalf("cached meeting output: %s", out)
	}
	if out := mustRun(t, "transcript", "11111111", "--cached"); !strings.Contains(out, "enterprise tier") {
		t.Fatalf("cached transcript output: %s", out)
	}
	if out := mustRun(t, "meetings", "--cached"); !strings.Contains(out, "Shared Standup") {
		t.Fatalf("cached list output: %s", out)
	}
	if after := fake.requests.Load(); after != before {
		t.Fatalf("search and --cached made %d network requests, want 0", after-before)
	}
}

func TestSearchBeforeSync(t *testing.T) {
	setup(t)
	code, _, stderr := run(t, "search", "pricing")
	if code != exitError || !strings.Contains(stderr, "granola sync") {
		t.Fatalf("exit %d, stderr %s", code, stderr)
	}
}

func TestSyncHonorsTombstonesWithIncompleteDiscovery(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync", "--no-transcripts")
	fake.listBody.Store(fmt.Sprintf(`{"docs":[{"id":%q,"deleted_at":"2026-12-01T00:00:00Z"}]}`, ownID))
	fake.failFolders.Store(true)
	if out := mustRun(t, "sync", "--no-transcripts"); !strings.Contains(out, "removed 1 deleted") {
		t.Fatal(out)
	}
	if code, _, _ := run(t, "meeting", ownID, "--cached"); code != exitNotFound {
		t.Fatal("explicit deletion survived")
	}
	mustRun(t, "meeting", sharedID, "--cached")
}

func TestSyncChecksMissingIDAfterMultiplePages(t *testing.T) {
	fake := setup(t)
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	// The batch endpoint knows this meeting, but no offset page contains it.
	const skipped = "b0000000-eeee-4eee-8eee-000000000000"
	if err := seed(st, api.Meeting{ID: skipped, Title: "Previously cached"}); err != nil {
		t.Fatal(err)
	}
	fake.twoPages.Store(true)
	mustRun(t, "sync", "--no-transcripts")
	if out := mustRun(t, "meeting", skipped, "--cached"); !strings.Contains(out, "Big folder meeting") {
		t.Fatalf("skipped meeting was not verified and refreshed: %s", out)
	}
	fake.foldersBody.Store(`{"lists":[]}`)
	fake.batchBody.Store(`{}`)
	if out := mustRun(t, "sync", "--no-transcripts"); !strings.Contains(out, "Could not verify missing meetings") {
		t.Fatal(out)
	}
	mustRun(t, "meeting", skipped, "--cached")
	fake.batchBody.Store(`{"docs":[]}`)
	mustRun(t, "sync", "--no-transcripts")
	if code, _, _ := run(t, "meeting", skipped, "--cached"); code != exitNotFound {
		t.Fatal("confirmed missing meeting survived sync")
	}
}

func TestIncrementalSyncLeavesUnchangedFilesAlone(t *testing.T) {
	setup(t)
	mustRun(t, "sync")
	files, err := filepath.Glob(filepath.Join(os.Getenv("GRANOLA_HOME"), "cache", "accounts", "*", "meetings", "*.json"))
	if err != nil || len(files) != 2 {
		t.Fatal(files, err)
	}
	stamp := time.Unix(1600000000, 0)
	for _, f := range files {
		if err := os.Chtimes(f, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	mustRun(t, "sync")
	mustRun(t, "sync", "--no-transcripts")
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(stamp) {
			t.Errorf("unchanged meeting rewritten: %s", f)
		}
	}
}

func TestSyncStopsOnExpiredSessionDuringTranscripts(t *testing.T) {
	fake := setup(t)
	fake.revokeOnTranscript.Store(true)
	code, stdout, _ := run(t, "--json", "sync")
	if code != exitAuth || !strings.Contains(stdout, "AUTH_REQUIRED") {
		t.Fatalf("exit %d, stdout %s", code, stdout)
	}
}

func TestSyncStopsOnTranscriptRateLimit(t *testing.T) {
	fake := setup(t)
	fake.transcriptRetryAfter.Store("60")
	code, out, _ := run(t, "--agent", "sync")
	if code != exitError || !strings.Contains(out, "RATE_LIMITED") {
		t.Fatalf("sync exit %d: %s", code, out)
	}
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	if !st.State().LastSync.IsZero() {
		t.Fatal("rate-limited sync advanced the cache state")
	}
}

func TestSyncPrunesOnlyAfterReadingTheWholeAccount(t *testing.T) {
	fake := setup(t)
	fake.twoPages.Store(true)
	mustRun(t, "sync", "--no-transcripts") // 101 meetings plus the shared one

	// With the listing cut off at its cap, a meeting that was not listed is
	// not known to be deleted: nothing may be removed.
	uncapped := maxPages
	capPages(t, 1)
	out := mustRun(t, "sync", "--no-transcripts")
	if !strings.Contains(out, "removed 0 deleted") || !strings.Contains(out, "Stopped listing at 100 meetings") {
		t.Fatalf("capped sync output: %s", out)
	}
	if out := mustRun(t, "meeting", clashingID, "--cached"); !strings.Contains(out, "# Clash") {
		t.Fatalf("the meeting beyond the cap was pruned: %s", out)
	}

	// Once the whole account is read again, deleted meetings are removed.
	maxPages = uncapped
	fake.twoPages.Store(false)
	out = mustRun(t, "sync", "--no-transcripts")
	if !strings.Contains(out, "Synced 2 meetings") || !strings.Contains(out, "removed 100 deleted") {
		t.Fatalf("full sync output: %s", out)
	}
}

func TestSignInDuringSyncNeverMixesAccounts(t *testing.T) {
	fake := setup(t)
	// While account user-1 is syncing, someone signs in as user-2. The
	// token user-1 holds is then rejected, which sends the client to the
	// stored session: now user-2's.
	fake.onTranscript.Store(func() {
		_ = config.SaveCredentials(config.Credentials{AccessToken: "fresh", RefreshToken: "refresh-b", Account: "user-2", Generation: "gen-2"})
	})
	fake.revokeOnTranscript.Store(true)
	code, stdout, _ := run(t, "--json", "sync")
	if code != exitAuth || !strings.Contains(stdout, "SESSION_REPLACED") {
		t.Fatalf("sync during a sign-in: exit %d, stdout %s", code, stdout)
	}
	fake.onTranscript.Store(func() {})
	fake.revokeOnTranscript.Store(false)

	// Neither account's local copy received anything from that run.
	for _, account := range []string{"user-1", "user-2"} {
		if err := config.SaveCredentials(config.Credentials{AccessToken: "fresh", RefreshToken: "r", Account: account, Generation: "gen-" + account}); err != nil {
			t.Fatal(err)
		}
		if out := mustRun(t, "meetings", "--cached"); !strings.Contains(out, "No meetings found") {
			t.Errorf("%s has meetings from the interrupted sync: %s", account, out)
		}
	}
}

func TestSignOutDuringSyncLeavesNoLocalCopy(t *testing.T) {
	fake := setup(t)
	// Sign out while transcripts are downloading. The access token the sync
	// holds keeps working, so only its session checks can stop it: the one
	// before each staged write, and the one before the commit.
	fake.onTranscript.Store(firstCallOnly(func() {
		if code, out := quiet("auth", "logout"); code != exitOK {
			t.Errorf("sign-out during sync: exit %d: %s", code, out)
		}
	}))
	code, stdout, _ := run(t, "--json", "sync")
	if code != exitAuth || !strings.Contains(stdout, "SESSION_REPLACED") {
		t.Fatalf("sync across a sign-out: exit %d, stdout %s", code, stdout)
	}
	// Signing back in as the same account finds nothing written back.
	if err := config.SaveCredentials(config.Credentials{AccessToken: "fresh", RefreshToken: "r", Account: "user-1", Generation: "gen-9"}); err != nil {
		t.Fatal(err)
	}
	if out := mustRun(t, "meetings", "--cached"); !strings.Contains(out, "No meetings found") {
		t.Fatalf("the sync wrote the local copy back after sign-out: %s", out)
	}
}

func TestSyncNeverFillsAnotherSignInsFallbackCopy(t *testing.T) {
	fake := setup(t)
	// Both sessions have an unknown account, so each has a fallback copy.
	if err := config.SaveCredentials(config.Credentials{AccessToken: "stale", RefreshToken: "refresh-1", Generation: "gen-1"}); err != nil {
		t.Fatal(err)
	}
	a := &app{in: strings.NewReader(""), out: io.Discard, err: io.Discard}
	fake.onTranscript.Store(firstCallOnly(func() {
		// The fake does not know this token, so the account stays unknown.
		if err := a.finishLogin(context.Background(), config.Credentials{AccessToken: "opaque-b", RefreshToken: "rb"}); err != nil {
			t.Errorf("sign-in during sync: %v", err)
		}
	}))
	code, stdout, _ := run(t, "--json", "sync")
	if code != exitAuth || !strings.Contains(stdout, "SESSION_REPLACED") {
		t.Fatalf("sync across a sign-in: exit %d, stdout %s", code, stdout)
	}
	if creds, _, _ := config.LoadCredentials(); creds.Account != "" || creds.AccessToken != "opaque-b" {
		t.Fatalf("stored session = %+v, want the new unknown-account sign-in", creds)
	}
	// Sign-in removed the copy the sync was filling, and the sync must not
	// have written it back.
	left, err := filepath.Glob(filepath.Join(os.Getenv("GRANOLA_HOME"), "cache", "accounts", "*", "meetings", "*.json"))
	if err != nil || len(left) != 0 {
		t.Fatalf("meetings left in a fallback copy after the sign-in: %v, %v", left, err)
	}
}

func TestNewSignInDuringAnUnchangedSyncIsCaughtBeforeCommit(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync")
	// A full refetch finds every transcript unchanged, so nothing is staged
	// and no per-write check runs. Only the check before the commit can
	// notice that the sign-in changed.
	fake.onTranscript.Store(firstCallOnly(func() {
		if err := config.SaveCredentials(config.Credentials{AccessToken: "fresh", RefreshToken: "r", Account: "user-1", Generation: "gen-2"}); err != nil {
			t.Errorf("sign-in during sync: %v", err)
		}
	}))
	code, stdout, _ := run(t, "--json", "sync", "--full")
	if code != exitAuth || !strings.Contains(stdout, "SESSION_REPLACED") {
		t.Fatalf("unchanged sync across a sign-in: exit %d, stdout %s", code, stdout)
	}
}

func TestOnlyOneSyncPerAccountAtATime(t *testing.T) {
	fake := setup(t)
	inner := make(chan string, 1)
	fake.onTranscript.Store(firstCallOnly(func() {
		code, out := quiet("--json", "sync")
		inner <- fmt.Sprintf("%d %s", code, out)
	}))
	out := mustRun(t, "sync")
	if !strings.Contains(out, "Synced 2 meetings, fetched 2 transcripts") {
		t.Fatalf("outer sync: %s", out)
	}
	if got := <-inner; !strings.HasPrefix(got, "1 ") || !strings.Contains(got, "SYNC_RUNNING") {
		t.Fatalf("overlapping sync: %s", got)
	}
	// The lock is released: the next sync runs.
	fake.onTranscript.Store(func() {})
	if out := mustRun(t, "sync"); !strings.Contains(out, "Synced 2 meetings") {
		t.Fatalf("sync after the first finished: %s", out)
	}
}

func TestCachedListingReportsAPartialSync(t *testing.T) {
	fake := setup(t)
	fake.twoPages.Store(true)
	read := func() (complete bool, warnings int) {
		t.Helper()
		var data struct {
			Complete bool     `json:"complete"`
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal([]byte(mustRun(t, "--agent", "meetings", "--cached", "--until", "2026-09-30")), &data); err != nil {
			t.Fatal(err)
		}
		return data.Complete, len(data.Warnings)
	}
	// A sync that stopped at the cap leaves a local copy that cannot answer
	// for the whole account, and listings from it must say so.
	uncapped := maxPages
	capPages(t, 1)
	mustRun(t, "sync", "--no-transcripts")
	if complete, warnings := read(); complete || warnings != 1 {
		t.Errorf("after a capped sync: complete=%v warnings=%d", complete, warnings)
	}
	if out := mustRun(t, "meetings", "--cached"); !strings.Contains(out, "Warning: The local copy may be missing meetings") {
		t.Errorf("after a capped sync, text output: %s", out)
	}
	maxPages = uncapped
	mustRun(t, "sync", "--no-transcripts")
	if complete, warnings := read(); !complete || warnings != 0 {
		t.Errorf("after a whole sync: complete=%v warnings=%d", complete, warnings)
	}
	mustRun(t, "sync", "--no-transcripts", "--since", "2026-11-23")
	if complete, warnings := read(); complete || warnings == 0 {
		t.Errorf("after a date-filtered sync following a whole sync: complete=%v warnings=%d", complete, warnings)
	}
}
