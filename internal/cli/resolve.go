package cli

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"

	"github.com/kevinngr/granola-cli/internal/api"
	"github.com/kevinngr/granola-cli/internal/auth"
	"github.com/kevinngr/granola-cli/internal/store"
)

// maxPages caps a listing. It is a variable so tests can reach the cap.
var maxPages = 100

// visible reports whether a document is one the commands show: it has an ID
// and has not been deleted.
func visible(d api.Document) bool {
	return d.ID != "" && d.DeletedAt == nil
}

// reconcile returns each visible document once. Pages are read by offset, so
// a meeting created meanwhile can push a document onto two pages. A document
// that any copy marks deleted is left out.
func reconcile(docs []api.Document) []api.Document {
	deleted := map[string]bool{}
	for _, d := range docs {
		if !visible(d) {
			deleted[d.ID] = true
		}
	}
	out := make([]api.Document, 0, len(docs))
	seen := map[string]bool{}
	for _, d := range docs {
		if !seen[d.ID] && !deleted[d.ID] {
			seen[d.ID] = true
			out = append(out, d)
		}
	}
	return out
}

// soleOwner is the user every listed document belongs to. Granola lists only
// the account's own meetings, so that user is the one signed in. It is empty
// when the documents name no owner, or more than one.
func soleOwner(docs []api.Document) string {
	owner := ""
	for _, d := range docs {
		switch {
		case d.UserID == "":
		case owner == "":
			owner = d.UserID
		case owner != d.UserID:
			return ""
		}
	}
	return owner
}

// headers converts the visible documents without their notes and summaries,
// for listings, which print neither.
func headers(docs []api.Document) []api.Meeting {
	meetings := make([]api.Meeting, 0, len(docs))
	for _, d := range docs {
		if visible(d) {
			meetings = append(meetings, d.Header())
		}
	}
	return meetings
}

// findWorkspace resolves a workspace given by ID, name or ID prefix, and
// reports how many workspaces matched. An exact ID wins; a name is tried
// before a prefix. Two workspaces can share a name, so more than one match
// is the caller's to refuse.
func findWorkspace(workspaces []api.Workspace, want string) (id string, matches int) {
	for _, w := range workspaces {
		if w.ID == want {
			return w.ID, 1
		}
	}
	for _, byName := range []bool{true, false} {
		for _, w := range workspaces {
			if (byName && w.Name != "" && strings.EqualFold(w.Name, want)) || (!byName && strings.HasPrefix(w.ID, want)) {
				id = w.ID
				matches++
			}
		}
		if matches > 0 {
			return id, matches
		}
	}
	return "", 0
}

func findFolder(folders []api.Folder, workspace, want string) (api.Folder, int) {
	var match api.Folder
	count := 0
	for _, f := range folders {
		// A folder that records no workspace can still be named by its exact
		// ID; its meetings are filtered by workspace afterwards.
		if workspace != "" && f.WorkspaceID != workspace && !(f.WorkspaceID == "" && f.ID == want) {
			continue
		}
		if f.ID == want {
			return f, 1
		}
		if strings.EqualFold(f.Title, want) || strings.HasPrefix(f.ID, want) {
			match = f
			count++
		}
	}
	return match, count
}

// errIncompleteLookup means a prefix could not be checked against every
// meeting the account can reach. A match found that way might not be the only
// one, so it is refused instead of risking the wrong meeting.
var errIncompleteLookup = errors.New("incomplete meeting ID lookup")

// trustedPrefix is the prefix length at which the local copy alone may
// resolve an ID for a command that goes on to use the network. Meeting IDs
// are random UUIDs, so a meeting created since the last full sync shares 8
// hex characters with one of N stored meetings about N times in four billion:
// once in 430,000 for an account of 10,000. Shorter prefixes collide for real
// and are always checked against the live account.
const trustedPrefix = 8

// fullIDLength is the length of a whole meeting ID, which needs no lookup.
const fullIDLength = 36

// listAll reads the account's own documents, a few pages at a time in
// parallel. complete is false when the maxPages bound cut the listing short.
func listAll(ctx context.Context, client *api.Client, includeSummary bool, progress func(listed int)) (docs []api.Document, complete bool, err error) {
	const wave = 4
	for page := 0; page < maxPages; {
		n := min(wave, maxPages-page)
		if page == 0 {
			n = 1
		}
		batches := make([][]api.Document, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				batches[i], errs[i] = client.ListDocuments(ctx, api.PageSize, (page+i)*api.PageSize, includeSummary)
			}()
		}
		wg.Wait()
		for i := range n {
			if errs[i] != nil {
				return nil, false, errs[i]
			}
			docs = append(docs, batches[i]...)
			if len(batches[i]) < api.PageSize {
				return docs, true, nil
			}
		}
		page += n
		if progress != nil {
			progress(len(docs))
		}
	}
	return docs, false, nil
}

