package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aymanbagabas/go-osc52/v2"
	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/CaptShanks/terraprism/internal/foldtree"
	"github.com/CaptShanks/terraprism/internal/runner"
	"github.com/CaptShanks/terraprism/internal/tfplan"
)

// StateModel is the interactive state explorer behind `terraprism state
// list|show|rm`. It reads the whole state with a single `show -json`
// and renders it through the same foldable tree Model the plan view
// uses (in state mode), adding only what's specific to state: marking
// resources, running `state rm`/`taint`/`untaint` on them, and
// reloading afterwards.
type StateModel struct {
	view   Model
	shared *stateShared

	tfCmd runner.TFCommand
	args  runner.StateArgs

	spinner spinner.Model

	// addrSet holds every loaded resource address, for mapping a selected
	// tree row (whose ID is "<address>#<path>" for attribute rows) back to
	// the resource it belongs to.
	addrSet map[string]bool

	loading bool
	loadErr error

	// markAnchor is the last address toggled with space, the anchor for
	// Ctrl+Space range marking.
	markAnchor string

	confirmOp      runner.StateOp // "" when no confirmation is pending
	confirmTargets []string

	running    bool
	runningCmd string

	flash    string
	flashErr bool
	flashSeq int

	// logLines accumulates every state command run this session and its
	// output, shown in the output pane ('o').
	logLines []string
}

// NewStateModel creates the state explorer. args are the user's extra
// arguments after `state list|show|rm`: flags (e.g. -state=<path>) are
// passed to the mutating commands, and addresses narrow what's shown the
// way `terraform state list <address>` does. Nothing runs until Init.
func NewStateModel(tfCmd runner.TFCommand, args []string, version string) StateModel {
	shared := &stateShared{marks: make(map[string]bool)}
	return StateModel{
		view:    newStateViewModel(version, shared),
		shared:  shared,
		tfCmd:   tfCmd,
		args:    runner.ParseStateArgs(args),
		spinner: spinner.New(spinner.WithSpinner(spinner.Dot)),
		addrSet: make(map[string]bool),
		loading: true,
	}
}

// stateLoadedMsg carries the result of one `show -json` run.
type stateLoadedMsg struct {
	state *tfplan.State
	err   error
}

// stateOpDoneMsg carries the result of one `state rm`/`taint`/`untaint`.
type stateOpDoneMsg struct {
	op      runner.StateOp
	targets []string
	result  runner.StateOpResult
	err     error
}

// stateFlashClearMsg clears the flash message it was scheduled for (seq
// guards against clearing a newer message).
type stateFlashClearMsg struct{ seq int }

// Init starts loading the state (and the update check).
func (m StateModel) Init() tea.Cmd {
	return tea.Batch(m.view.Init(), m.loadCmd(), m.spinner.Tick)
}

func (m StateModel) loadCmd() tea.Cmd {
	tfCmd, args := m.tfCmd, m.args
	return func() tea.Msg {
		st, err := runner.ShowState(context.Background(), tfCmd, "", args)
		return stateLoadedMsg{state: st, err: err}
	}
}

func (m StateModel) opCmd(op runner.StateOp, targets []string) tea.Cmd {
	tfCmd, args := m.tfCmd, m.args
	return func() tea.Msg {
		res, err := runner.RunStateOp(context.Background(), tfCmd, "", args, op, targets)
		return stateOpDoneMsg{op: op, targets: targets, result: res, err: err}
	}
}

// Update handles messages.
func (m StateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case stateLoadedMsg:
		return m.handleLoaded(msg)

	case stateOpDoneMsg:
		return m.handleOpDone(msg)

	case stateFlashClearMsg:
		if msg.seq == m.flashSeq {
			m.flash = ""
		}
		return m, nil

	case spinner.TickMsg:
		if !m.loading && !m.running {
			return m, nil
		}
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	return m.delegate(msg)
}

func (m StateModel) delegate(msg tea.Msg) (tea.Model, tea.Cmd) {
	nv, cmd := m.view.Update(msg)
	m.view = nv.(Model)
	return m, cmd
}

