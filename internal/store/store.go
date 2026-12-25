// Package store is the local copy of meetings that makes search instant and
// offline: one JSON file per meeting in the cache directory.
package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kevinngr/granola-cli/internal/api"
	"github.com/kevinngr/granola-cli/internal/config"
	"github.com/kevinngr/granola-cli/internal/lock"
)

// ErrAmbiguous means an ID prefix matches more than one meeting.
var ErrAmbiguous = errors.New("ambiguous meeting ID")

// ErrCorruptMeeting marks a cache entry that sync must download again.
var ErrCorruptMeeting = errors.New("invalid cached meeting")

// ErrNoAccount means nobody is signed in, so there is no account whose local
// copy could be opened.
var ErrNoAccount = errors.New("not signed in to Granola")

type Store struct {
	dir        string
	name       string
	generation string
}

// Generation is the sign-in that was stored when this local copy was opened.
func (s *Store) Generation() string { return s.generation }

// ErrSyncRunning means another process is syncing this account.
var ErrSyncRunning = errors.New("another sync is running for this account")

// LockSync makes the caller the only sync for this account until it calls
// release. A sync reads the account, then replaces and prunes the local
// copy to match: two at once would each undo part of the other's result.
// The lock lives in the config directory, so clearing the local copy does
// not remove it from under its holder.
func (s *Store) LockSync(ctx context.Context) (release func(), err error) {
	dir, err := config.Dir()
	if err != nil {
		return nil, err
	}
	release, err = lock.Acquire(ctx, filepath.Join(dir, "sync-"+s.name+".lock"), 0)
	if errors.Is(err, lock.ErrBusy) {
		return nil, ErrSyncRunning
	}
	return release, err
}

type State struct {
	LastSync time.Time `json:"last_sync"`
	// FullSync is the last time a sync read the whole account with no date
	// filter. From then on the local copy holds every meeting that existed.
	FullSync time.Time `json:"full_sync"`
	// Partial records incomplete discovery or a date-filtered sync.
	Partial bool `json:"partial,omitempty"`
	// Owner is the signed-in user's Granola user ID, learned from the
	// account's own meetings. It tells the user's notes from the ones other
	// people recorded and shared.
	Owner string `json:"owner,omitempty"`
	// Since and NoTranscripts are the scope of the last sync, as it was asked
	// for. An automatic sync repeats it, so it never downloads more than the
	// person chose to keep.
	Since         string `json:"since,omitempty"`
	NoTranscripts bool   `json:"no_transcripts,omitempty"`
	// ScopeSaved records that the last sync saved its scope. It is absent
	// after a sync by a version that did not, and then Since and
	// NoTranscripts say nothing about what that sync left out.
	ScopeSaved bool `json:"scope_saved,omitempty"`
	// AutoTried is when an automatic sync last failed. The next one waits as
	// long after a failure as after a sync.
	AutoTried time.Time `json:"auto_tried,omitzero"`
}

// Complete also works with state files written before Partial was recorded.
func (s State) Complete() bool {
	return !s.Partial && !s.FullSync.IsZero() && s.FullSync.Equal(s.LastSync)
}

// Open returns the local copy of the signed-in account. Each account has its
// own directory, named by a hash of the account ID, so signing in as someone
// else never exposes the previous user's meetings or sync state.
func Open() (*Store, error) {
	creds, ok, err := config.LoadCredentials()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNoAccount
	}
	dir, err := config.CacheDir()
	if err != nil {
		return nil, err
	}
	name := fallbackPrefix()
	if creds.Account != "" {
		// OriginScope keeps a test server's account apart from the same
		// account ID on Granola's own API.
		sum := sha256.Sum256([]byte(config.OriginScope() + creds.Account))
		name = hex.EncodeToString(sum[:8])
	} else if creds.Generation != "" {
		sum := sha256.Sum256([]byte(creds.Generation))
		name += "-" + hex.EncodeToString(sum[:8])
	}
	return &Store{dir: filepath.Join(dir, "accounts", name), name: name, generation: creds.Generation}, nil
}

func fallbackPrefix() string {
	if scope := config.OriginScope(); scope != "" {
		return scope + "-unknown"
	}
	return "unknown"
}

