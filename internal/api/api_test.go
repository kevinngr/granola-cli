package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kevinngr/granola-cli/internal/config"
)

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	cases := map[string]time.Duration{
		"60":                            time.Minute,
		" 5 ":                           5 * time.Second,
		"Wed, 02 Dec 2026 10:01:30 GMT": 90 * time.Second,
		"Wed, 02 Dec 2026 09:00:00 GMT": 0, // already past
		"-3":                            0,
		"soon":                          0,
		"":                              0,
	}
	for header, want := range cases {
		if got := parseRetryAfter(header, now); got != want {
			t.Errorf("parseRetryAfter(%q) = %s, want %s", header, got, want)
		}
	}
}

func TestClientWaitsForShortRetryAfter(t *testing.T) {
	var (
		mu    sync.Mutex
		count int
		times [2]time.Time
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		count++
		n := count
		if n <= len(times) {
			times[n-1] = time.Now()
		}
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"docs":[]}`)
	}))
	defer server.Close()
	t.Setenv("GRANOLA_API_URL", server.URL)
	client := &Client{HTTP: server.Client(), creds: config.Credentials{AccessToken: "fixture"}}
	if _, err := client.ListDocuments(t.Context(), PageSize, 0, false); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if count != 2 {
		t.Fatalf("expected two requests, got %d", count)
	}
	first, second := times[0], times[1]
	if second.Sub(first) < time.Second {
		t.Errorf("retried after %s", second.Sub(first))
	}
}

func TestBatchDocumentsStopsAfterTheFirstFailure(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	t.Setenv("GRANOLA_API_URL", server.URL)
	t.Setenv("GRANOLA_HOME", t.TempDir())
	if err := config.SaveCredentials(config.Credentials{AccessToken: "token", RefreshToken: "r", Generation: "gen"}); err != nil {
		t.Fatal(err)
	}
	client, err := New()
	if err != nil {
		t.Fatal(err)
	}
	const batches = 20
	ids := make([]string, batches*BatchSize)
	for i := range ids {
		ids[i] = fmt.Sprintf("id-%d", i)
	}
	_, err = client.BatchDocuments(context.Background(), ids, false)
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("error = %v, want the first failure, HTTP 400", err)
	}
	// The workers already running may each have sent one request.
	if n := requests.Load(); n > 2*batchWorkers {
		t.Errorf("%d of %d batches were requested after the first one failed", n, batches)
	}
}

func TestRedirectToAnotherOriginIsRefused(t *testing.T) {
	var received atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		fmt.Fprint(w, `{"docs":[]}`)
	}))
	t.Cleanup(other.Close)
	// A 307 makes the client repeat the POST, token and all, at the target.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	t.Setenv("GRANOLA_API_URL", server.URL)
	t.Setenv("GRANOLA_HOME", t.TempDir())
	if err := config.SaveCredentials(config.Credentials{AccessToken: "token", RefreshToken: "r", Generation: "gen"}); err != nil {
		t.Fatal(err)
	}
	client, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListDocuments(context.Background(), PageSize, 0, false); err == nil || !strings.Contains(err.Error(), "another origin") {
		t.Fatalf("ListDocuments across a redirect: %v", err)
	}
	if n := received.Load(); n != 0 {
		t.Fatalf("the other origin received %d requests", n)
	}
}
