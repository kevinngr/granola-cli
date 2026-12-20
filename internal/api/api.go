// Package api is the client for Granola's private document API.
//
// The endpoints and response shapes are not documented by Granola. Decoding
// is lenient for optional content, but validates the identifiers and
// collections that sync uses to prune the local copy.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kevinngr/granola-cli/internal/auth"
	"github.com/kevinngr/granola-cli/internal/config"
	"github.com/kevinngr/granola-cli/internal/debug"
	"github.com/kevinngr/granola-cli/internal/render"
)

// ErrNotAuthenticated means there is no usable session.
var ErrNotAuthenticated = errors.New("not signed in to Granola")

const PageSize = 100

const (
	pathDocuments = "/v2/get-documents"
	pathBatch     = "/v1/get-documents-batch"
	pathFolders   = "/v1/get-document-lists-metadata"
)

type Error struct {
	Status int
	// RetryAfter is how long the service asked the client to wait, when
	// that is longer than a command will wait.
	RetryAfter time.Duration
}

func unexpectedResponse(endpoint string) error {
	return fmt.Errorf("Granola returned an unexpected response from %s", endpoint)
}

func (e *Error) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("Granola API returned HTTP %d and asked to wait %s before retrying", e.Status, e.RetryAfter.Round(time.Second))
	}
	return fmt.Sprintf("Granola API returned HTTP %d", e.Status)
}

// IsRateLimited reports an error the service asked the client to wait out.
func IsRateLimited(err error) bool {
	var apiErr *Error
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusTooManyRequests
}

// maxRetryWait is the longest a command waits for one retry. A longer
// Retry-After ends the command: retrying earlier than the service allows
// only spends the attempts.
const maxRetryWait = 30 * time.Second

// parseRetryAfter reads a Retry-After header, which is either a number of
// seconds or an HTTP date.
func parseRetryAfter(header string, now time.Time) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(header)); err == nil {
		return max(time.Duration(seconds)*time.Second, 0)
	}
	if at, err := http.ParseTime(header); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}

func IsNotFound(err error) bool {
	var apiErr *Error
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

type Client struct {
	HTTP *http.Client

	mu    sync.Mutex
	creds config.Credentials
}

func New() (*Client, error) {
	creds, ok, err := config.LoadCredentials()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotAuthenticated
	}
	return &Client{HTTP: &http.Client{Timeout: 60 * time.Second, CheckRedirect: auth.SameOriginRedirect}, creds: creds}, nil
}

// Generation is the sign-in this client was created for. It never changes:
// a refresh that would move the client to another sign-in fails instead.
func (c *Client) Generation() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.creds.Generation
}

// token returns a usable access token, refreshing first when the current one
// is about to expire. rejected is the token the API just refused, if any.
func (c *Client) token(ctx context.Context, rejected string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	needsRefresh := c.creds.AccessToken == "" || c.creds.AccessToken == rejected || auth.TokenExpired(c.creds.AccessToken, time.Minute)
	if !needsRefresh {
		return c.creds.AccessToken, nil
	}
	debug.Logf("access token expired or rejected: refreshing the session")
	fresh, err := auth.Refresh(ctx, c.creds)
	if errors.Is(err, auth.ErrSessionExpired) {
		return "", ErrNotAuthenticated
	}
	if err != nil {
		return "", err
	}
	c.creds = fresh
	return fresh.AccessToken, nil
}