// ClearFallback deletes every local copy that belongs to a sign-in whose
// account could not be determined. It needs no session, so sign-in can call
// it, and see it succeed, before the new session is stored.
func ClearFallback() error {
	dir, err := config.CacheDir()
	if err != nil {
		return err
	}
	accounts := filepath.Join(dir, "accounts")
	entries, err := os.ReadDir(accounts)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	prefix := fallbackPrefix()
	for _, e := range entries {
		if e.Name() == prefix || strings.HasPrefix(e.Name(), prefix+"-") {
			if err := os.RemoveAll(filepath.Join(accounts, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Clear deletes this account's local copy.
func (s *Store) Clear() error {
	return os.RemoveAll(s.dir)
}

func (s *Store) meetingsDir() string { return filepath.Join(s.dir, "meetings") }

// meetingFile is where a meeting is kept in dir. IDs become file names, so
// anything but a valid document ID is refused.
func meetingFile(dir, id string) (string, error) {
	if !api.ValidDocumentID(id) {
		return "", errors.New("invalid meeting ID")
	}
	return filepath.Join(dir, id+".json"), nil
}

func (s *Store) path(id string) (string, error) {
	return meetingFile(s.meetingsDir(), id)
}

// Stage holds changed records outside the searchable index until the session
// is checked again.
type Stage struct {
	store *Store
	dir   string
}

func (s *Store) BeginStage() (*Stage, error) {
	dir := filepath.Join(s.dir, ".sync")
	// Discard leftovers from a process that exited before committing.
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return &Stage{s, dir}, nil
}

func (s *Stage) Put(m api.Meeting) error {
	path, err := meetingFile(s.dir, m.ID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return config.WriteNewFile(path, data)
}

func (s *Stage) Commit() error {
	entries, err := os.ReadDir(s.dir)
	if err != nil || len(entries) == 0 {
		return err
	}
	dest := s.store.meetingsDir()
	if err := os.MkdirAll(dest, 0700); err != nil {
		return err
	}
	for _, entry := range entries {
		if err := config.ReplaceFile(filepath.Join(s.dir, entry.Name()), filepath.Join(dest, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (s *Stage) Close() error { return os.RemoveAll(s.dir) }

func (s *Store) Get(id string) (api.Meeting, error) {
	var m api.Meeting
	return s.read(id, &m, &m)
}

// skipped discards a JSON value without keeping it.
type skipped struct{}

func (*skipped) UnmarshalJSON([]byte) error { return nil }

// header reads a meeting without its notes, summary and transcript, which
// are nearly all of a stored meeting.
func (s *Store) header(id string) (api.Meeting, error) {
	var h struct {
		api.Meeting
		Notes      skipped `json:"notes"`
		Summary    skipped `json:"summary"`
		Transcript skipped `json:"transcript"`
	}
	return s.read(id, &h, &h.Meeting)
}

// read decodes a stored meeting into target, which holds m.
func (s *Store) read(id string, target any, m *api.Meeting) (api.Meeting, error) {
	path, err := s.path(id)
	if err != nil {
		return api.Meeting{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return api.Meeting{}, err
	}
	if err := json.Unmarshal(data, target); err != nil {
		return api.Meeting{}, fmt.Errorf("%w %q: %v", ErrCorruptMeeting, id, err)
	}
	if m.ID != id {
		return api.Meeting{}, fmt.Errorf("%w %q: stored ID does not match filename", ErrCorruptMeeting, id)
	}
	return *m, nil
}

func (s *Store) Delete(id string) error {
	path, err := s.path(id)
	if err != nil {
		return err
	}
	return os.Remove(path)
}

// IDs lists the stored meeting IDs without reading the files.
func (s *Store) IDs() ([]string, error) {
	dir := s.meetingsDir()
	// Checked first: reading a path that is not a directory fails on macOS
	// and Linux, but Windows reports it as not found, and a damaged local
	// copy would pass for an empty one.
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("the local copy is damaged: %s is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		if name := e.Name(); strings.HasSuffix(name, ".json") && !strings.HasPrefix(name, ".") {
			ids = append(ids, strings.TrimSuffix(name, ".json"))
		}
	}
	return ids, nil
}

// Resolve expands an ID prefix against the stored meetings. It returns ""
// when nothing matches.
func (s *Store) Resolve(prefix string) (string, error) {
	match := ""
	ids, err := s.IDs()
	if err != nil {
		return "", err
	}
	for _, id := range ids {
		if strings.HasPrefix(id, prefix) {
			if match != "" {
				return "", ErrAmbiguous
			}
			match = id
		}
	}
	return match, nil
}

// All loads every stored meeting, newest first. Files are read in parallel:
// with transcripts included they are the bulk of a search's time.
func (s *Store) All() ([]api.Meeting, error) {
	ids, err := s.IDs()
	if err != nil {
		return nil, err
	}
	return s.loadMeetings(ids, s.Get)
}

// Headers loads every stored meeting, newest first, without notes, summaries
// or transcripts: all a listing needs, at a fraction of the memory.
func (s *Store) Headers() ([]api.Meeting, error) {
	ids, err := s.IDs()
	if err != nil {
		return nil, err
	}
	return s.loadMeetings(ids, s.header)
}

func (s *Store) loadMeetings(ids []string, read func(id string) (api.Meeting, error)) ([]api.Meeting, error) {
	meetings := make([]api.Meeting, len(ids))
	errs := make([]error, len(ids))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range max(runtime.NumCPU(), 2) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				meetings[i], errs[i] = read(ids[i])
			}
		}()
	}
	for i := range ids {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	out := meetings[:0]
	for i, err := range errs {
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, meetings[i])
	}
	api.SortNewestFirst(out)
	return out, nil
}

func (s *Store) State() State {
	var st State
	if data, err := os.ReadFile(filepath.Join(s.dir, "state.json")); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

// Index is what a sync learned about the account besides its meetings: the
// folders, which say which meetings each one holds, and the workspaces'
// names. With it the local copy answers --folder and --workspace by itself.
// HasFolders and HasWorkspaces tell a list that was stored, even an empty
// one, from a local copy written before there was an index.
type Index struct {
	Folders       []api.Folder    `json:"folders"`
	HasFolders    bool            `json:"has_folders"`
	Workspaces    []api.Workspace `json:"workspaces"`
	HasWorkspaces bool            `json:"has_workspaces"`
}

func (s *Store) Index() Index {
	var ix Index
	if data, err := os.ReadFile(filepath.Join(s.dir, "index.json")); err == nil {
		_ = json.Unmarshal(data, &ix)
	}
	return ix
}

func (s *Store) SaveIndex(ix Index) error {
	data, err := json.Marshal(ix)
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(s.dir, "index.json"), data)
}

func (s *Store) SaveState(st State) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(s.dir, "state.json"), data)
}

type Hit struct {
	// Field is title, notes, summary or transcript.
	Field string `json:"field"`
	Text  string `json:"text"`
	// Time is the utterance start for transcript hits.
	Time string `json:"time,omitempty"`
}

type Result struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Date  string `json:"date"`
	Score int    `json:"score"`
	Hits  []Hit  `json:"hits"`

	at        time.Time
	strongest int
}

type SearchOptions struct {
	// In limits the search to "notes" (title, notes, summary) or
	// "transcript". Empty searches everything.
	In string
	// MaxHits caps the passages returned per meeting.
	MaxHits int
}

// Terms turns the arguments of a search into its terms. Each argument is one
// term: a word, or a phrase when it holds several words, which is how a
// quoted argument arrives. Runs of white space become one space and a term
// given twice is kept once. Terms keep the case they were typed in.
func Terms(args []string) []string {
	var terms []string
	seen := map[string]bool{}
	for _, arg := range args {
		term := strings.Join(strings.Fields(arg), " ")
		key := strings.ToLower(term)
		if term == "" || seen[key] {
			continue
		}
		seen[key] = true
		terms = append(terms, term)
	}
	return terms
}

// IsPhrase reports whether a term is several words that have to follow each
// other.
func IsPhrase(term string) bool {
	return strings.Contains(term, " ")
}

// Search finds meetings where every term appears close together: in the
// title, in one line of the notes or summary, or within three consecutive
// transcript utterances. A term is a word or a phrase, as Terms returns
// them. A phrase matches only where its words follow each other. Matching
// is case-insensitive and literal.
func Search(meetings []api.Meeting, terms []string, opts SearchOptions) []Result {
	terms = Terms(terms)
	for i, term := range terms {
		terms[i] = strings.ToLower(term)
	}
	if len(terms) == 0 {
		return nil
	}
	if opts.MaxHits <= 0 {
		opts.MaxHits = 3
	}
	// Each meeting is searched on its own, so they are spread over the
	// cores. Results keep the order of the input.
	found := make([]Result, len(meetings))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range max(runtime.NumCPU(), 2) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				found[i] = searchMeeting(meetings[i], terms, opts)
			}
		}()
	}
	for i := range meetings {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	var results []Result
	for _, r := range found {
		if r.Score > 0 {
			results = append(results, r)
		}
	}
	sort.SliceStable(results, func(a, b int) bool {
		if results[a].strongest != results[b].strongest {
			return results[a].strongest > results[b].strongest
		}
		if results[a].Score != results[b].Score {
			return results[a].Score > results[b].Score
		}
		return results[a].at.After(results[b].at)
	})
	return results
}

// searchMeeting takes terms in lower case, phrases with single spaces.
func searchMeeting(m api.Meeting, terms []string, opts SearchOptions) Result {
	r := Result{ID: m.ID, Title: m.Title, Date: m.Date, at: m.Time()}
	phrases := slices.ContainsFunc(terms, IsPhrase)
	add := func(field, text, at string, weight int) {
		r.Score += weight
		r.strongest = max(r.strongest, weight)
		if len(r.Hits) < opts.MaxHits {
			r.Hits = append(r.Hits, Hit{Field: field, Text: snippet(text, terms[0]), Time: at})
		}
	}
	if opts.In != "transcript" {
		if containsAll(m.Title, terms, phrases) {
			add("title", m.Title, "", 5)
		}
		for _, field := range []struct{ name, body string }{{"notes", m.Notes}, {"summary", m.Summary}} {
			for _, line := range strings.Split(field.body, "\n") {
				if containsAll(line, terms, phrases) {
					add(field.name, strings.TrimSpace(line), "", 3)
				}
			}
		}
	}
	if opts.In != "notes" {
		// ends[i][t] is the utterance in which term t, starting in
		// utterance i, ends, or -1 when it does not start there. Each
		// utterance is scanned once per term; the windows then only combine
		// those answers.
		folded := make([]string, len(m.Transcript))
		for i, u := range m.Transcript {
			folded[i] = fold(u.Text, phrases)
		}
		ends := make([][]int, len(folded))
		flat := make([]int, len(folded)*len(terms))
		for i := range folded {
			ends[i] = flat[i*len(terms) : (i+1)*len(terms)]
			for t, term := range terms {
				ends[i][t] = termEnd(folded, i, term)
			}
		}
		for i := 0; i < len(ends); i++ {
			to := min(i+transcriptWindow, len(ends))
			if first, last, ok := windowMatch(ends[i:to], i); ok {
				parts := make([]string, 0, transcriptWindow)
				for _, u := range m.Transcript[first : last+1] {
					parts = append(parts, u.Text)
				}
				add("transcript", strings.Join(parts, " "), m.Transcript[first].Start, 1)
				i = last
			}
			if to == len(ends) {
				break
			}
		}
	}
	return r
}

const transcriptWindow = 3

// termEnd returns the utterance in which term, starting in utterance i,
// ends, or -1 when it does not start there. A word ends where it starts. A
// phrase may run on into the next utterances of the window: speech is cut
// into utterances wherever the speaker paused, so a phrase is often split
// between two.
func termEnd(folded []string, i int, term string) int {
	if strings.Contains(folded[i], term) {
		return i
	}
	if !runsOn(folded[i], term) {
		return -1
	}
	joined := folded[i]
	for j := i + 1; j < min(i+transcriptWindow, len(folded)); j++ {
		if folded[j] == "" {
			continue
		}
		joined += " " + folded[j]
		// The first occurrence is the one that matters: any that starts in
		// utterance i comes before those that start later.
		if at := strings.Index(joined, term); at >= 0 && at < len(folded[i]) {
			return j
		}
	}
	return -1
}

// runsOn reports whether text ends with the first words of a phrase, so
// that the phrase may continue in what follows. It is false for a word.
func runsOn(text, phrase string) bool {
	for at, r := range phrase {
		if r == ' ' && strings.HasSuffix(text, phrase[:at]) {
			return true
		}
	}
	return false
}

// windowMatch takes a window of utterances, the first of which is utterance
// from, and for each of them where every term that starts there ends. It
// reports whether every term occurs within the window, and the first and
// last utterance the terms occupy, so the passage shown is no wider than
// the match.
func windowMatch(window [][]int, from int) (first, last int, ok bool) {
	first, last = -1, -1
	if len(window) == 0 {
		return 0, 0, false
	}
	to := from + len(window)
	for term := range window[0] {
		found := false
		for i, ends := range window {
			end := ends[term]
			if end < 0 || end >= to {
				continue
			}
			found = true
			if first == -1 || from+i < first {
				first = from + i
			}
			last = max(last, end)
		}
		if !found {
			return 0, 0, false
		}
	}
	return first, last, true
}

// fold returns text in lower case, the form terms are in. For a search with
// a phrase in it, every run of white space also becomes one space.
func fold(text string, spaces bool) string {
	text = strings.ToLower(text)
	if spaces {
		text = strings.Join(strings.Fields(text), " ")
	}
	return text
}

func containsAll(text string, terms []string, phrases bool) bool {
	folded := fold(text, phrases)
	for _, t := range terms {
		if !strings.Contains(folded, t) {
			return false
		}
	}
	return true
}

// snippet returns about 240 characters of text around the first match.
func snippet(text, term string) string {
	const width = 240
	runes := []rune(strings.Join(strings.Fields(text), " "))
	if len(runes) <= width {
		return string(runes)
	}
	lower := strings.ToLower(string(runes))
	start := 0
	if at := strings.Index(lower, term); at > 0 {
		start = min(max(utf8.RuneCountInString(lower[:at])-width/3, 0), len(runes)-width)
	}
	end := min(start+width, len(runes))
	out := string(runes[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(runes) {
		out += "…"
	}
	return out
}
