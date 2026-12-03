package foldtree

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// heightRenderer renders each row as Height lines naming the row and
// line, so any off-by-one in the visible window shows up as a mismatch.
type heightRenderer struct{}

func (heightRenderer) RenderRow(row Row, selected bool, _ int, _ string) string {
	lines := make([]string, max(row.Height, 1))
	for i := range lines {
		lines[i] = fmt.Sprintf("%s:%d sel=%v", row.ID, i, selected)
	}
	return strings.Join(lines, "\n")
}

func (heightRenderer) EmptyMessage(string) string { return "empty" }

func randomForest(r *rand.Rand, n int, prefix string, depth int) []Node {
	nodes := make([]Node, n)
	for i := range nodes {
		id := fmt.Sprintf("%s%d", prefix, i)
		nodes[i] = Node{ID: id, Height: 1 + r.Intn(4), Collapsible: true}
		if depth < 2 && r.Intn(2) == 0 {
			nodes[i].Children = randomForest(r, r.Intn(4), id+".", depth+1)
		}
	}
	return nodes
}

// fullRender is the pre-windowing render: every row, then the padding.
func fullRender(tv *TreeView) []string {
	var lines []string
	sel := tv.nav.SelectedIndex()
	for i, row := range tv.nav.Rows() {
		lines = append(lines, strings.Split(heightRenderer{}.RenderRow(row, i == sel, 0, ""), "\n")...)
	}
	for i := 0; i < tv.extraPadding; i++ {
		lines = append(lines, "")
	}
	return lines
}

// Property: the windowed render is exactly the visible slice of a full
// render, for any tree shape, row heights, cursor position and size.
func FuzzRenderWindowMatchesFullRender(f *testing.F) {
	f.Add(int64(1), 10, 5, 3)
	f.Add(int64(7), 40, 2, 0)
	f.Fuzz(func(t *testing.T, seed int64, moves, height, padding int) {
		if height < 1 || height > 60 || moves < 0 || moves > 300 || padding < 0 || padding > 20 {
			t.Skip()
		}
		r := rand.New(rand.NewSource(seed))
		tv := NewTreeView(heightRenderer{})
		tv.SetExtraPadding(padding)
		tv.SetTree(randomForest(r, 1+r.Intn(25), "n", 0))
		m, _ := tv.Update(tea.WindowSizeMsg{Width: 80, Height: height})
		*tv = m.(TreeView)
		keys := []string{"down", "down", "down", "up", "enter", "G", "pgdown", "pgup", "d", "u", "ctrl+e", "ctrl+y"}
		for i := 0; i < moves; i++ {
			k := keys[r.Intn(len(keys))]
			m, _ = tv.Update(keyMsgFor(k))
			*tv = m.(TreeView)
		}

		full := fullRender(tv)
		off := tv.nav.Offset()
		want := make([]string, height)
		for i := range want {
			if off+i < len(full) {
				want[i] = full[off+i]
			}
		}
		if got := strings.Split(tv.render(), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("offset %d height %d:\ngot  %q\nwant %q", off, height, got, want)
		}
	})
}
