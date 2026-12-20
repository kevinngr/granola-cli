package render

import (
	"encoding/json"
	"testing"
)

func TestContentProseMirror(t *testing.T) {
	doc := `{"type":"doc","content":[
	  {"type":"heading","attrs":{"level":2},"content":[{"type":"text","text":"Plan"}]},
	  {"type":"paragraph","content":[{"type":"text","text":"See "},{"type":"text","text":"docs","marks":[{"type":"link","attrs":{"href":"https://example.com"}}]},{"type":"text","text":" now","marks":[{"type":"bold"}]}]},
	  {"type":"bulletList","content":[
	    {"type":"listItem","content":[
	      {"type":"paragraph","content":[{"type":"text","text":"Parent"}]},
	      {"type":"bulletList","content":[{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"Child"}]}]}]}
	    ]}
	  ]},
	  {"type":"orderedList","content":[
	    {"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"One"}]}]},
	    {"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"Two"}]}]}
	  ]},
	  {"type":"paragraph"}
	]}`
	want := "## Plan\n\nSee [docs](https://example.com) **now**\n\n- Parent\n  - Child\n\n1. One\n2. Two"
	if got := Content(json.RawMessage(doc)); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestContentHTMLStringAndEmpty(t *testing.T) {
	raw, _ := json.Marshal("<h3>Decisions</h3><ul><li>Ship &amp; measure</li><li>Hire</li></ul><p>Done</p>")
	want := "### Decisions\n\n- Ship & measure\n- Hire\n\nDone"
	if got := Content(raw); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}
	for _, empty := range []string{"", "null", "42", `{"type":"doc"}`} {
		if got := Content(json.RawMessage(empty)); got != "" {
			t.Errorf("Content(%s) = %q, want empty", empty, got)
		}
	}
}

func TestNestedContentAlignsUnderItsMarkerAndFencesOutgrowTheCode(t *testing.T) {
	doc := `{"type":"doc","content":[
	  {"type":"orderedList","content":[
	    {"type":"listItem","content":[
	      {"type":"paragraph","content":[{"type":"text","text":"One"}]},
	      {"type":"bulletList","content":[{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"Child"}]}]}]}
	    ]}
	  ]},
	  {"type":"codeBlock","attrs":{"language":"md"},"content":[{"type":"text","text":"a\n` + "```" + `\nb"}]}
	]}`
	want := "1. One\n   - Child\n\n````md\na\n```\nb\n````"
	if got := Content(json.RawMessage(doc)); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestEachKindOfNode(t *testing.T) {
	text := func(s string) string { return `{"type":"text","text":"` + s + `"}` }
	para := func(s string) string { return `{"type":"paragraph","content":[` + text(s) + `]}` }
	item := func(content string) string { return `{"type":"listItem","content":[` + content + `]}` }
	cases := []struct {
		name, blocks, want string
	}{
		{"a quote puts each paragraph on a quoted line",
			`{"type":"blockquote","content":[` + para("First") + `,` + para("Second") + `]}`,
			"> First\n> Second"},
		{"a list inside a quote keeps both prefixes",
			`{"type":"blockquote","content":[{"type":"bulletList","content":[` + item(para("A")+`,`+para("B")) + `]}]}`,
			"> - A\n>   B"},
		{"empty containers keep their marker",
			`{"type":"blockquote"},{"type":"horizontalRule"},{"type":"bulletList","content":[{"type":"listItem"}]}`,
			">\n\n---\n\n-"},
		{"a hard break is a line break",
			`{"type":"paragraph","content":[` + text("one") + `,{"type":"hardBreak"},` + text("two") + `]}`,
			"one\ntwo"},
		{"marks nest in order and leave outer whitespace outside",
			`{"type":"paragraph","content":[{"type":"text","text":" both ","marks":[{"type":"bold"},{"type":"italic"}]},{"type":"text","text":"c","marks":[{"type":"code"}]},{"type":"text","text":"s","marks":[{"type":"strike"}]},{"type":"text","text":"e","marks":[{"type":"em"},{"type":"strong"}]}]}`,
			" ***both*** `c`~~s~~***e***"},
		{"a link needs an address, blank text is never wrapped, unknown marks are dropped",
			`{"type":"paragraph","content":[{"type":"text","text":"nolink","marks":[{"type":"link"}]},{"type":"text","text":"   ","marks":[{"type":"bold"}]},{"type":"text","text":"u","marks":[{"type":"underline"}]},{"type":"text","text":"l","marks":[{"type":"bold"},{"type":"link","attrs":{"href":"https://example.com/a"}}]}]}`,
			"nolink   u[**l**](https://example.com/a)"},
		{"a heading without a usable level is a top-level heading",
			`{"type":"heading","content":[` + text("No level") + `]},{"type":"heading","attrs":{"level":9},"content":[` + text("Nine") + `]},{"type":"heading","attrs":{"level":6},"content":[` + text("Six") + `]},{"type":"heading","attrs":{"level":"3"},"content":[` + text("Text level") + `]}`,
			"# No level\n\n# Nine\n\n###### Six\n\n# Text level"},
		{"an unknown node keeps its text",
			`{"type":"callout","content":[` + text("in") + `,` + para("side") + `]},{"type":"mystery"}`,
			"inside"},
		{"a code block with and without a language",
			`{"type":"codeBlock","content":[` + text("x := 1") + `]},{"type":"codeBlock","attrs":{"language":"go"}}`,
			"```\nx := 1\n```\n\n```go\n\n```"},
		{"a wide marker indents by its own width",
			`{"type":"orderedList","content":[` + item(para("1")) + `,` + item(para("2")) + `,` + item(para("3")) + `,` + item(para("4")) + `,` + item(para("5")) + `,` + item(para("6")) + `,` + item(para("7")) + `,` + item(para("8")) + `,` + item(para("9")) + `,` + item(para("ten")+`,`+para("more")+`,{"type":"paragraph"}`) + `]}`,
			"1. 1\n2. 2\n3. 3\n4. 4\n5. 5\n6. 6\n7. 7\n8. 8\n9. 9\n10. ten\n    more"},
		{"trailing space is trimmed, a block of only a break is dropped, blocks nest in an item",
			para("trailing  ") + `,{"type":"paragraph","content":[{"type":"hardBreak"}]},{"type":"bulletList","content":[` + item(`{"type":"blockquote","content":[`+para("q")+`]},{"type":"codeBlock","content":[`+text(`a\nb`)+`]}`) + `]}`,
			"trailing\n\n- > q\n  ```\n  a\n  b\n  ```"},
	}
	for _, c := range cases {
		if got := Content(json.RawMessage(`{"type":"doc","content":[` + c.blocks + `]}`)); got != c.want {
			t.Errorf("%s:\ngot:  %q\nwant: %q", c.name, got, c.want)
		}
	}
	// What is rendered is the root's children, whatever the root is.
	if got := Content(json.RawMessage(para("top-level paragraph"))); got != "top-level paragraph" {
		t.Errorf("a paragraph as the root: %q", got)
	}
	for _, empty := range []string{text("bare text node"), `[1,2]`} {
		if got := Content(json.RawMessage(empty)); got != "" {
			t.Errorf("Content(%s) = %q, want empty", empty, got)
		}
	}
}