// resolveCachedID expands an ID prefix against the local copy alone.
func resolveCachedID(st *store.Store, arg string) (string, error) {
	if len(arg) >= fullIDLength {
		return arg, nil
	}
	return st.Resolve(arg)
}

// cachedMeeting reads the meeting an ID or prefix names from the local copy.
// found is false when nothing matches or the match has since been removed.
func cachedMeeting(st *store.Store, arg string) (m api.Meeting, found bool, err error) {
	id, err := resolveCachedID(st, arg)
	if err != nil || id == "" {
		return api.Meeting{}, false, err
	}
	m, err = st.Get(id)
	if errors.Is(err, os.ErrNotExist) {
		return api.Meeting{}, false, nil
	}
	if err != nil {
		return api.Meeting{}, false, err
	}
	return m, true, nil
}

// resolveLiveID expands an ID prefix for a command that goes on to use the
// network. The local copy answers alone only when it is known to be whole
// and the prefix is long enough (see trustedPrefix). In every other case the
// prefix is checked against the live account: the whole listing, because a
// prefix unique on one page may not be unique in the account, plus the
// folders, because meetings shared by other people appear nowhere else.
func resolveLiveID(ctx context.Context, client *api.Client, st *store.Store, arg string) (string, error) {
	if err := checkStoreSession(client, st); err != nil {
		return "", err
	}
	if len(arg) >= fullIDLength {
		return arg, nil
	}
	if len(arg) >= trustedPrefix && st.State().Complete() {
		if cached, err := st.Resolve(arg); err == nil && cached != "" {
			return cached, nil
		}
	}

	pendingFolders := foldersAsync(ctx, client)
	docs, complete, err := listAll(ctx, client, false, nil)
	listed := <-pendingFolders
	if err != nil {
		return "", err
	}
	matches := map[string]bool{}
	deleted := map[string]bool{}
	for _, d := range docs {
		switch {
		case !visible(d):
			deleted[d.ID] = true
		case strings.HasPrefix(d.ID, arg):
			matches[d.ID] = true
		}
	}
	for id := range deleted {
		delete(matches, id)
	}
	if !complete {
		return "", errIncompleteLookup
	}
	if listed.err != nil {
		// Without the folders neither a match nor "not found" can be trusted.
		if endsCommand(ctx, listed.err) {
			return "", listed.err
		}
		return "", errIncompleteLookup
	}
	// A folder lists IDs only, so the candidates are fetched: one of them
	// may be deleted.
	candidates := folderIDs(listed.folders, func(id string) bool {
		return strings.HasPrefix(id, arg) && !matches[id] && !deleted[id]
	})
	if len(candidates) > 0 {
		shared, err := client.BatchDocuments(ctx, candidates, false)
		if err != nil {
			if endsCommand(ctx, err) {
				return "", err
			}
			return "", errIncompleteLookup
		}
		for _, d := range reconcile(shared) {
			matches[d.ID] = true
		}
	}
	switch len(matches) {
	case 0:
		return "", nil
	case 1:
		for id := range matches {
			return id, nil
		}
	}
	return "", store.ErrAmbiguous
}

type folderList struct {
	folders []api.Folder
	err     error
}

// foldersAsync requests the folders while the caller reads the listing: the
// two do not depend on each other. The caller must receive the result, so
// the request never outlives the command.
func foldersAsync(ctx context.Context, client *api.Client) <-chan folderList {
	done := make(chan folderList, 1)
	go func() {
		folders, err := client.Folders(ctx)
		done <- folderList{folders, err}
	}()
	return done
}

type workspaceList struct {
	workspaces []api.Workspace
	err        error
}

// workspacesAsync is foldersAsync for the workspace listing.
func workspacesAsync(ctx context.Context, client *api.Client) <-chan workspaceList {
	done := make(chan workspaceList, 1)
	go func() {
		workspaces, err := client.Workspaces(ctx)
		done <- workspaceList{workspaces, err}
	}()
	return done
}

// folderIDs returns, once each and in folder order, the document IDs that
// want accepts. Folders are the only place meetings shared by other people
// are listed.
func folderIDs(folders []api.Folder, want func(id string) bool) []string {
	var ids []string
	taken := map[string]bool{}
	for _, f := range folders {
		for _, id := range f.DocumentIDs {
			if !taken[id] && want(id) {
				taken[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func checkStoreSession(client *api.Client, st *store.Store) error {
	if !auth.SameGeneration(st.Generation(), client.Generation()) {
		return auth.ErrSessionReplaced
	}
	return nil
}