func (m StateModel) handleLoaded(msg stateLoadedMsg) (tea.Model, tea.Cmd) {
	m.loading = false
	if msg.err != nil {
		m.loadErr = msg.err
		m.shared.loadFailed = true
		m.appendLog("$ "+m.showCmdLine(), msg.err.Error(), "")
		m.view.treeView.Refresh()
		return m, nil
	}
	m.loadErr = nil
	m.shared.loadFailed = false
	firstLoad := !m.shared.loaded
	m.shared.loaded = true
	m.shared.version = msg.state.TerraformVersion

	resources := msg.state.Resources
	if len(m.args.Filters) > 0 {
		var kept []tfplan.Resource
		for _, r := range resources {
			for _, f := range m.args.Filters {
				if tfplan.MatchesAddressFilter(r.Address, f) {
					kept = append(kept, r)
					break
				}
			}
		}
		resources = kept
	}

	m.addrSet = make(map[string]bool, len(resources))
	for _, r := range resources {
		m.addrSet[r.Address] = true
	}
	for addr := range m.shared.marks {
		if !m.addrSet[addr] {
			delete(m.shared.marks, addr)
		}
	}

	m.view.setStateResources(resources)
	// `terraprism state show <address>` names one resource: open it.
	if firstLoad && len(resources) == 1 {
		m.view.treeView.State().SetCollapsed(resources[0].Address, false)
		m.view.treeView.Refresh()
	}
	return m, nil
}

func (m StateModel) handleOpDone(msg stateOpDoneMsg) (tea.Model, tea.Cmd) {
	m.running = false
	m.runningCmd = ""
	for _, step := range msg.result.Steps {
		m.appendLog("$ " + step.CmdLine)
		if out := strings.TrimRight(step.Output, "\n"); out != "" {
			m.appendLog(strings.Split(out, "\n")...)
		}
	}
	if msg.err != nil {
		m.appendLog("error: " + msg.err.Error())
	}
	m.appendLog("")

	if msg.err != nil {
		m.setFlash(fmt.Sprintf("✗ %s failed: %v (o: output)", opVerb(msg.op), msg.err), true)
	} else {
		m.setFlash("✓ "+opPastTense(msg.op, len(msg.targets)), false)
		for _, t := range msg.targets {
			delete(m.shared.marks, t)
		}
		m.view.treeView.Refresh()
	}

	// Reload either way: a partial failure may still have changed state.
	m.loading = true
	return m, tea.Batch(m.loadCmd(), m.spinner.Tick, m.flashClearCmd(msg.err != nil))
}

func (m *StateModel) appendLog(lines ...string) {
	m.logLines = append(m.logLines, lines...)
	m.view.planOutput = strings.Join(m.logLines, "\n")
	m.view.outputPane.SetLines(m.logLines)
}

func (m *StateModel) setFlash(msg string, isErr bool) {
	m.flashSeq++
	m.flash = msg
	m.flashErr = isErr
}

func (m StateModel) flashClearCmd(isErr bool) tea.Cmd {
	d := 4 * time.Second
	if isErr {
		d = 12 * time.Second
	}
	seq := m.flashSeq
	return tea.Tick(d, func(time.Time) tea.Msg { return stateFlashClearMsg{seq: seq} })
}

// treeOwnsKeys reports whether a picker or search box currently has
// focus, in which case every key belongs to it.
func (m StateModel) treeOwnsKeys() bool {
	v := m.view
	return v.filtering || v.sorting || v.treeView.SearchActive() ||
		(v.outputPane.Visible() && v.outputPane.SearchActive())
}

