package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/kevinngr/granola-cli/internal/api"
	"github.com/kevinngr/granola-cli/internal/auth"
	"github.com/kevinngr/granola-cli/internal/store"
)

// lockSignIn takes the session lock and confirms that the sign-in a command
// runs under is still the stored one. Every write to the local copy happens
// under it. Otherwise a sign-out during a sync would have its deleted copy
// written back, and a new sign-in would find the previous user's meetings in
// a copy it had just been handed empty.
func lockSignIn(ctx context.Context, generation string) (release func(), err error) {
	release, err = auth.LockSession(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkSession(generation); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

const transcriptWorkers = 4

type syncResult struct {
	Meetings int      `json:"meetings"`
	Fetched  int      `json:"transcripts_fetched"`
	Failed   int      `json:"transcripts_failed"`
	Removed  int      `json:"removed"`
	Warnings []string `json:"warnings"`
}

// syncScope is what one sync covers, as it was asked for.
type syncScope struct {
	// since is the --since value as typed, so an age such as 3m is counted
	// from the day of each sync that repeats it. Empty is the whole account.
	since         string
	noTranscripts bool
	// full downloads every transcript again.
	full bool
}

func (s syncScope) dates() (dateRange, error) {
	if s.since == "" {
		return dateRange{}, nil
	}
	return parseRange(map[string]string{"since": s.since})
}

func (a *app) sync(ctx context.Context, args []string) int {
	flags, pos, err := parseFlags(args, map[string]bool{"since": true, "no-transcripts": false, "full": false})
	if err != nil {
		return a.usageErr(err)
	}
	if len(pos) > 0 {
		return a.usageErr(fmt.Errorf("unexpected argument %q", pos[0]))
	}
	if _, err := parseRange(flags); err != nil {
		return a.usageErr(err)
	}
	scope := syncScope{since: flags["since"], noTranscripts: flags["no-transcripts"] != "", full: flags["full"] != ""}
	client, err := api.New()
	if err != nil {
		return a.failErr(err)
	}
	st, err := store.Open()
	if err != nil {
		return a.failErr(err)
	}
	progress := func(format string, v ...any) {
		if !a.json {
			fmt.Fprintf(a.err, format+"\n", v...)
		}
	}
	result, err := syncAccount(ctx, client, st, func() (syncScope, error) { return scope, nil }, progress)
	if errors.Is(err, store.ErrSyncRunning) {
		return a.fail("SYNC_RUNNING", "Another granola sync is already running for this account.", "Wait for it to finish, then run the command again.", exitError)
	}
	if err != nil {
		return a.failErr(err)
	}
	text := fmt.Sprintf("Synced %d meetings, fetched %d transcripts, removed %d deleted.", result.Meetings, result.Fetched, result.Removed)
	for _, w := range result.Warnings {
		text += "\nWarning: " + w
	}
	return a.ok(result, text)
}

// syncAccount asks for the scope once it holds the sync lock, so a scope that
// comes from the stored state is the one the last finished sync left there.
func syncAccount(ctx context.Context, client *api.Client, st *store.Store, lockedScope func() (syncScope, error), progress func(string, ...any)) (*syncResult, error) {
	if err := checkStoreSession(client, st); err != nil {
		return nil, err
	}
	releaseSync, err := st.LockSync(ctx)
	if err != nil {
		return nil, err
	}
	defer releaseSync()
	scope, err := lockedScope()
	if err != nil {
		return nil, err
	}
	dates, err := scope.dates()
	if err != nil {
		return nil, err
	}

	// The account's own meetings, with notes and summaries.
	pendingFolders := foldersAsync(ctx, client)
	pendingWorkspaces := workspacesAsync(ctx, client)
	listed, complete, err := listAll(ctx, client, true, func(n int) { progress("Listed %d meetings", n) })
	folders, workspaces := <-pendingFolders, <-pendingWorkspaces
	if err != nil {
		return nil, err
	}
	// The workspaces only give --workspace their names. Without them the
	// sync is still whole, and the names stored earlier stay.
	if workspaces.err != nil && endsCommand(ctx, workspaces.err) {
		return nil, workspaces.err
	}
	var docs []api.Document
	seen := map[string]bool{}
	deleted := map[string]bool{}
	for _, d := range listed {
		if d.DeletedAt != nil {
			deleted[d.ID] = true
		}
		if !seen[d.ID] {
			seen[d.ID] = true
			docs = append(docs, d)
		}
	}
	progress("Listed %d meetings", len(docs))
	warnings := []string{}
	if !complete {
		warnings = append(warnings, fmt.Sprintf("Stopped listing at %d meetings, the CLI's limit. Older meetings were not synced.", len(docs)))
	}

	shared, warning, err := sharedDocuments(ctx, client, folders, seen, true, progress)
	if err != nil {
		return nil, err
	}
	if warning != "" {
		complete = false
		warnings = append(warnings, warning)
	}
	docs = append(docs, shared...)

	cachedIDs, err := st.IDs()
	if err != nil {
		return nil, err
	}
	if complete && len(listed) >= api.PageSize {
		recovered, warning, err := recoverMissing(ctx, client, cachedIDs, seen)
		if err != nil {
			return nil, err
		}
		if warning != "" {
			complete = false
			warnings = append(warnings, warning)
		}
		docs = append(docs, recovered...)
	}

	live := make(map[string]bool)
	var meetings []api.Meeting
	for _, d := range docs {
		if d.DeletedAt != nil {
			deleted[d.ID] = true
		}
	}
	for _, d := range docs {
		if live[d.ID] || deleted[d.ID] {
			continue
		}
		live[d.ID] = true
		if dates.contains(d.Header().Date) {
			meetings = append(meetings, d.Meeting())
		}
	}

	stage, err := beginSyncStage(ctx, st)
	if err != nil {
		return nil, err
	}
	defer stage.Close()
	fetched, failed, stageErr := stageMeetings(ctx, client, st, stage, meetings, scope.full, !scope.noTranscripts, progress)

	releaseSession, err := lockSignIn(ctx, st.Generation())
	if err != nil {
		return nil, err
	}
	defer releaseSession()
	if stageErr != nil {
		return nil, stageErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := stage.Commit(); err != nil {
		return nil, err
	}
	removed := 0
	for _, id := range cachedIDs {
		if deleted[id] || (complete && !live[id]) {
			if err := st.Delete(id); err != nil {
				return nil, err
			}
			removed++
		}
	}
	index := st.Index()
	if folders.err == nil {
		index.Folders, index.HasFolders = folders.folders, true
	}
	if workspaces.err == nil {
		index.Workspaces, index.HasWorkspaces = workspaces.workspaces, true
	}
	if err := st.SaveIndex(index); err != nil {
		return nil, err
	}
	state := st.State()
	state.LastSync = time.Now()
	state.Partial = !complete || !dates.since.IsZero() || !dates.until.IsZero()
	if !state.Partial {
		state.FullSync = state.LastSync
	}
	state.Since, state.NoTranscripts, state.AutoTried = scope.since, scope.noTranscripts, time.Time{}
	state.ScopeSaved = true
	if owner := soleOwner(listed); owner != "" {
		state.Owner = owner
	}
	if err := st.SaveState(state); err != nil {
		return nil, err
	}
	if failed > 0 {
		warnings = append(warnings, fmt.Sprintf("%d transcripts failed to download and will be retried on the next sync.", failed))
	}

	return &syncResult{Meetings: len(meetings), Fetched: fetched, Failed: failed, Removed: removed, Warnings: warnings}, nil
}

// sharedDocuments fetches the meetings other people shared. The listing
// omits them, so their IDs come from the folders, and they are marked seen.
// A failure that does not end the command comes back as a warning: the sync
// goes on, but can no longer tell which cached meetings are gone.
func sharedDocuments(ctx context.Context, client *api.Client, folders folderList, seen map[string]bool, includeSummary bool, progress func(string, ...any)) (docs []api.Document, warning string, err error) {
	if folders.err != nil {
		if endsCommand(ctx, folders.err) {
			return nil, "", folders.err
		}
		return nil, "Could not list folders, so shared meetings were skipped: " + folders.err.Error(), nil
	}
	ids := folderIDs(folders.folders, func(id string) bool { return !seen[id] })
	if len(ids) == 0 {
		return nil, "", nil
	}
	for _, id := range ids {
		seen[id] = true
	}
	docs, err = client.BatchDocuments(ctx, ids, includeSummary)
	if err != nil {
		if endsCommand(ctx, err) {
			return nil, "", err
		}
		return nil, "Could not fetch shared meetings: " + err.Error(), nil
	}
	progress("Fetched %d shared meetings", len(docs))
	return docs, "", nil
}

// recoverMissing looks up by ID the cached meetings that the listing did not
// return. Offsets can shift while several pages are fetched, so absence from
// the listing alone does not show that a meeting was deleted.
func recoverMissing(ctx context.Context, client *api.Client, cachedIDs []string, seen map[string]bool) (docs []api.Document, warning string, err error) {
	var missing []string
	for _, id := range cachedIDs {
		if !seen[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil, "", nil
	}
	docs, err = client.BatchDocuments(ctx, missing, true)
	if err != nil {
		if endsCommand(ctx, err) {
			return nil, "", err
		}
		return nil, "Could not verify missing meetings; skipped pruning by absence: " + err.Error(), nil
	}
	return docs, "", nil
}

func beginSyncStage(ctx context.Context, st *store.Store) (*store.Stage, error) {
	release, err := lockSignIn(ctx, st.Generation())
	if err != nil {
		return nil, err
	}
	defer release()
	return st.BeginStage()
}

// stageMu queues this process's own workers ahead of the session file lock,
// which a waiter retries far less often than a staged write takes.
var stageMu sync.Mutex

// stageMeetings fetches transcripts with a few workers. Each holds at most
// one meeting's old and new transcript.
func stageMeetings(ctx context.Context, client *api.Client, st *store.Store, stage *store.Stage, meetings []api.Meeting, full, withTranscripts bool, progress func(string, ...any)) (fetched, failed int, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	jobs := make(chan api.Meeting)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for range min(transcriptWorkers, len(meetings)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for m := range jobs {
				ok, retry, err := stageMeeting(ctx, client, st, stage, m, full, withTranscripts)
				if err != nil {
					cancel(err)
					return
				}
				mu.Lock()
				if ok {
					fetched++
					if fetched%25 == 0 {
						progress("Fetched %d transcripts", fetched)
					}
				}
				if retry {
					failed++
				}
				mu.Unlock()
			}
		}()
	}
produce:
	for _, m := range meetings {
		select {
		case jobs <- m:
		case <-ctx.Done():
			break produce
		}
	}
	close(jobs)
	wg.Wait()
	return fetched, failed, context.Cause(ctx)
}

func stageMeeting(ctx context.Context, client *api.Client, st *store.Store, stage *store.Stage, m api.Meeting, full, withTranscripts bool) (fetched, failed bool, err error) {
	old, err := st.Get(m.ID)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, store.ErrCorruptMeeting) {
		return false, false, err
	}
	m.Transcript = old.Transcript
	m.TranscriptSynced = old.TranscriptSynced && old.UpdatedAt == m.UpdatedAt && !full
	if withTranscripts && !m.TranscriptSynced {
		utterances, err := client.Transcript(ctx, m.ID)
		switch {
		case endsCommand(ctx, err):
			if err == nil {
				err = ctx.Err()
			}
			return false, false, err
		case err != nil:
			failed = true
		default:
			m.Transcript = utterances
			created, parseErr := time.Parse(time.RFC3339, m.CreatedAt)
			m.TranscriptSynced = len(utterances) > 0 || parseErr != nil || time.Since(created) > 24*time.Hour
			fetched = true
		}
	}
	if reflect.DeepEqual(old, m) {
		return fetched, failed, nil
	}
	stageMu.Lock()
	defer stageMu.Unlock()
	release, err := lockSignIn(ctx, st.Generation())
	if err != nil {
		return false, false, err
	}
	defer release()
	return fetched, failed, stage.Put(m)
}
