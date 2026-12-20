// Package debug writes diagnostics to stderr when GRANOLA_DEBUG is set.
//
// GRANOLA_DEBUG=1 logs each API request: path, status and duration.
// GRANOLA_DEBUG=2 also logs the start of each response body, which contains
// meeting content. Tokens and sign-in responses are never logged.
package debug

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/kevinngr/granola-cli/internal/output"
)

func level() int {
	raw := strings.TrimSpace(os.Getenv("GRANOLA_DEBUG"))
	if raw == "" {
		return 0
	}
	if n, err := strconv.Atoi(raw); err == nil {
		return n
	}
	return 1
}

// Logf logs at level 1.
func Logf(format string, v ...any) {
	if level() >= 1 {
		fmt.Fprintf(os.Stderr, "[granola] "+format+"\n", v...)
	}
}

// Body logs the first part of a response body at level 2.
func Body(path string, data []byte) {
	if level() < 2 {
		return
	}
	const limit = 2000
	text := string(data)
	if len(text) > limit {
		text = text[:limit] + fmt.Sprintf("… (%d bytes total)", len(data))
	}
	fmt.Fprintf(os.Stderr, "[granola] %s body: %s\n", path, output.TerminalText(text))
}
