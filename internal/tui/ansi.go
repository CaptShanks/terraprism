package tui

import "regexp"

// ansiEscape matches common ANSI escape sequences (SGR, CSI, etc.)
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)

// stripANSI removes ANSI escape sequences, for measuring or asserting on
// the plain text of a rendered string.
func stripANSI(s string) string {
	return ansiEscape.ReplaceAllString(s, "")
}