func (c *Client) post(ctx context.Context, path string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	token, err := c.token(ctx, "")
	if err != nil {
		return err
	}
	refreshed := false
	const maxAttempts = 4
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		status, data, retryAfter, err := c.send(ctx, path, token, payload)
		if err == nil && status == http.StatusUnauthorized && !refreshed {
			// The token is refreshed once per call, and the request sent
			// again at once.
			refreshed = true
			if token, err = c.token(ctx, token); err != nil {
				return err
			}
			status, data, retryAfter, err = c.send(ctx, path, token, payload)
		}
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
		case status == http.StatusUnauthorized:
			return ErrNotAuthenticated
		case status == http.StatusTooManyRequests || status >= 500:
			if retryAfter > maxRetryWait {
				return &Error{Status: status, RetryAfter: retryAfter}
			}
			lastErr = &Error{Status: status}
		case status < 200 || status > 299:
			return &Error{Status: status}
		default:
			if out == nil {
				return nil
			}
			if err := json.Unmarshal(data, out); err != nil {
				debug.Logf("%s: cannot decode response: %v", path, err)
				return unexpectedResponse(path)
			}
			return nil
		}
		if attempt == maxAttempts-1 {
			break
		}
		delay := max(250*time.Millisecond<<attempt, retryAfter)
		debug.Logf("%s: retrying in %s after: %v", path, delay, lastErr)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return lastErr
}

func (c *Client) send(ctx context.Context, path, token string, payload []byte) (int, []byte, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, auth.APIOrigin()+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	auth.SetClientHeaders(req.Header)
	started := time.Now()
	res, err := c.HTTP.Do(req)
	if err != nil {
		debug.Logf("POST %s failed after %s: %v", path, time.Since(started).Round(time.Millisecond), err)
		return 0, nil, 0, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, nil, 0, err
	}
	debug.Logf("POST %s -> %d, %d bytes, %s", path, res.StatusCode, len(data), time.Since(started).Round(time.Millisecond))
	debug.Body(path, data)
	return res.StatusCode, data, parseRetryAfter(res.Header.Get("Retry-After"), time.Now()), nil
}

type Person struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

type wirePerson struct {
	Name    string `json:"name"`
	Email   string `json:"email"`
	Details struct {
		Person struct {
			Name struct {
				FullName string `json:"fullName"`
			} `json:"name"`
		} `json:"person"`
	} `json:"details"`
}

func (p wirePerson) person() Person {
	name := p.Name
	if name == "" {
		name = p.Details.Person.Name.FullName
	}
	return Person{Name: name, Email: p.Email}
}

type People struct {
	Creator   *wirePerson  `json:"creator"`
	Attendees []wirePerson `json:"attendees"`
}

// Document is a Granola note as the API returns it. Fields whose shape has
// varied between accounts are kept raw and decoded leniently.
type Document struct {
	ID              string          `json:"id"`
	Title           string          `json:"title"`
	CreatedAt       string          `json:"created_at"`
	UpdatedAt       string          `json:"updated_at"`
	DeletedAt       *string         `json:"deleted_at"`
	WorkspaceID     string          `json:"workspace_id"`
	UserID          string          `json:"user_id"`
	Notes           json.RawMessage `json:"notes"`
	NotesMarkdown   string          `json:"notes_markdown"`
	NotesPlain      string          `json:"notes_plain"`
	People          json.RawMessage `json:"people"`
	Calendar        json.RawMessage `json:"google_calendar_event"`
	LastViewedPanel json.RawMessage `json:"last_viewed_panel"`
}

var documentID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidDocumentID reports whether an ID can identify a cached meeting.
func ValidDocumentID(id string) bool { return documentID.MatchString(id) }

type Utterance struct {
	Source string `json:"source"`
	Text   string `json:"text"`
	Start  string `json:"start_timestamp,omitempty"`
	End    string `json:"end_timestamp,omitempty"`
}