func (m StateModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.treeOwnsKeys() {
		return m.delegate(msg)
	}
	key := msg.String()

	if m.confirmOp != "" {
		op, targets := m.confirmOp, m.confirmTargets
		m.confirmOp, m.confirmTargets = "", nil
		if key != "y" {
			return m, nil // any other key cancels
		}
		m.running = true
		m.runningCmd = describeOp(m.tfCmd, op, targets)
		m.flash = ""
		return m, tea.Batch(m.opCmd(op, targets), m.spinner.Tick)
	}

	switch key {
	case "q", "ctrl+c":
		// A running state command holds the state lock; quitting would
		// orphan it mid-write.
		if m.running {
			return m, nil
		}
		return m, tea.Quit

	case " ":
		if addr := m.currentAddress(); addr != "" {
			if m.shared.marks[addr] {
				delete(m.shared.marks, addr)
			} else {
				m.shared.marks[addr] = true
			}
			m.markAnchor = addr
			m.view.treeView.Refresh() // the mark is drawn by RenderRow
		}
		return m, nil

	// Ctrl+Space arrives as any of these depending on the terminal.
	case "ctrl+@", "ctrl+space", "ctrl+ ":
		m.markRange()
		return m, nil

	case "esc":
		if len(m.shared.marks) > 0 {
			for k := range m.shared.marks {
				delete(m.shared.marks, k)
			}
			m.view.treeView.Refresh()
			return m, nil
		}
		return m.delegate(msg)

	case "D":
		return m.askConfirm(runner.StateOpRemove)
	case "T":
		return m.askConfirm(runner.StateOpTaint)
	case "U":
		return m.askConfirm(runner.StateOpUntaint)

	case "r":
		if m.loading || m.running {
			return m, nil
		}
		m.loading = true
		return m, tea.Batch(m.loadCmd(), m.spinner.Tick)

	case "y":
		targets := m.targets()
		if len(targets) == 0 {
			return m, nil
		}
		copyToClipboard(strings.Join(targets, "\n"))
		m.setFlash(fmt.Sprintf("✓ Copied %s", countNoun(len(targets), "address", "addresses")), false)
		return m, m.flashClearCmd(false)

	case "Y":
		r, ok := m.currentResource()
		if !ok {
			return m, nil
		}
		b, err := json.MarshalIndent(resourceValues(r, m.view.revealSensitive), "", "  ")
		if err != nil {
			m.setFlash("✗ Copy failed: "+err.Error(), true)
			return m, m.flashClearCmd(true)
		}
		copyToClipboard(string(b))
		note := " (secrets redacted; x reveals)"
		if m.view.revealSensitive {
			note = " (including secrets)"
		}
		m.setFlash("✓ Copied "+r.Address+" as JSON"+note, false)
		return m, m.flashClearCmd(false)
	}

	return m.delegate(msg)
}

// markRange marks every displayed resource between the mark anchor (the
// last one toggled with space) and the cursor, inclusive, in on-screen
// order. With no anchor on screen, it marks just the cursor's resource
// and makes it the anchor.
func (m *StateModel) markRange() {
	cur := m.currentAddress()
	if cur == "" {
		return
	}
	var order []string
	for _, r := range m.view.treeView.State().Rows() {
		if r.Depth == 0 {
			order = append(order, r.ID)
		}
	}
	anchorIdx, curIdx := -1, -1
	for i, a := range order {
		if a == m.markAnchor {
			anchorIdx = i
		}
		if a == cur {
			curIdx = i
		}
	}
	if anchorIdx < 0 {
		anchorIdx = curIdx
		m.markAnchor = cur
	}
	lo, hi := anchorIdx, curIdx
	if lo > hi {
		lo, hi = hi, lo
	}
	for _, a := range order[lo : hi+1] {
		m.shared.marks[a] = true
	}
	m.view.treeView.Refresh()
}

// askConfirm opens the confirmation prompt for op on the current
// targets, after dropping targets the op can't apply to.
func (m StateModel) askConfirm(op runner.StateOp) (tea.Model, tea.Cmd) {
	if m.loading || m.running || !m.shared.loaded {
		return m, nil
	}
	targets := m.targets()
	byAddr := m.resourcesByAddress()
	var eligible []string
	for _, t := range targets {
		r := byAddr[t]
		switch op {
		case runner.StateOpTaint:
			if r.IsDataSource || r.Tainted {
				continue
			}
		case runner.StateOpUntaint:
			if !r.Tainted {
				continue
			}
		}
		eligible = append(eligible, t)
	}
	if len(eligible) == 0 {
		var why string
		switch op {
		case runner.StateOpTaint:
			why = "Nothing to taint: already tainted, or a data source"
		case runner.StateOpUntaint:
			why = "Nothing to untaint: not tainted"
		default:
			why = "Nothing selected"
		}
		m.setFlash(why, false)
		return m, m.flashClearCmd(false)
	}
	m.confirmOp = op
	m.confirmTargets = eligible
	return m, nil
}

