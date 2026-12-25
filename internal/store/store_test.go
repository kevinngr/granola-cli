package store

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kevinngr/granola-cli/internal/api"
	"github.com/kevinngr/granola-cli/internal/config"
)

// seed writes a meeting the way a sync does: staged, then committed.
func seed(st *Store, m api.Meeting) error {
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

func transcript(lines ...string) []api.Utterance {
	out := make([]api.Utterance, len(lines))
	for i, line := range lines {
		out[i] = api.Utterance{Source: "system", Text: line, Start: "2026-11-20T10:00:0" + string(rune('0'+i)) + "Z"}
	}
	return out
}

func TestSearchTranscriptWindows(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		hits  int
		text  string
	}{
		{"terms split around an utterance with neither", []string{"What about pricing?", "I agree.", "Then a discount."}, 1, "What about pricing? I agree. Then a discount."},
		{"terms in adjacent utterances", []string{"Hello.", "pricing", "discount", "Bye."}, 1, "pricing discount"},
		{"terms in one utterance", []string{"Hi.", "A pricing discount.", "Ok."}, 1, "A pricing discount."},
		{"terms four utterances apart", []string{"pricing", "a", "b", "discount"}, 0, ""},
		{"two separate passages", []string{"pricing discount", "x", "y", "z", "discount on pricing"}, 2, "pricing discount"},
		{"shorter than a window", []string{"pricing", "discount"}, 1, "pricing discount"},
		{"one term missing", []string{"pricing", "pricing", "pricing"}, 0, ""},
	}
	for _, c := range cases {
		m := api.Meeting{ID: "m1", Title: "Call", Transcript: transcript(c.lines...)}
		results := Search([]api.Meeting{m}, []string{"Pricing", "DISCOUNT"}, SearchOptions{MaxHits: 10})
		got := 0
		if len(results) == 1 {
			got = len(results[0].Hits)
		}
		if got != c.hits {
			t.Errorf("%s: %d hits, want %d", c.name, got, c.hits)
			continue
		}
		if c.hits > 0 && results[0].Hits[0].Text != c.text {
			t.Errorf("%s: passage %q, want %q", c.name, results[0].Hits[0].Text, c.text)
		}
	}
}

func TestSearchScopesAndRanking(t *testing.T) {
	meetings := []api.Meeting{
		{ID: "notes", Title: "Weekly", Date: "2026-11-01T10:00:00Z", Summary: "- pricing discount discussed\n- pricing discount approved"},
		{ID: "title", Title: "Pricing discount review", Date: "2026-10-01T10:00:00Z"},
		{ID: "spoken", Title: "Call", Date: "2026-12-01T10:00:00Z", Transcript: transcript("pricing discount")},
	}
	ids := func(in string) []string {
		var out []string
		for _, r := range Search(meetings, []string{"pricing", "discount"}, SearchOptions{In: in}) {
			out = append(out, r.ID)
		}
		return out
	}
	// A title match outranks a notes match, which outranks a spoken one.
	if got := ids(""); !slices.Equal(got, []string{"title", "notes", "spoken"}) {
		t.Errorf("all fields: %v", got)
	}
	if got := ids("notes"); !slices.Equal(got, []string{"title", "notes"}) {
		t.Errorf("--in notes: %v", got)
	}
	if got := ids("transcript"); !slices.Equal(got, []string{"spoken"}) {
		t.Errorf("--in transcript: %v", got)
	}
	if got := Search(meetings, []string{"   ", ""}, SearchOptions{}); got != nil {
		t.Errorf("empty query returned %v", got)
	}
}