// Meeting is the normalized form every command prints and the local store
// keeps.
type Meeting struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Date        string `json:"date"`
	CreatedAt   string `json:"created_at,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	// OwnerID is the Granola user the note belongs to: whoever recorded it.
	OwnerID string `json:"owner_id,omitempty"`
	// CalendarEventID is the same in every note taken of one calendar event,
	// so two people's recordings of a call can be told to be one meeting.
	CalendarEventID string `json:"calendar_event_id,omitempty"`
	// Creator is the person who made the note, not the calendar organizer.
	Creator          *Person     `json:"creator,omitempty"`
	Attendees        []Person    `json:"attendees,omitempty"`
	Notes            string      `json:"notes,omitempty"`
	Summary          string      `json:"summary,omitempty"`
	Transcript       []Utterance `json:"transcript,omitempty"`
	TranscriptSynced bool        `json:"transcript_synced,omitempty"`
}

// Time is the meeting date as an instant. Dates keep the calendar's UTC
// offset and a varying precision, so they must never be compared as text.
func (m Meeting) Time() time.Time {
	t, _ := time.Parse(time.RFC3339, m.Date)
	return t
}

// SortNewestFirst orders meetings by when they happened.
func SortNewestFirst(meetings []Meeting) {
	type keyed struct {
		at time.Time
		m  Meeting
	}
	items := make([]keyed, len(meetings))
	for i, m := range meetings {
		items[i] = keyed{m.Time(), m}
	}
	sort.SliceStable(items, func(a, b int) bool { return items[a].at.After(items[b].at) })
	for i, item := range items {
		meetings[i] = item.m
	}
}

// Meeting normalizes a document: Markdown notes and summary on top of its
// Header.
func (d Document) Meeting() Meeting {
	m := d.Header()

	m.Notes = strings.TrimSpace(d.NotesMarkdown)
	if m.Notes == "" {
		m.Notes = render.Content(d.Notes)
	}
	if m.Notes == "" {
		m.Notes = strings.TrimSpace(d.NotesPlain)
	}

	var panel struct {
		Content         json.RawMessage `json:"content"`
		OriginalContent string          `json:"original_content"`
	}
	if json.Unmarshal(d.LastViewedPanel, &panel) == nil {
		m.Summary = render.Content(panel.Content)
		if m.Summary == "" && panel.OriginalContent != "" {
			m.Summary = render.HTML(panel.OriginalContent)
		}
	}
	return m
}

// Header is the meeting without its notes and summary, which are the costly
// part to convert: one list of people, and the calendar start as the meeting
// date when there is one. It is all a listing or a filter needs.
func (d Document) Header() Meeting {
	m := Meeting{
		ID:          d.ID,
		Title:       strings.TrimSpace(d.Title),
		Date:        d.CreatedAt,
		CreatedAt:   d.CreatedAt,
		UpdatedAt:   d.UpdatedAt,
		WorkspaceID: d.WorkspaceID,
		OwnerID:     d.UserID,
	}
	if m.Title == "" {
		m.Title = "Untitled"
	}

	var people People
	if json.Unmarshal(d.People, &people) == nil {
		m.SetPeople(people)
	}

	var event struct {
		ID    string `json:"id"`
		Start struct {
			DateTime string `json:"dateTime"`
		} `json:"start"`
		Attendees []struct {
			Email       string `json:"email"`
			DisplayName string `json:"displayName"`
		} `json:"attendees"`
	}
	if json.Unmarshal(d.Calendar, &event) == nil {
		m.CalendarEventID = event.ID
		if _, err := time.Parse(time.RFC3339, event.Start.DateTime); err == nil {
			m.Date = event.Start.DateTime
		}
		if len(m.Attendees) == 0 {
			for _, a := range event.Attendees {
				m.Attendees = append(m.Attendees, Person{Name: a.DisplayName, Email: a.Email})
			}
		}
	}
	return m
}

// SetPeople replaces the creator and attendees when the source has them.
func (m *Meeting) SetPeople(people People) {
	if people.Creator != nil {
		creator := people.Creator.person()
		if creator.Name != "" || creator.Email != "" {
			m.Creator = &creator
		}
	}
	if len(people.Attendees) > 0 {
		m.Attendees = m.Attendees[:0]
		for _, a := range people.Attendees {
			m.Attendees = append(m.Attendees, a.person())
		}
	}
}

type Folder struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	WorkspaceID string   `json:"workspace_id,omitempty"`
	CreatedAt   string   `json:"created_at,omitempty"`
	DocumentIDs []string `json:"document_ids"`
}

type Workspace struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Role      string `json:"role,omitempty"`
	Plan      string `json:"plan,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