// currentAddress returns the address of the resource the cursor is on
// (or inside), or "" when there is none.
func (m StateModel) currentAddress() string {
	id, ok := m.view.treeView.State().SelectedID()
	if !ok {
		return ""
	}
	return resolveResourceAddress(id, m.addrSet)
}

// resolveResourceAddress maps a tree row ID back to the resource it
// belongs to. Attribute row IDs are "<address>#<path>...", but an
// address can itself contain '#' (inside a for_each key), so the
// address is the longest '#'-delimited prefix that's a known address,
// not simply everything before the first '#'.
func resolveResourceAddress(id string, addrSet map[string]bool) string {
	if addrSet[id] {
		return id
	}
	best := ""
	for i := 0; i < len(id); i++ {
		if id[i] == '#' && addrSet[id[:i]] {
			best = id[:i]
		}
	}
	return best
}

func (m StateModel) currentResource() (tfplan.Resource, bool) {
	addr := m.currentAddress()
	if addr == "" {
		return tfplan.Resource{}, false
	}
	r, ok := m.resourcesByAddress()[addr]
	return r, ok
}

func (m StateModel) resourcesByAddress() map[string]tfplan.Resource {
	out := make(map[string]tfplan.Resource, len(m.view.plan.Resources))
	for _, r := range m.view.plan.Resources {
		out[r.Address] = r
	}
	return out
}

// targets returns the marked addresses in state order, or the resource
// under the cursor when nothing is marked.
func (m StateModel) targets() []string {
	if len(m.shared.marks) > 0 {
		var out []string
		for _, r := range m.view.plan.Resources {
			if m.shared.marks[r.Address] {
				out = append(out, r.Address)
			}
		}
		return out
	}
	if addr := m.currentAddress(); addr != "" {
		return []string{addr}
	}
	return nil
}

func (m StateModel) showCmdLine() string {
	return strings.Join(append([]string{string(m.tfCmd)}, runner.ShowStateArgs(m.args)...), " ")
}

// View renders the explorer.
func (m StateModel) View() string {
	v := m.view
	v.stateStatus = m.statusLine()
	return v.View()
}

// statusLine renders the one-line status shown under the summary.
func (m StateModel) statusLine() string {
	width := m.view.bannerWidth()
	fit := func(s string) string { return truncateRunes(s, width) }

	switch {
	case m.confirmOp != "":
		style := lipgloss.NewStyle().Background(destroyColor).Foreground(textColor).Bold(true).Padding(0, 1)
		return style.Render(fit(confirmText(m.confirmOp, m.confirmTargets)))
	case m.running:
		style := lipgloss.NewStyle().Foreground(updateColor).Bold(true)
		return style.Render(fit(m.spinner.View() + "Running " + m.runningCmd + " (quit disabled until it finishes)"))
	case m.loading:
		style := lipgloss.NewStyle().Foreground(updateColor)
		return style.Render(fit(m.spinner.View() + "Reading state: " + m.showCmdLine()))
	case m.flash != "":
		color := createColor
		if m.flashErr {
			color = destroyColor
		}
		return lipgloss.NewStyle().Foreground(color).Render(fit(m.flash))
	case m.loadErr != nil:
		msg := "✗ Couldn't read state: " + firstLine(m.loadErr) + " • r: retry • o: details • q: quit"
		return lipgloss.NewStyle().Foreground(destroyColor).Render(fit(msg))
	}
	return ""
}

