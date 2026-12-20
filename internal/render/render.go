// Package render turns Granola's stored note formats into Markdown.
package render

import (
	"encoding/json"
	"html"
	"regexp"
	"strconv"
	"strings"
)

// node is one element of a note's document tree, in the JSON form the
// ProseMirror editor stores.
type node struct {
	Type    string         `json:"type"`
	Text    string         `json:"text"`
	Content []node         `json:"content"`
	Attrs   map[string]any `json:"attrs"`
	Marks   []mark         `json:"marks"`
}

// mark is a style on a text node: emphasis, code or a link.
type mark struct {
	Type  string         `json:"type"`
	Attrs map[string]any `json:"attrs"`
}

// Content renders a note body that Granola stores either as a ProseMirror
// document or, for some AI summaries, as an HTML string.
func Content(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return ""
		}
		return HTML(s)
	}
	var doc node
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	return doc.document()
}

// document renders the top-level blocks with a blank line between them. A
// block that renders to nothing, such as an empty paragraph, leaves no gap.
func (n node) document() string {
	var blocks []string
	for _, child := range n.Content {
		if text := strings.TrimRight(child.markdown(), "\n "); text != "" {
			blocks = append(blocks, text)
		}
	}
	return strings.Join(blocks, "\n\n")
}

// markdown renders one node. Nodes come in three kinds: leaves that are their
// own text, containers that put their children on separate lines, and the
// rest, which are the run of their inline children. A node this does not
// know is treated as the last kind, so its text is kept.
func (n node) markdown() string {
	switch n.Type {
	case "text":
		return n.styled()
	case "hardBreak":
		return "\n"
	case "horizontalRule":
		return "---"

	case "listItem":
		return n.lines()
	case "bulletList":
		return n.listed(func(int) string { return "- " })
	case "orderedList":
		return n.listed(func(i int) string { return strconv.Itoa(i+1) + ". " })
	case "blockquote":
		return hang(n.lines(), "> ", "> ")

	case "heading":
		return strings.Repeat("#", n.headingLevel()) + " " + n.run()
	case "codeBlock":
		return n.fenced()
	}
	return n.run()
}

// run joins the children end to end, as inline content.
func (n node) run() string {
	var b strings.Builder
	for _, child := range n.Content {
		b.WriteString(child.markdown())
	}
	return b.String()
}

// lines puts each child that renders to something on a line of its own.
func (n node) lines() string {
	var out []string
	for _, child := range n.Content {
		if text := child.markdown(); text != "" {
			out = append(out, text)
		}
	}
	return strings.Join(out, "\n")
}

// listed renders the children as list items. Lines after an item's first are
// indented by the width of its marker, so nested content stays inside it.
func (n node) listed(marker func(index int) string) string {
	items := make([]string, len(n.Content))
	for i, item := range n.Content {
		m := marker(i)
		items[i] = hang(item.markdown(), m, strings.Repeat(" ", len(m)))
	}
	return strings.Join(items, "\n")
}

// hang puts first before the first line of text and rest before every later
// line.
func hang(text, first, rest string) string {
	return first + strings.ReplaceAll(text, "\n", "\n"+rest)
}

// headingLevel reads the level a heading stores. A heading without one, or
// with one outside Markdown's six, is a top-level heading.
func (n node) headingLevel() int {
	if level, ok := n.Attrs["level"].(float64); ok && level >= 1 && level <= 6 {
		return int(level)
	}
	return 1
}

// fenced renders a code block. The fence is made longer than any run of
// backticks in the code, so the code cannot close it.
func (n node) fenced() string {
	code := n.run()
	fence := "```"
	for strings.Contains(code, fence) {
		fence += "`"
	}
	language, _ := n.Attrs["language"].(string)
	return fence + language + "\n" + code + "\n" + fence
}

// emphasis is the Markdown delimiter that goes on both sides of text carrying
// a mark. Editors name bold and italic either way.
var emphasis = map[string]string{
	"bold":   "**",
	"strong": "**",
	"italic": "*",
	"em":     "*",
	"code":   "`",
	"strike": "~~",
}

// styled renders a text node with its marks. Whitespace at either end stays
// outside the delimiters: "** now**" is not bold in Markdown, " **now**" is.
func (n node) styled() string {
	core := strings.TrimSpace(n.Text)
	if core == "" || len(n.Marks) == 0 {
		return n.Text
	}
	start := strings.Index(n.Text, core)
	lead, trail := n.Text[:start], n.Text[start+len(core):]
	for _, m := range n.Marks {
		if delimiter, ok := emphasis[m.Type]; ok {
			core = delimiter + core + delimiter
		} else if href, _ := m.Attrs["href"].(string); m.Type == "link" && href != "" {
			core = "[" + core + "](" + href + ")"
		}
	}
	return lead + core + trail
}

var (
	reHeading   = regexp.MustCompile(`(?i)<h([1-6])[^>]*>`)
	reListItem  = regexp.MustCompile(`(?i)<li[^>]*>`)
	reBlockEnd  = regexp.MustCompile(`(?i)</(p|h[1-6]|ul|ol|div)>`)
	reBreak     = regexp.MustCompile(`(?i)<br\s*/?>`)
	reTag       = regexp.MustCompile(`<[^>]+>`)
	reBlankRuns = regexp.MustCompile(`\n{3,}`)
)

// HTML is a small HTML to Markdown conversion for summaries stored as HTML.
// It keeps headings, list items and paragraph breaks and drops everything
// else.
func HTML(s string) string {
	s = reHeading.ReplaceAllStringFunc(s, func(tag string) string {
		level := int(reHeading.FindStringSubmatch(tag)[1][0] - '0')
		return "\n\n" + strings.Repeat("#", level) + " "
	})
	s = reListItem.ReplaceAllString(s, "\n- ")
	s = reBlockEnd.ReplaceAllString(s, "\n\n")
	s = reBreak.ReplaceAllString(s, "\n")
	s = reTag.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.TrimSpace(reBlankRuns.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}