// ListDocuments returns one page of the signed-in user's own documents,
// newest first. Documents shared by other people are not included: they are
// only reachable by ID through BatchDocuments.
func (c *Client) ListDocuments(ctx context.Context, limit, offset int, includeSummary bool) ([]Document, error) {
	var res struct {
		Docs *[]Document `json:"docs"`
	}
	err := c.post(ctx, pathDocuments, map[string]any{
		"limit":                     limit,
		"offset":                    offset,
		"include_last_viewed_panel": includeSummary,
	}, &res)
	if err != nil {
		return nil, err
	}
	if res.Docs == nil {
		return nil, unexpectedResponse(pathDocuments)
	}
	return checkedDocuments(*res.Docs, pathDocuments)
}

func checkedDocuments(docs []Document, endpoint string) ([]Document, error) {
	for i, d := range docs {
		if !ValidDocumentID(d.ID) {
			return nil, fmt.Errorf("%w: document %d has a missing or invalid ID", unexpectedResponse(endpoint), i+1)
		}
	}
	return docs, nil
}

// BatchSize is the most IDs the batch endpoint accepts in one request.
// Measured against the live service: 50 succeeds, 60 is rejected with 400.
const BatchSize = 50

// batchWorkers is how many batch requests run at once. A full batch is
// around 1.5 MB and takes a few seconds.
const batchWorkers = 4

// BatchDocuments fetches documents by ID, including shared ones, in the
// order of the batches requested. The response always carries each
// document's summary panel, whatever includeSummary says; the flag is sent
// because the desktop app sends it.
func (c *Client) BatchDocuments(ctx context.Context, ids []string, includeSummary bool) ([]Document, error) {
	// The result is all or nothing, so the first failure stops the rest:
	// requests in flight are cancelled and no more are started.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		failed   sync.Once
		firstErr error
	)
	batches := (len(ids) + BatchSize - 1) / BatchSize
	results := make([][]Document, batches)
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(batchWorkers, batches) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				docs, err := c.batch(ctx, ids[i*BatchSize:min((i+1)*BatchSize, len(ids))], includeSummary)
				if err != nil {
					failed.Do(func() {
						firstErr = err
						cancel()
					})
					continue
				}
				results[i] = docs
			}
		}()
	}
queue:
	for i := range batches {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break queue
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var all []Document
	for _, docs := range results {
		all = append(all, docs...)
	}
	return all, nil
}

func (c *Client) batch(ctx context.Context, ids []string, includeSummary bool) ([]Document, error) {
	var res struct {
		Documents *[]Document `json:"documents"`
		Docs      *[]Document `json:"docs"`
	}
	err := c.post(ctx, pathBatch, map[string]any{
		"document_ids":              ids,
		"include_last_viewed_panel": includeSummary,
	}, &res)
	if err != nil {
		return nil, err
	}
	// The live service answers with "docs"; "documents" has been reported
	// too. Neither present is a changed API, not "none of these exist".
	if res.Documents == nil && res.Docs == nil {
		return nil, unexpectedResponse(pathBatch)
	}
	var docs []Document
	if res.Documents != nil {
		docs = append(docs, *res.Documents...)
	}
	if res.Docs != nil {
		docs = append(docs, *res.Docs...)
	}
	// A document nobody asked for would be shown, or stored, as the one
	// that was.
	requested := make(map[string]bool, len(ids))
	for _, id := range ids {
		requested[id] = true
	}
	for i, d := range docs {
		if !requested[d.ID] {
			return nil, fmt.Errorf("%w: document %d was not requested", unexpectedResponse(pathBatch), i+1)
		}
	}
	return checkedDocuments(docs, pathBatch)
}

// People returns the creator and attendees of one document.
func (c *Client) People(ctx context.Context, id string) (People, error) {
	var res People
	err := c.post(ctx, "/v1/get-document-metadata", map[string]any{"document_id": id}, &res)
	return res, err
}

// Transcript returns nil when the document has no transcript. The service
// answers the same way, with 404, for a document that does not exist.
func (c *Client) Transcript(ctx context.Context, id string) ([]Utterance, error) {
	var res []Utterance
	err := c.post(ctx, "/v1/get-document-transcript", map[string]any{"document_id": id}, &res)
	if IsNotFound(err) {
		return nil, nil
	}
	return res, err
}