// firstLine returns the most informative single line of err: the first
// line of terraform's own stderr when there is one (that's where the
// actual reason is, e.g. "Error: Backend initialization required"),
// otherwise the error's first line.
func firstLine(err error) string {
	var showErr *runner.ShowError
	if errors.As(err, &showErr) {
		for _, l := range strings.Split(string(showErr.Stderr), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				return l
			}
		}
	}
	return strings.SplitN(strings.TrimSpace(err.Error()), "\n", 2)[0]
}

func confirmText(op runner.StateOp, targets []string) string {
	what := countNoun(len(targets), "resource", "resources")
	list := strings.Join(targets, ", ")
	if len(targets) > 3 {
		list = strings.Join(targets[:2], ", ") + fmt.Sprintf(", +%d more", len(targets)-2)
	}
	var action string
	switch op {
	case runner.StateOpRemove:
		action = fmt.Sprintf("⚠ Remove %s from state (real infrastructure is NOT destroyed)", what)
	case runner.StateOpTaint:
		action = fmt.Sprintf("⚠ Taint %s (forces replacement on next apply)", what)
	case runner.StateOpUntaint:
		action = fmt.Sprintf("Untaint %s", what)
	}
	return action + ": " + list + " • y: confirm • any key: cancel"
}

func describeOp(tfCmd runner.TFCommand, op runner.StateOp, targets []string) string {
	sub := string(op)
	if op == runner.StateOpRemove {
		sub = "state rm"
	}
	return fmt.Sprintf("%s %s %s", tfCmd, sub, strings.Join(targets, " "))
}

func opVerb(op runner.StateOp) string {
	if op == runner.StateOpRemove {
		return "state rm"
	}
	return string(op)
}

func opPastTense(op runner.StateOp, n int) string {
	what := countNoun(n, "resource", "resources")
	switch op {
	case runner.StateOpRemove:
		return "Removed " + what + " from state"
	case runner.StateOpTaint:
		return "Tainted " + what
	default:
		return "Untainted " + what
	}
}

func countNoun(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return fmt.Sprintf("%d %s", n, plural)
}

// truncateRunes shortens s to at most width runes, ending in "…" when cut.
func truncateRunes(s string, width int) string {
	if width <= 0 || utf8.RuneCountInString(s) <= width {
		return s
	}
	r := []rune(s)
	return string(r[:width-1]) + "…"
}

// copyToClipboard copies text via an OSC 52 escape sequence, which works
// over SSH and inside tmux, written to stderr so it doesn't interleave
// with Bubble Tea's own stdout rendering.
func copyToClipboard(text string) {
	seq := osc52.New(text)
	if os.Getenv("TMUX") != "" {
		seq = seq.Tmux()
	}
	fmt.Fprint(os.Stderr, seq)
}

// resourceValues rebuilds r's attribute values as plain JSON-encodable
// data, for copying. Sensitive values are replaced with a placeholder
// unless reveal is set.
func resourceValues(r tfplan.Resource, reveal bool) map[string]any {
	out := make(map[string]any, len(r.Attributes))
	for _, a := range r.Attributes {
		out[a.Name] = attributeValue(a, reveal)
	}
	return out
}

func attributeValue(a tfplan.Attribute, reveal bool) any {
	if a.Sensitive {
		if !reveal {
			return "(sensitive value)"
		}
		return a.New
	}
	switch {
	case a.Kind == tfplan.KindMap && len(a.Children) > 0:
		m := make(map[string]any, len(a.Children))
		for _, c := range a.Children {
			m[c.Name] = attributeValue(c, reveal)
		}
		return m
	case a.Kind == tfplan.KindList && len(a.Children) > 0:
		l := make([]any, len(a.Children))
		for i, c := range a.Children {
			l[i] = attributeValue(c, reveal)
		}
		return l
	case a.Kind == tfplan.KindMap && a.New == nil:
		return map[string]any{}
	case a.Kind == tfplan.KindList && a.New == nil:
		return []any{}
	}
	return a.New
}

// --- state-mode rendering on the shared tree Model ---

// stateValueStyle picks a state value's color by type.
func stateValueStyle(v any) fastStyle {
	switch v.(type) {
	case nil:
		return fastMuted
	case string:
		return fastStateString
	default:
		return fastStateScalar
	}
}

