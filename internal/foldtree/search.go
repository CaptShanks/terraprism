package foldtree

import "strings"

// FuzzyMatch reports whether every character of query appears in text in
// order (not necessarily consecutively), case-insensitively. E.g. "lmbda"
// matches "lambda", "inst" matches "instance". An empty query always
// matches.
func FuzzyMatch(text, query string) bool {
	text = strings.ToLower(text)
	query = strings.ToLower(query)
	if query == "" {
		return true
	}
	qi := 0
	for i := 0; i < len(text) && qi < len(query); i++ {
		if text[i] == query[qi] {
			qi++
		}
	}
	return qi == len(query)
}

// SubstringMatch reports whether query appears in text as one contiguous
// run, case-insensitively. Stricter than FuzzyMatch: for long search
// text (ARNs, ids) a subsequence match accepts nearly everything.
func SubstringMatch(text, query string) bool {
	return strings.Contains(strings.ToLower(text), strings.ToLower(query))
}