func TestTerms(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"words", []string{"pricing", "discount"}, []string{"pricing", "discount"}},
		{"a quoted argument is one phrase", []string{"pricing discount"}, []string{"pricing discount"}},
		{"a phrase and a word", []string{"next steps", "budget"}, []string{"next steps", "budget"}},
		{"white space is evened out, case is kept", []string{"  Next \t steps\n", " Budget "}, []string{"Next steps", "Budget"}},
		{"a term given twice is kept once", []string{"Pricing", "pricing", "pricing  discount", "Pricing Discount"}, []string{"Pricing", "pricing discount"}},
		{"nothing to look for", []string{"", "   "}, nil},
	}
	for _, c := range cases {
		if got := Terms(c.args); !slices.Equal(got, c.want) {
			t.Errorf("%s: Terms(%q) = %q, want %q", c.name, c.args, got, c.want)
		}
	}
	if IsPhrase("pricing") || !IsPhrase("pricing discount") {
		t.Error("IsPhrase does not tell a word from a phrase")
	}
}

// A phrase matches only where its words follow each other. In a transcript
// that includes from the end of one utterance into the next: speech is cut
// wherever the speaker paused.
func TestSearchPhraseInTranscript(t *testing.T) {
	phrase := []string{"Pricing DISCOUNT"}
	cases := []struct {
		name  string
		terms []string
		lines []string
		hits  int
		text  string
	}{
		{"in one utterance", phrase, []string{"Hi.", "A pricing discount.", "Ok."}, 1, "A pricing discount."},
		{"split between two utterances", phrase, []string{"Hello.", "what about the pricing", "discount for two years", "Bye."}, 1, "what about the pricing discount for two years"},
		{"split over three utterances", []string{"pricing discount policy"}, []string{"the pricing", "discount", "policy is new"}, 1, "the pricing discount policy is new"},
		{"starting in the last utterance of a window", phrase, []string{"x", "y", "the pricing", "discount"}, 1, "the pricing discount"},
		{"with an empty utterance in between", phrase, []string{"the pricing", "", "discount"}, 1, "the pricing discount"},
		{"twice", phrase, []string{"pricing discount", "x", "y", "z", "a pricing", "discount"}, 2, "pricing discount"},
		{"the words apart, which the words alone match", phrase, []string{"What about pricing?", "I agree.", "Then a discount."}, 0, ""},
		{"the words in the other order", phrase, []string{"discount", "pricing"}, 0, ""},
		{"another utterance in between", phrase, []string{"the pricing", "right", "discount"}, 0, ""},
		{"only the first word, at the end", phrase, []string{"the pricing", "is fine"}, 0, ""},
		{"longer than a window", []string{"a b c d"}, []string{"a", "b", "c", "d"}, 0, ""},
		{"a phrase and a word close together", []string{"pricing discount", "renewal"}, []string{"Renewal call.", "the pricing", "discount"}, 1, "Renewal call. the pricing discount"},
		{"a phrase that ends past the window of the word", []string{"pricing discount", "renewal"}, []string{"Renewal call.", "x", "the pricing", "discount"}, 0, ""},
	}
	for _, c := range cases {
		m := api.Meeting{ID: "m1", Title: "Call", Transcript: transcript(c.lines...)}
		results := Search([]api.Meeting{m}, c.terms, SearchOptions{MaxHits: 10})
		got := 0
		if len(results) == 1 {
			got = len(results[0].Hits)
		}
		if got != c.hits {
			t.Errorf("%s: %d hits, want %d", c.name, got, c.hits)
			continue
		}
		if c.hits > 0 && results[0].Hits[0].Text != c.text {
			t.Errorf("%s: passage %q, want %q", c.name, results[0].Hits[0].Text, c.text)
		}
	}
}

