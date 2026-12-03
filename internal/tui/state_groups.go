package tui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/CaptShanks/terraprism/internal/foldtree"
	"github.com/CaptShanks/terraprism/internal/tfplan"
)

// stateGroup is one resource-type group in the state explorer.
type stateGroup struct {
	key       string // "aws_iam_role", or "data.aws_partition" for data sources
	addresses []string
	bold      fastStyle // bold, in the group's color: header and addresses
	plain     fastStyle // the group's color, not bold: symbols
	color     lipgloss.TerminalColor
}

// stateGroupColors are the colors groups cycle through, so neighboring
// groups always differ. Red, green and magenta are left out: they mean
// destroy, create and replace here and in the plan view, and tainted/
// deposed resources keep those warning colors.
//
// A function, not a package variable: the theme colors are assigned
// when the theme is applied, after package variables are initialized.
func stateGroupColors() []lipgloss.TerminalColor {
	return []lipgloss.TerminalColor{headerColor, readColor, updateColor}
}

// stateGroupKey is the type a resource is grouped under.
func stateGroupKey(isData bool, typ string) string {
	if isData {
		return "data." + typ
	}
	return typ
}

// buildStateGroups builds one node per resource type, holding that
// type's resources in their current sort order. Groups are ordered by
// type name, managed resources before data sources.
func (m *Model) buildStateGroups(displayed []int) []foldtree.Node {
	byKey := map[string][]int{}
	var keys []string
	for _, idx := range displayed {
		r := m.plan.Resources[idx]
		k := stateGroupKey(r.IsDataSource, r.Type)
		if _, ok := byKey[k]; !ok {
			keys = append(keys, k)
		}
		byKey[k] = append(byKey[k], idx)
	}
	sort.Slice(keys, func(i, j int) bool {
		di, dj := strings.HasPrefix(keys[i], "data."), strings.HasPrefix(keys[j], "data.")
		if di != dj {
			return !di
		}
		return keys[i] < keys[j]
	})

	roots := make([]foldtree.Node, 0, len(keys))
	colors := stateGroupColors()
	for i, k := range keys {
		c := colors[i%len(colors)]
		g := &stateGroup{
			key:   k,
			color: c,
			bold:  newFastStyle(lipgloss.NewStyle().Bold(true).Foreground(c)),
			plain: newFastStyle(lipgloss.NewStyle().Foreground(c)),
		}
		children := make([]foldtree.Node, 0, len(byKey[k]))
		for _, idx := range byKey[k] {
			r := m.plan.Resources[idx]
			g.addresses = append(g.addresses, r.Address)
			children = append(children, m.buildResourceNodeAt(r, 1, g))
		}
		roots = append(roots, foldtree.Node{
			ID:          stateGroupID(k),
			Height:      1,
			Collapsible: true,
			Payload:     rowInfo{kind: rowStateGroup, group: g},
			Children:    children,
		})
	}
	return roots
}

// stateGroupID is a group row's ID. "type:" can't begin a resource
// address, so it never collides with one.
func stateGroupID(key string) string { return "type:" + key }

// renderStateGroupLine renders a group header: fold indicator, the type
// in the group's color, and how many resources it holds (and how many
// of them are selected).
func (m Model) renderStateGroupLine(g *stateGroup, expanded, selected bool, width int) string {
	indicator, plainIndicator := collapsedIndicator, "▶"
	if expanded {
		indicator, plainIndicator = expandedIndicator, "▼"
	}
	count := fmt.Sprintf(" (%d)", len(g.addresses))
	if m.stateShared != nil {
		n := 0
		for _, a := range g.addresses {
			if m.stateShared.marks[a] {
				n++
			}
		}
		if n > 0 {
			count = fmt.Sprintf(" (%d, %d selected)", len(g.addresses), n)
		}
	}
	if selected {
		line := plainIndicator + " " + g.key + count
		if pad := width - lipgloss.Width(line); width > 0 && pad > 0 {
			line += strings.Repeat(" ", pad)
		}
		return lipgloss.NewStyle().Background(selectedBg).Foreground(g.color).Bold(true).Render(line)
	}
	return indicator + " " + g.bold.Render(g.key) + fastMuted.Render(count)
}

// stateFilterOptions are what `f` can narrow the state explorer to. They
// reuse tfplan.Action values as keys -- the same ones that pick each
// row's look (see stateLook) -- so the plan view's filter picker and
// filtering work unchanged.
var stateFilterOptions = []tfplan.Action{
	tfplan.ActionNoOp,    // managed resource, nothing pending
	tfplan.ActionRead,    // data source
	tfplan.ActionReplace, // tainted
	tfplan.ActionDelete,  // deposed
}

// stateFilterKey is the stateFilterOptions entry r falls under.
func stateFilterKey(r tfplan.Resource) tfplan.Action {
	switch {
	case r.DeposedKey != "":
		return tfplan.ActionDelete
	case r.Tainted:
		return tfplan.ActionReplace
	case r.IsDataSource:
		return tfplan.ActionRead
	default:
		return tfplan.ActionNoOp
	}
}

func stateFilterLabel(a tfplan.Action) string {
	switch a {
	case tfplan.ActionNoOp:
		return "managed resources"
	case tfplan.ActionRead:
		return "data sources"
	case tfplan.ActionReplace:
		return "tainted (replaced on next apply)"
	case tfplan.ActionDelete:
		return "deposed (destroyed on next apply)"
	}
	return string(a)
}

func newStateFilterPicker() foldtree.Picker[tfplan.Action] {
	p := foldtree.NewPicker(stateFilterOptions, func(a tfplan.Action) string {
		switch a {
		case tfplan.ActionNoOp:
			return lipgloss.NewStyle().Bold(true).Foreground(textColor).Render(stateFilterLabel(a))
		default:
			return GetResourceStyle(string(a)).Render(stateFilterLabel(a))
		}
	})
	p.Multi = true
	return *p
}

// jumpGroup moves the cursor to the next (dir=+1) or previous (dir=-1)
// type group header, staying put at either end.
func (m *Model) jumpGroup(dir int) {
	nav := m.treeView.State()
	rows := nav.Rows()
	for i := nav.SelectedIndex() + dir; i >= 0 && i < len(rows); i += dir {
		if info, ok := rows[i].Payload.(rowInfo); ok && info.kind == rowStateGroup {
			nav.SelectIndex(i)
			m.treeView.Refresh()
			return
		}
	}
}
