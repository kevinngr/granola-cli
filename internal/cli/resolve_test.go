package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kevinngr/granola-cli/internal/api"
	"github.com/kevinngr/granola-cli/internal/auth"
	"github.com/kevinngr/granola-cli/internal/config"
	"github.com/kevinngr/granola-cli/internal/store"
)

func TestResolveIDRejectsDifferentSignIns(t *testing.T) {
	fake := setup(t)
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SaveCredentials(config.Credentials{AccessToken: "fresh", Account: "user-1", Generation: "next"}); err != nil {
		t.Fatal(err)
	}
	client, err := api.New()
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{ownID, ownID[:8]} {
		if id, err := resolveLiveID(t.Context(), client, st, arg); !errors.Is(err, auth.ErrSessionReplaced) || id != "" {
			t.Errorf("lookup across sign-ins: id %q, error %v", id, err)
		}
	}
	if fake.requests.Load() != 0 {
		t.Error("lookup contacted the service across sign-ins")
	}
}

func TestOnlinePrefixLookupWithUnreadableMeetingIndex(t *testing.T) {
	setup(t)
	mustRun(t, "sync", "--no-transcripts")
	matches, err := filepath.Glob(filepath.Join(os.Getenv("GRANOLA_HOME"), "cache", "accounts", "*", "meetings"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("meeting directories %v, error %v", matches, err)
	}
	dir := matches[0]
	if err := os.Rename(dir, dir+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := run(t, "meetings", "--cached"); code != exitError {
		t.Errorf("unreadable cached listing: exit %d", code)
	}
	if out := mustRun(t, "meeting", ownID[:8]); !strings.Contains(out, "Q4 Planning") {
		t.Errorf("live lookup: %s", out)
	}
}

func TestSharedMeetingPrefixResolvesBeforeSync(t *testing.T) {
	setup(t)
	// The shared meeting is only reachable through its folder.
	if out := mustRun(t, "meeting", "22222222"); !strings.Contains(out, "# Shared Standup") {
		t.Fatalf("shared meeting by prefix: %s", out)
	}
	if out := mustRun(t, "--agent", "transcript", "22222222"); !strings.Contains(out, sharedID) {
		t.Fatalf("shared transcript by prefix: %s", out)
	}
}

func TestPrefixAmbiguousAcrossPages(t *testing.T) {
	fake := setup(t)
	fake.twoPages.Store(true)
	code, stdout, _ := run(t, "--json", "meeting", "11111111")
	if code != exitUsage || !strings.Contains(stdout, "AMBIGUOUS_ID") {
		t.Fatalf("exit %d, stdout %s", code, stdout)
	}
	if out := mustRun(t, "meeting", "11111111-a"); !strings.Contains(out, "# Q4 Planning") {
		t.Fatalf("longer prefix: %s", out)
	}
}

func TestPrefixLookupThatCouldNotBeCompletedIsRefused(t *testing.T) {
	fake := setup(t)

	// Folders unavailable: a shared meeting could share the prefix.
	fake.failFolders.Store(true)
	code, stdout, _ := run(t, "--json", "meeting", "11111111")
	if code != exitError || !strings.Contains(stdout, "LOOKUP_INCOMPLETE") {
		t.Fatalf("folder failure: exit %d, stdout %s", code, stdout)
	}
	if code, stdout, _ := run(t, "--json", "transcript", "11111111"); code != exitError || !strings.Contains(stdout, "LOOKUP_INCOMPLETE") {
		t.Fatalf("folder failure on transcript: exit %d, stdout %s", code, stdout)
	}
	// The full ID needs no lookup and still works.
	if out := mustRun(t, "meeting", ownID); !strings.Contains(out, "# Q4 Planning") {
		t.Fatalf("full ID with folders down: %s", out)
	}
	fake.failFolders.Store(false)

	// Listing cut off at its cap: the clashing meeting on page two is never
	// seen, so the single match on page one must not be accepted.
	fake.twoPages.Store(true)
	capPages(t, 1)
	code, stdout, _ = run(t, "--json", "meeting", "11111111")
	if code != exitError || !strings.Contains(stdout, "LOOKUP_INCOMPLETE") {
		t.Fatalf("capped listing: exit %d, stdout %s", code, stdout)
	}
}

func TestCachedPrefixIsCheckedLiveAfterAPartialSync(t *testing.T) {
	fake := setup(t)
	fake.twoPages.Store(true)
	// Only the November meeting is stored; its September namesake is not.
	mustRun(t, "sync", "--no-transcripts", "--since", "2026-11-01")
	for _, command := range []string{"meeting", "transcript"} {
		code, stdout, _ := run(t, "--json", command, "11111111")
		if code != exitUsage || !strings.Contains(stdout, "AMBIGUOUS_ID") {
			t.Errorf("%s after a partial sync: exit %d, stdout %s", command, code, stdout)
		}
	}
	// Offline commands can only know the local copy.
	if out := mustRun(t, "meeting", "11111111", "--cached"); !strings.Contains(out, "# Q4 Planning") {
		t.Errorf("--cached after a partial sync: %s", out)
	}
}

func TestPrefixTrustInTheLocalCopy(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync", "--no-transcripts")

	// After a full sync an 8-character prefix needs no lookup, and a
	// lookup always starts by listing the account.
	before := fake.listRequests.Load()
	mustRun(t, "meeting", "11111111")
	if got := fake.listRequests.Load() - before; got != 0 {
		t.Errorf("meeting by 8-character prefix listed the account %d times, want 0", got)
	}
}

// A short prefix that is unique in the local copy can still be shared by a
// meeting created since the sync, so it is checked against the live account.
func TestShortPrefixIsCheckedLiveEvenAfterAFullSync(t *testing.T) {
	fake := setup(t)
	mustRun(t, "sync", "--no-transcripts")
	fake.twoPages.Store(true)
	code, stdout, _ := run(t, "--json", "meeting", "1111111")
	if code != exitUsage || !strings.Contains(stdout, "AMBIGUOUS_ID") {
		t.Fatalf("7-character prefix: exit %d, stdout %s", code, stdout)
	}
}

func TestDeletedDocumentsDoNotMakeAPrefixAmbiguous(t *testing.T) {
	setup(t)
	// The fake lists a deleted document with ownID's 8-character prefix.
	for _, prefix := range []string{"1", "1111", "11111111"} {
		if out := mustRun(t, "meeting", prefix); !strings.Contains(out, "# Q4 Planning") {
			t.Errorf("prefix %q: %s", prefix, out)
		}
	}
	// A prefix that only a deleted document has matches nothing.
	if code, _, _ := run(t, "meeting", "11111111-c"); code != exitNotFound {
		t.Errorf("prefix of a deleted document: exit %d, want not found", code)
	}
}

func TestStaleCachedAmbiguityIsRecheckedLive(t *testing.T) {
	fake := setup(t)
	fake.twoPages.Store(true)
	mustRun(t, "sync", "--no-transcripts") // stores two meetings sharing 11111111
	fake.twoPages.Store(false)             // one of them is since gone

	if out := mustRun(t, "meeting", "11111111"); !strings.Contains(out, "# Q4 Planning") {
		t.Errorf("online lookup: %s", out)
	}
	if out := mustRun(t, "--agent", "transcript", "11111111"); !strings.Contains(out, ownID) {
		t.Errorf("online transcript lookup: %s", out)
	}
	// Offline, the local copy is all there is, and it holds both.
	if code, stdout, _ := run(t, "--json", "meeting", "11111111", "--cached"); code != exitUsage || !strings.Contains(stdout, "AMBIGUOUS_ID") {
		t.Errorf("offline lookup: exit %d, stdout %s", code, stdout)
	}
}