func TestSearchPhraseInNotes(t *testing.T) {
	meetings := []api.Meeting{
		{ID: "title", Title: "Pricing Discount review"},
		{ID: "spaced", Title: "Weekly", Notes: "- agreed a pricing \t  discount"},
		{ID: "summary", Title: "Weekly", Summary: "## Decisions\n- the pricing discount is approved"},
		{ID: "reversed", Title: "Weekly", Summary: "- a discount on pricing"},
		{ID: "two lines", Title: "Weekly", Notes: "pricing\ndiscount"},
		{ID: "punctuated", Title: "Weekly", Notes: "pricing, discount"},
	}
	ids := func(terms ...string) []string {
		var out []string
		for _, r := range Search(meetings, terms, SearchOptions{}) {
			out = append(out, r.ID)
		}
		slices.Sort(out)
		return out
	}
	if got := ids("pricing discount"); !slices.Equal(got, []string{"spaced", "summary", "title"}) {
		t.Errorf("the phrase matched %v", got)
	}
	// The words alone also match where they are apart on one line.
	if got := ids("pricing", "discount"); !slices.Equal(got, []string{"punctuated", "reversed", "spaced", "summary", "title"}) {
		t.Errorf("the words matched %v", got)
	}
}

func TestLoadMeetingsAfterOneIsPruned(t *testing.T) {
	st := &Store{dir: t.TempDir()}
	for _, id := range []string{"keep", "prune"} {
		if err := seed(st, api.Meeting{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := st.IDs()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Delete("prune"); err != nil {
		t.Fatal(err)
	}
	got, err := st.loadMeetings(ids, st.Get)
	if err != nil || len(got) != 1 || got[0].ID != "keep" {
		t.Fatalf("read after prune: %+v, %v", got, err)
	}
}

func TestStoreRejectsUnsafeIDs(t *testing.T) {
	t.Setenv("GRANOLA_HOME", filepath.Join(t.TempDir(), "granola"))
	if _, err := Open(); err != ErrNoAccount {
		t.Fatalf("Open with nobody signed in: %v, want ErrNoAccount", err)
	}
	if err := config.SaveCredentials(config.Credentials{AccessToken: "token", Account: "user-1"}); err != nil {
		t.Fatal(err)
	}
	st, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"../escape", "a/b", "", "a.json"} {
		if err := seed(st, api.Meeting{ID: id}); err == nil {
			t.Errorf("a staged write accepted ID %q", id)
		}
	}
}

func TestStagedWriteNeverRecreatesAClearedCopy(t *testing.T) {
	st := &Store{dir: filepath.Join(t.TempDir(), "account")}
	stage, err := st.BeginStage()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Clear(); err != nil {
		t.Fatal(err)
	}
	if err := stage.Put(api.Meeting{ID: "late"}); err == nil {
		t.Error("a staged write succeeded after the copy was cleared")
	}
	if _, err := os.Stat(st.dir); !os.IsNotExist(err) {
		t.Errorf("the cleared copy exists again: %v", err)
	}
}

func TestHeadersLeaveTheBodiesOut(t *testing.T) {
	st := &Store{dir: t.TempDir()}
	full := api.Meeting{ID: "m1", Title: "Call", Date: "2026-11-20T10:00:00Z", WorkspaceID: "w1", Notes: "notes", Summary: "summary", Transcript: transcript("spoken"), TranscriptSynced: true,
		Attendees: []api.Person{{Name: "Sarah"}}}
	if err := seed(st, full); err != nil {
		t.Fatal(err)
	}
	headers, err := st.Headers()
	if err != nil || len(headers) != 1 {
		t.Fatalf("Headers: %+v, %v", headers, err)
	}
	h := headers[0]
	if h.Notes != "" || h.Summary != "" || h.Transcript != nil {
		t.Errorf("a header carried a body: %+v", h)
	}
	if h.ID != "m1" || h.Title != "Call" || h.Date != full.Date || h.WorkspaceID != "w1" || !h.TranscriptSynced || len(h.Attendees) != 1 {
		t.Errorf("a header lost a field: %+v", h)
	}
	if all, err := st.All(); err != nil || len(all) != 1 || all[0].Notes != "notes" || len(all[0].Transcript) != 1 {
		t.Errorf("All: %+v, %v", all, err)
	}
}