func (c *Client) Folders(ctx context.Context) ([]Folder, error) {
	var res struct {
		Lists json.RawMessage `json:"lists"`
	}
	err := c.post(ctx, pathFolders, map[string]any{
		"include_document_ids":      true,
		"include_only_joined_lists": false,
	}, &res)
	if err != nil {
		return nil, err
	}
	type wireFolder struct {
		ID          string   `json:"id"`
		Title       string   `json:"title"`
		Name        string   `json:"name"`
		WorkspaceID string   `json:"workspace_id"`
		CreatedAt   string   `json:"created_at"`
		DocumentIDs []string `json:"document_ids"`
		Documents   []struct {
			ID string `json:"id"`
		} `json:"documents"`
	}
	// "lists" has been seen as an object keyed by ID; accept an array too.
	// Anything else, including a missing field, is an error and not "no
	// folders": callers delete cached meetings and accept ID prefixes based
	// on this list being whole.
	unreadable := unexpectedResponse(pathFolders)
	if trimmed := strings.TrimSpace(string(res.Lists)); trimmed == "" || trimmed == "null" {
		return nil, unreadable
	}
	var lists []wireFolder
	var byID map[string]wireFolder
	if json.Unmarshal(res.Lists, &byID) == nil {
		for id, f := range byID {
			if f.ID == "" {
				f.ID = id
			}
			lists = append(lists, f)
		}
	} else if err := json.Unmarshal(res.Lists, &lists); err != nil {
		debug.Logf("cannot decode folder lists: %v", err)
		return nil, unreadable
	}
	folders := make([]Folder, 0, len(lists))
	for _, f := range lists {
		if f.DocumentIDs == nil && f.Documents == nil {
			return nil, fmt.Errorf("%w: folder %q is missing its document list", unreadable, f.ID)
		}
		folder := Folder{ID: f.ID, Title: f.Title, WorkspaceID: f.WorkspaceID, CreatedAt: f.CreatedAt, DocumentIDs: f.DocumentIDs}
		if folder.Title == "" {
			folder.Title = f.Name
		}
		if len(folder.DocumentIDs) == 0 {
			for _, d := range f.Documents {
				folder.DocumentIDs = append(folder.DocumentIDs, d.ID)
			}
		}
		if folder.DocumentIDs == nil {
			folder.DocumentIDs = []string{}
		}
		for _, id := range folder.DocumentIDs {
			if !ValidDocumentID(id) {
				return nil, fmt.Errorf("%w: folder %q contains a missing or invalid document ID", unreadable, f.ID)
			}
		}
		folders = append(folders, folder)
	}
	return folders, nil
}

func (c *Client) Workspaces(ctx context.Context) ([]Workspace, error) {
	var res struct {
		Workspaces []struct {
			Workspace struct {
				ID        string `json:"workspace_id"`
				Name      string `json:"display_name"`
				CreatedAt string `json:"created_at"`
			} `json:"workspace"`
			Role string `json:"role"`
			Plan string `json:"plan_type"`
		} `json:"workspaces"`
	}
	if err := c.post(ctx, "/v1/get-workspaces", map[string]any{}, &res); err != nil {
		return nil, err
	}
	out := make([]Workspace, 0, len(res.Workspaces))
	for _, w := range res.Workspaces {
		out = append(out, Workspace{ID: w.Workspace.ID, Name: w.Workspace.Name, Role: w.Role, Plan: w.Plan, CreatedAt: w.Workspace.CreatedAt})
	}
	return out, nil
}

// UserEmail verifies the session against the API and returns the account
// email when the response carries one.
func (c *Client) UserEmail(ctx context.Context) (string, error) {
	var res json.RawMessage
	if err := c.post(ctx, "/v1/get-user-info", map[string]any{}, &res); err != nil {
		return "", err
	}
	return auth.EmailFromUserInfo(res), nil
}
