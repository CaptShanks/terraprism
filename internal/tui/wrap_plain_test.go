package tui

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestWrapPlain(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		in    string
		width int
		want  []string
	}{
		{"fits", "a b c", 10, []string{"a b c"}},
		{"breaks at spaces", "aaa bbb ccc", 7, []string{"aaa bbb", "ccc"}},
		{"hard-breaks a long word", "abcdefghij", 4, []string{"abcd", "efgh", "ij"}},
		{"long word after short one", "ab cdefghij", 4, []string{"ab", "cdef", "ghij"}},
		{"multibyte", "ééééé", 2, []string{"éé", "éé", "é"}},
		{"zero width is a no-op", "abc", 0, []string{"abc"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := wrapPlain(tt.in, tt.width); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("wrapPlain(%q, %d) = %q, want %q", tt.in, tt.width, got, tt.want)
			}
		})
	}
}

// Property: no line exceeds width, and no non-space character is lost.
func FuzzWrapPlain(f *testing.F) {
	f.Add("aaa bbb ccc", 5)
	f.Add(strings.Repeat("x", 300), 7)
	f.Fuzz(func(t *testing.T, s string, width int) {
		if width < 1 || width > 500 || !utf8.ValidString(s) || strings.ContainsAny(s, "\n\t") {
			t.Skip()
		}
		lines := wrapPlain(s, width)
		for _, l := range lines {
			if n := utf8.RuneCountInString(l); n > width {
				t.Fatalf("line %q is %d runes, width %d", l, n, width)
			}
		}
		strip := func(x string) string { return strings.ReplaceAll(x, " ", "") }
		if strip(strings.Join(lines, "")) != strip(s) {
			t.Fatalf("content changed: %q -> %q", s, lines)
		}
	})
}

// BenchmarkWrapLongToken guards the quadratic-wrap regression: a 3KB
// base64-like token, the shape that made building a real state's tree
// take ~250ms.
func BenchmarkWrapLongToken(b *testing.B) {
	token := strings.Repeat("QUJDREVGR0g=", 280)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = wrapPlain(token, 120)
	}
}