// renderStateKeyValue renders "name = value" for a state attribute,
// colored by type rather than by diff action.
func renderStateKeyValue(attr tfplan.Attribute, keyed bool) string {
	var value string
	if attr.Sensitive {
		value = fastSensitive.Render("(sensitive value)")
	} else {
		value = stateValueStyle(attr.New).Render(renderScalarText(attr.New))
	}
	if !keyed {
		return value
	}
	return fastAttrName.Render(attr.Name) + " = " + value
}

// stateResourceID returns r's "id" attribute value, if it has a
// non-sensitive string one.
func stateResourceID(r tfplan.Resource) string {
	for _, a := range r.Attributes {
		if a.Name == "id" && !a.Sensitive {
			if s, ok := a.New.(string); ok {
				return s
			}
		}
	}
	return ""
}

// renderStateResourceLine renders a resource's row in state mode:
// fold indicator, mark, address (module path muted), its id, and
// tainted/deposed badges.
func (m Model) renderStateResourceLine(r tfplan.Resource, expanded, selected bool, width int, searchQuery string) string {
	indicator, plainIndicator := collapsedIndicator, "▶"
	if expanded {
		indicator, plainIndicator = expandedIndicator, "▼"
	}
	marked := m.stateShared != nil && m.stateShared.marks[r.Address]
	mark, plainMark := " ", " "
	if marked {
		mark, plainMark = fastCreate.Render("●"), "●"
	}

	var badges, plainBadges string
	if r.Tainted {
		badges += " " + lipgloss.NewStyle().Foreground(destroyColor).Bold(true).Render("tainted")
		plainBadges += " tainted"
	}
	if r.DeposedKey != "" {
		badges += " " + lipgloss.NewStyle().Foreground(updateColor).Render("deposed "+r.DeposedKey)
		plainBadges += " deposed " + r.DeposedKey
	}
	id := truncateRunes(stateResourceID(r), 48)
	plainID := ""
	if id != "" {
		plainID = "  " + id
	}

	if selected {
		line := plainIndicator + " " + plainMark + " " + r.Address + plainBadges + plainID
		if pad := width - utf8.RuneCountInString(line); width > 0 && pad > 0 {
			line += strings.Repeat(" ", pad)
		}
		return lipgloss.NewStyle().Background(selectedBg).Foreground(textColor).Bold(true).Render(line)
	}

	var address string
	if searchQuery != "" {
		address = highlightMatch(r.Address, searchQuery)
	} else {
		address = styledStateAddress(r)
	}
	line := indicator + " " + mark + " " + address + badges
	if id != "" {
		line += fastMuted.Render(plainID)
	}
	return line
}

// styledStateAddress mutes the module path and colors the rest of the
// address by provider family, so resources of the same kind group
// visually and the module nesting doesn't drown out the resource name.
func styledStateAddress(r tfplan.Resource) string {
	addr := r.Address
	prefix := ""
	if r.ModuleAddress != "" && strings.HasPrefix(addr, r.ModuleAddress+".") {
		prefix = r.ModuleAddress + "."
		addr = addr[len(prefix):]
	}
	var style lipgloss.Style
	t := r.Type
	switch {
	case r.IsDataSource:
		style = lipgloss.NewStyle().Foreground(readColor)
	case strings.HasPrefix(t, "aws_"):
		style = lipgloss.NewStyle().Foreground(headerColor)
	case strings.HasPrefix(t, "google_"):
		style = lipgloss.NewStyle().Foreground(createColor)
	case strings.HasPrefix(t, "azurerm_"), strings.HasPrefix(t, "azuread_"):
		style = lipgloss.NewStyle().Foreground(replaceColor)
	case strings.HasPrefix(t, "kubernetes_"), strings.HasPrefix(t, "helm_"):
		style = lipgloss.NewStyle().Foreground(updateColor)
	default:
		style = lipgloss.NewStyle().Foreground(textColor)
	}
	return fastMuted.Render(prefix) + style.Render(addr)
}

// viewStateHeader renders the state-mode title, summary, and status line.
func (m Model) viewStateHeader() string {
	var b strings.Builder
	b.WriteString(headerStyle.Render("🔺 Terra-Prism - State Explorer"))
	b.WriteString("\n")

	num := func(n int, c lipgloss.Color) string {
		return lipgloss.NewStyle().Foreground(c).Bold(true).Render(fmt.Sprintf("%d", n))
	}
	// The summary's usual bottom margin is replaced by the status line,
	// keeping the header the same height as the plan view's.
	summaryLine := summaryStyle.UnsetMarginBottom()
	if m.stateShared == nil || !m.stateShared.loaded {
		b.WriteString(summaryLine.Render(fastMuted.Render("  reading state…")))
		b.WriteString("\n")
		b.WriteString(m.stateStatus)
		b.WriteString("\n\n")
		return b.String()
	}
	st := tfplan.State{Resources: m.plan.Resources}
	parts := []string{num(len(st.Resources), headerColor) + " resources"}
	if n := st.DataSourceCount(); n > 0 {
		parts = append(parts, num(n, readColor)+" data sources")
	}
	if n := st.ModuleCount(); n > 0 {
		parts = append(parts, num(n, textColor)+" modules")
	}
	if n := st.TaintedCount(); n > 0 {
		parts = append(parts, num(n, destroyColor)+" tainted")
	}
	if m.stateShared != nil {
		if n := len(m.stateShared.marks); n > 0 {
			parts = append(parts, num(n, createColor)+" marked")
		}
	}
	summary := "  " + strings.Join(parts, fastMuted.Render(" · "))
	if m.stateShared != nil && m.stateShared.version != "" {
		summary += fastMuted.Render("   (written by v" + m.stateShared.version + ")")
	}
	b.WriteString(summaryLine.Render(summary))
	b.WriteString("\n")
	b.WriteString(m.stateStatus)
	b.WriteString("\n\n")
	return b.String()
}

// viewStateHelpFooter returns the state-mode key help, picking the
// longest variant that fits.
func (m Model) viewStateHelpFooter(maxWidth int, sensitiveHint string) string {
	outputHint := ""
	if m.planOutput != "" {
		outputHint = " • o: output"
	}
	markHint := ""
	if m.stateShared != nil && len(m.stateShared.marks) > 0 {
		markHint = fmt.Sprintf("%d marked (Esc: clear) • ", len(m.stateShared.marks))
	}
	options := []string{
		markHint + "j/k: nav • l/h: fold • /: search (addresses, ids) • space/Ctrl+Space: mark/range • D: state rm • T/U: taint/untaint • y/Y: copy address/JSON • r: reload • s: sort • " + sensitiveHint + outputHint + " • q: quit",
		markHint + "j/k nav • l/h fold • / search • space mark • D rm • T/U taint • y/Y copy • r reload • s sort • x secrets" + outputHint + " • q",
		markHint + "j/k • l/h • / • space mark • D rm • T/U taint • y copy • q",
		"j/k • / • space • D/T/U • q",
	}
	for _, o := range options {
		if lipgloss.Width(o) <= maxWidth {
			return o
		}
	}
	return options[len(options)-1]
}

// stateSortOrderLabel is sortOrderLabel for state mode.
func stateSortOrderLabel(opt SortOrder) string {
	switch opt {
	case SortDefault:
		return "default (state order)"
	case SortByModule:
		return "by module"
	default:
		return sortOrderLabel(opt)
	}
}

// stateSortOrderHint is sortOrderHint for state mode.
func stateSortOrderHint(opt SortOrder) string {
	switch opt {
	case SortDefault:
		return "— root module first, then child modules"
	case SortByModule:
		return "— group by module, then by address"
	default:
		return sortOrderHint(opt)
	}
}

// Compile-time check that StateModel stays a tea.Model and the shared
// tree Model stays a valid renderer.
var (
	_ tea.Model            = StateModel{}
	_ foldtree.RowRenderer = Model{}
)
