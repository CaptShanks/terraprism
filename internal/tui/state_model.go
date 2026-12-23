package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aymanbagabas/go-osc52/v2"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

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
	confirmMoves   []runner.StateMove // for confirmOp == StateOpMove

	// moving is true while the 'M' destination prompt is open, for
	// moveSources (one resource: its new address; several: the module
	// to move them into).
	moving      bool
	moveSources []string
	moveInput   textinput.Model

	running    bool
	runningCmd string

	flash    string
	flashErr bool
	flashSeq int

	// logLines accumulates every state command run this session and its
	// output, shown in the output pane ('o').
	logLines []string

	// showHelp is true while the full key reference ('?') is open;
	// helpOffset is how far it's scrolled.
	showHelp   bool
	helpOffset int
}

// NewStateModel creates the state explorer. args are the user's extra
// arguments after `state list|show|rm`: flags (e.g. -state=<path>) are
// passed to the mutating commands, and addresses narrow what's shown the
// way `terraform state list <address>` does. Nothing runs until Init.
func NewStateModel(tfCmd runner.TFCommand, args []string, version string) StateModel {
	shared := &stateShared{marks: make(map[string]bool)}
	m := StateModel{
		view:    newStateViewModel(version, shared),
		shared:  shared,
		tfCmd:   tfCmd,
		args:    runner.ParseStateArgs(args),
		spinner: spinner.New(spinner.WithSpinner(spinner.Dot)),
		addrSet: make(map[string]bool),
		loading: true,
	}
	// Like `terraprism plan`: the output pane is open while the first
	// read runs, and hides itself once the state is shown.
	m.appendLog("$ " + m.showCmdLine())
	m.view.outputPane.SetVisible(true)
	return m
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
	if op == runner.StateOpMove {
		moves := m.confirmMoves
		return func() tea.Msg {
			res, err := runner.RunStateMoves(context.Background(), tfCmd, "", args, moves)
			return stateOpDoneMsg{op: op, targets: targets, result: res, err: err}
		}
	}
	return func() tea.Msg {
		res, err := runner.RunStateOp(context.Background(), tfCmd, "", args, op, targets)
		return stateOpDoneMsg{op: op, targets: targets, result: res, err: err}
	}
}

// Update handles messages, then re-reserves room for the status banner
// when a long confirmation makes it wrap onto more (or fewer) lines.
func (m StateModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	nm, cmd := m.update(msg)
	sm, ok := nm.(StateModel)
	if !ok || !sm.view.ready {
		return nm, cmd
	}
	if extra := lipgloss.Height(sm.statusLine()) - 1; extra != sm.view.stateStatusExtra {
		sm.view.stateStatusExtra = extra
		sm.view.reflow()
	}
	return sm, cmd
}

func (m StateModel) update(msg tea.Msg) (tea.Model, tea.Cmd) {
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

	if m.moving { // e.g. the prompt's cursor blink
		var cmd tea.Cmd
		m.moveInput, cmd = m.moveInput.Update(msg)
		nm, vcmd := m.delegate(msg)
		return nm, tea.Batch(cmd, vcmd)
	}
	return m.delegate(msg)
}

func (m StateModel) delegate(msg tea.Msg) (tea.Model, tea.Cmd) {
	nv, cmd := m.view.Update(msg)
	m.view = nv.(Model)
	return m, cmd
}

// filterStateResources keeps the resources `terraform state list` would
// list for the same arguments: those under any address filter, and,
// with -id=<id>, only those whose id attribute equals it.
func filterStateResources(resources []tfplan.Resource, sa runner.StateArgs) []tfplan.Resource {
	id := sa.IDFilter()
	if len(sa.Filters) == 0 && id == "" {
		return resources
	}
	var kept []tfplan.Resource
	for _, r := range resources {
		if id != "" && stateResourceID(r) != id {
			continue
		}
		if len(sa.Filters) == 0 {
			kept = append(kept, r)
			continue
		}
		for _, f := range sa.Filters {
			if tfplan.MatchesAddressFilter(r.Address, f) {
				kept = append(kept, r)
				break
			}
		}
	}
	return kept
}

func (m StateModel) handleLoaded(msg stateLoadedMsg) (tea.Model, tea.Cmd) {
	m.loading = false
	if msg.err != nil {
		m.loadErr = msg.err
		m.shared.loadFailed = true
		m.appendLog(strings.Split(strings.TrimRight(msg.err.Error(), "\n"), "\n")...)
		m.appendLog("")
		m.view.treeView.Refresh()
		return m, nil
	}
	m.loadErr = nil
	m.shared.loadFailed = false
	firstLoad := !m.shared.loaded
	m.appendLog("")
	if firstLoad && m.view.outputPane.Visible() {
		m.view.outputPane.SetVisible(false)
		m.view.reflow()
	}
	m.shared.loaded = true
	m.shared.version = msg.state.TerraformVersion

	resources := filterStateResources(msg.state.Resources, m.args)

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
		m.view.treeView.State().SetCollapsed(resourceNodeID(resources[0]), false)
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
	m.appendLog("$ " + m.showCmdLine())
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
	if m.moving {
		return m.handleMoveKey(msg)
	}
	if m.treeOwnsKeys() {
		return m.delegate(msg)
	}
	key := msg.String()

	if m.showHelp {
		switch key {
		case "j", "down":
			m.helpOffset++
		case "k", "up":
			m.helpOffset--
		case "d", "pgdown", "ctrl+d":
			m.helpOffset += m.view.height / 2
		case "u", "pgup", "ctrl+u":
			m.helpOffset -= m.view.height / 2
		case "ctrl+c":
			if !m.running {
				return m, tea.Quit
			}
			m.showHelp = false
		default:
			m.showHelp = false // any other key closes the key reference
		}
		return m, nil
	}

	if m.confirmOp != "" {
		op, targets := m.confirmOp, m.confirmTargets
		cmd := m.opCmd(op, targets)
		m.runningCmd = describeOp(m.tfCmd, op, targets, m.confirmMoves)
		m.confirmOp, m.confirmTargets, m.confirmMoves = "", nil, nil
		if key != "y" {
			m.runningCmd = ""
			return m, nil // any other key cancels
		}
		m.running = true
		m.flash = ""
		return m, tea.Batch(cmd, m.spinner.Tick)
	}

	switch key {
	case "?":
		m.showHelp, m.helpOffset = true, 0
		return m, nil

	case "q", "ctrl+c":
		// A running state command holds the state lock; quitting would
		// orphan it mid-write.
		if m.running {
			return m, nil
		}
		return m, tea.Quit

	case " ":
		if g := m.currentGroup(); g != nil {
			m.toggleGroup(g)
			return m, nil
		}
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

	case "]":
		m.view.jumpGroup(1)
		return m, nil
	case "[":
		m.view.jumpGroup(-1)
		return m, nil

	case "D":
		return m.askConfirm(runner.StateOpRemove)
	case "T":
		return m.askConfirm(runner.StateOpTaint)
	case "U":
		return m.askConfirm(runner.StateOpUntaint)
	case "M":
		return m.startMove()

	case "r":
		if m.loading || m.running {
			return m, nil
		}
		m.loading = true
		m.appendLog("$ " + m.showCmdLine())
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
		if info, ok := r.Payload.(rowInfo); ok && info.kind == rowResource {
			order = append(order, info.resource.Address)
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

// currentGroup returns the type group whose header the cursor is on, or
// nil.
func (m StateModel) currentGroup() *stateGroup {
	idx := m.view.treeView.State().SelectedIndex()
	rows := m.view.treeView.State().Rows()
	if idx < 0 || idx >= len(rows) {
		return nil
	}
	if info, ok := rows[idx].Payload.(rowInfo); ok && info.kind == rowStateGroup {
		return info.group
	}
	return nil
}

// toggleGroup selects every resource in g, or unselects them all when
// they're all already selected.
func (m *StateModel) toggleGroup(g *stateGroup) {
	all := true
	for _, a := range g.addresses {
		if !m.shared.marks[a] {
			all = false
			break
		}
	}
	for _, a := range g.addresses {
		if all {
			delete(m.shared.marks, a)
		} else {
			m.shared.marks[a] = true
		}
	}
	m.view.treeView.Refresh()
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

// currentResource returns the resource object the cursor is on (or
// inside), telling a deposed object apart from the current object at
// the same address.
func (m StateModel) currentResource() (tfplan.Resource, bool) {
	id, ok := m.view.treeView.State().SelectedID()
	if !ok {
		return tfplan.Resource{}, false
	}
	var best tfplan.Resource
	found := false
	for _, r := range m.view.plan.Resources {
		rid := resourceNodeID(r)
		if (id == rid || strings.HasPrefix(id, rid+"#")) && (!found || len(rid) > len(resourceNodeID(best))) {
			best, found = r, true
		}
	}
	return best, found
}

// resourcesByAddress maps each address to its current object. A deposed
// object only stands in for an address that has no current object.
func (m StateModel) resourcesByAddress() map[string]tfplan.Resource {
	out := make(map[string]tfplan.Resource, len(m.view.plan.Resources))
	for _, r := range m.view.plan.Resources {
		if prev, ok := out[r.Address]; ok && prev.DeposedKey == "" {
			continue
		}
		out[r.Address] = r
	}
	return out
}

// targets returns the marked addresses in state order, or the resource
// under the cursor when nothing is marked.
func (m StateModel) targets() []string {
	if len(m.shared.marks) > 0 {
		var out []string
		seen := make(map[string]bool, len(m.shared.marks))
		for _, r := range m.view.plan.Resources {
			// A deposed object shares its current object's address, so
			// skip the repeat rather than target the address twice.
			if m.shared.marks[r.Address] && !seen[r.Address] {
				seen[r.Address] = true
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
	if m.showHelp && m.view.ready {
		return stateHelpScreen(m.view.width, m.view.height, m.helpOffset)
	}
	v := m.view
	v.stateStatus = m.statusLine()
	if m.moving {
		v.stateFooter = "enter: continue (you'll confirm next) • esc: cancel • ctrl+u: clear"
	}
	return v.View()
}

// statusLine renders the one-line status shown under the summary.
func (m StateModel) statusLine() string {
	width := m.view.bannerWidth()
	style := func(bg lipgloss.TerminalColor) lipgloss.Style {
		return lipgloss.NewStyle().
			Background(bg).
			Foreground(textColor).
			Bold(true).
			Padding(0, 2).
			Width(width)
	}
	banner := func(bg lipgloss.TerminalColor, msg string) string {
		return style(bg).Render(ansi.Truncate(msg, width-4, "…"))
	}
	// A confirmation wraps instead of being cut short: what will be
	// changed and the y/any-key choice must both stay readable. Update
	// reserves the extra lines.
	confirm := func(msg string) string {
		return style(destroyColor).Render(msg)
	}

	switch {
	case m.moving:
		return banner(updateColor, m.movePrompt()+" "+m.moveInput.View())
	case m.confirmOp == runner.StateOpMove:
		return confirm(moveConfirmText(m.confirmMoves))
	case m.confirmOp != "":
		return confirm(confirmText(m.confirmOp, m.confirmTargets))
	case m.running:
		return banner(updateColor, m.spinner.View()+"Running "+m.runningCmd+" (quit disabled until it finishes)")
	case m.loading:
		return banner(updateColor, m.spinner.View()+"Running "+m.showCmdLine()+" (reading state)")
	case m.flash != "":
		bg := createColor
		if m.flashErr {
			bg = destroyColor
		}
		return banner(bg, m.flash)
	case m.loadErr != nil:
		return banner(destroyColor, "✗ Couldn't read state: "+firstLine(m.loadErr)+" • r: retry • o: details • q: quit")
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
	return action + ": " + list + " — press 'y' to confirm, any other key to cancel"
}

func describeOp(tfCmd runner.TFCommand, op runner.StateOp, targets []string, moves []runner.StateMove) string {
	switch op {
	case runner.StateOpMove:
		if len(moves) == 0 {
			return fmt.Sprintf("%s state mv", tfCmd)
		}
		line := fmt.Sprintf("%s state mv %s %s", tfCmd, moves[0].From, moves[0].To)
		if len(moves) > 1 {
			line += fmt.Sprintf(" (+%d more)", len(moves)-1)
		}
		return line
	case runner.StateOpRemove:
		return fmt.Sprintf("%s state rm %s", tfCmd, strings.Join(targets, " "))
	}
	return fmt.Sprintf("%s %s %s", tfCmd, op, strings.Join(targets, " "))
}

func opVerb(op runner.StateOp) string {
	switch op {
	case runner.StateOpRemove:
		return "state rm"
	case runner.StateOpMove:
		return "state mv"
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
	case runner.StateOpMove:
		return "Moved " + what + " in state (update the configuration to match, or add a moved block)"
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
	fmt.Fprint(clipboardOut, seq)
}

// clipboardOut is where copyToClipboard writes its OSC 52 sequence;
// tests swap it to read back what was copied.
var clipboardOut io.Writer = os.Stderr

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
	default:
		// One color for every value: color on a state row means its
		// type group or a pending replace/destroy, so coloring values by
		// type (numbers vs text) only muddied that.
		return fastStateString
	}
}

// renderStateKeyValue renders "name = value" for a state attribute,
// colored by type rather than by diff action.
func renderStateKeyValue(attr tfplan.Attribute, keyed bool) string {
	var value string
	if attr.Sensitive {
		value = fastSensitive.Render("(sensitive value)")
	} else {
		// attributeValue turns an empty map/list (Kind set, New nil, no
		// Children) back into {} / [], so it doesn't read as null.
		v := attributeValue(attr, false)
		value = stateValueStyle(v).Render(renderScalarText(v))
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

// stateRowLook is how a state resource's row is drawn, borrowed from
// the plan view's action palette so both views read the same way:
// data sources use the read color/symbol, a tainted resource the
// replace ones (the next apply replaces it), a deposed object the
// destroy ones (the next apply destroys it). An ordinary managed
// resource has nothing pending, so it's drawn plain bold.
type stateRowLook struct {
	symbol, plainSymbol string
	render              func(string) string // the address style
	color               lipgloss.TerminalColor
	desc                string
}

func stateLook(r tfplan.Resource) stateRowLook {
	switch {
	case r.DeposedKey != "":
		return stateRowLook{destroySymbol, "-", func(x string) string { return resourceDestroyStyle.Render(x) }, destroyColor, "deposed object " + r.DeposedKey + ", will be destroyed on next apply"}
	case r.Tainted:
		return stateRowLook{replaceSymbol, "±", func(x string) string { return resourceReplaceStyle.Render(x) }, replaceColor, "tainted, will be replaced on next apply"}
	case r.IsDataSource:
		return stateRowLook{readSymbol, "≤", func(x string) string { return resourceReadStyle.Render(x) }, readColor, ""}
	default:
		return stateRowLook{fastMuted.Render("•"), "•", func(x string) string { return lipgloss.NewStyle().Bold(true).Foreground(textColor).Render(x) }, textColor, ""}
	}
}

// renderStateResourceLine renders a resource's row in state mode, laid
// out like the plan view's resource rows: fold indicator, selection
// mark, status symbol, address in the status color, then a muted
// description and the resource's id.
func (m Model) renderStateResourceLine(r tfplan.Resource, g *stateGroup, depth int, expanded, selected bool, width int, searchQuery string) string {
	indicator, plainIndicator := collapsedIndicator, "▶"
	if expanded {
		indicator, plainIndicator = expandedIndicator, "▼"
	}
	marked := m.stateShared != nil && m.stateShared.marks[r.Address]
	mark, plainMark := " ", " "
	if marked {
		mark, plainMark = fastCreate.Render("●"), "●"
	}
	look := stateLook(r)
	// Inside a type group the resource takes its group's color, so a
	// group reads as one block; tainted/deposed keep their warning look.
	if g != nil && !r.Tainted && r.DeposedKey == "" {
		look.render, look.color = g.bold.Render, g.color
		look.symbol = g.plain.Render(look.plainSymbol)
	}
	indent := strings.Repeat("  ", depth)

	terms := strings.Fields(strings.ToLower(searchQuery))
	tail := ""
	if look.desc != "" {
		tail = " " + look.desc
	}
	if id := truncateRunes(escapeControlChars(stateResourceID(r)), 48); id != "" {
		tail += "  " + id
	}
	// When the search matched a value rather than the address, show
	// which one, so the row explains why it's in the results.
	// Size the snippet to what's left of the row, so the match itself
	// isn't cut off at the screen edge after a long module address.
	room := width - utf8.RuneCountInString(indent+"▶ ● • "+r.Address) - 2
	hit, hitTerms := searchHitOutsideAddress(r, terms, room)
	if hit != "" {
		tail = "  " + hit
	}
	// The row is declared one line tall: a newline or terminal escape in
	// an id or matched value would break the layout, so show it escaped.
	tail = escapeControlChars(tail)

	if selected {
		line := indent + plainIndicator + " " + plainMark + " " + look.plainSymbol + " " + r.Address + tail
		if pad := width - utf8.RuneCountInString(line); width > 0 && pad > 0 {
			line += strings.Repeat(" ", pad)
		}
		return lipgloss.NewStyle().Background(selectedBg).Foreground(look.color).Bold(true).Render(line)
	}

	address := look.render(r.Address)
	if len(terms) > 0 {
		address = highlightTerms(r.Address, terms, look.render)
	}
	line := indent + indicator + " " + mark + " " + look.symbol + " " + address
	if hit != "" {
		return line + highlightTerms(tail, hitTerms, fastMuted.Render)
	}
	return line + fastMuted.Render(tail)
}

// escapeControlChars replaces control characters (newlines, tabs, ESC,
// ...) with their Go escape sequences, e.g. "\n" or "\x1b", leaving
// everything else as is.
func escapeControlChars(s string) string {
	if strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// searchHitOutsideAddress returns "<attr>: <snippet>" for the first
// searchable attribute value holding a query term the address doesn't,
// plus the terms found in it -- or "" when the address explains the
// match on its own.
func searchHitOutsideAddress(r tfplan.Resource, terms []string, room int) (string, []string) {
	if len(terms) == 0 {
		return "", nil
	}
	addr := strings.ToLower(r.Address)
	var missing []string
	for _, t := range terms {
		if !strings.Contains(addr, t) {
			missing = append(missing, t)
		}
	}
	if len(missing) == 0 {
		return "", nil
	}
	for _, a := range r.Attributes {
		if !stateSearchAttrs[a.Name] || a.Sensitive {
			continue
		}
		v, ok := a.New.(string)
		if !ok {
			continue
		}
		lv := strings.ToLower(v)
		var found []string
		for _, t := range missing {
			if strings.Contains(lv, t) {
				found = append(found, t)
			}
		}
		if len(found) == 0 {
			continue
		}
		// room minus "<name>: " and the two possible ellipses, but never
		// narrower than the match itself.
		width := min(max(room-utf8.RuneCountInString(a.Name)-4, utf8.RuneCountInString(found[0])), maxSnippetWidth)
		return a.Name + ": " + snippetAround(v, strings.Index(lv, found[0]), utf8.RuneCountInString(found[0]), width), found
	}
	return "", nil
}

// snippetAround returns at most width runes of s around byte offset at,
// with "…" marking cut ends.
// maxSnippetWidth caps a search-hit snippet: enough context to read
// without crowding the screen.
const maxSnippetWidth = 56

func snippetAround(s string, at, matchLen, width int) string {
	r := []rune(s)
	if len(r) <= width {
		return s
	}
	pos := utf8.RuneCountInString(s[:at])
	// Lead with up to a third of the width of context, but never so
	// much that the match itself runs off the end.
	start := pos - max(min(width/3, width-matchLen), 0)
	if start < 0 {
		start = 0
	}
	end := start + width
	if end > len(r) {
		end, start = len(r), len(r)-width
	}
	out := string(r[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(r) {
		out += "…"
	}
	return out
}

// highlightTerms renders text with every case-insensitive occurrence of
// each term in matchStyle, and the rest through base.
func highlightTerms(text string, terms []string, base func(string) string) string {
	lower := strings.ToLower(text)
	if len(lower) != len(text) { // lower-casing changed byte offsets
		return base(text)
	}
	hit := make([]bool, len(text))
	for _, t := range terms {
		if t == "" {
			continue
		}
		for from := 0; ; {
			i := strings.Index(lower[from:], t)
			if i < 0 {
				break
			}
			for j := from + i; j < from+i+len(t); j++ {
				hit[j] = true
			}
			from += i + len(t)
		}
	}
	var b strings.Builder
	for i := 0; i < len(text); {
		j := i
		for j < len(text) && hit[j] == hit[i] {
			j++
		}
		if hit[i] {
			b.WriteString(matchStyle.Render(text[i:j]))
		} else {
			b.WriteString(base(text[i:j]))
		}
		i = j
	}
	return b.String()
}

// viewStateHeader renders the state-mode title, summary, and status
// banner, matching the plan view's header: the summary uses the plan's
// "N to add, N to change" style, and the banner the plan/apply banners.
// The banner line is always reserved, so the layout never jumps.
func (m Model) viewStateHeader() string {
	var b strings.Builder
	b.WriteString(headerStyle.Render("🔺 Terra-Prism - State Explorer"))
	b.WriteString("\n")

	num := func(n int, c lipgloss.TerminalColor) string {
		return lipgloss.NewStyle().Foreground(c).Render(fmt.Sprintf("%d", n))
	}
	word := func(n int, one, many string) string {
		if n == 1 {
			return " " + one
		}
		return " " + many
	}
	st := tfplan.State{Resources: m.plan.Resources}
	// Managed resources only: data sources and deposed objects are
	// counted on their own rather than inflating this number.
	managed, deposed := 0, 0
	for _, r := range st.Resources {
		switch {
		case r.DeposedKey != "":
			deposed++
		case !r.IsDataSource:
			managed++
		}
	}
	parts := []string{num(managed, textColor) + word(managed, "resource", "resources")}
	if n := st.DataSourceCount(); n > 0 {
		parts = append(parts, num(n, readColor)+word(n, "data source", "data sources"))
	}
	if n := st.ModuleCount(); n > 0 {
		parts = append(parts, num(n, textColor)+word(n, "module", "modules"))
	}
	if n := st.TaintedCount(); n > 0 {
		parts = append(parts, num(n, replaceColor)+" tainted")
	}
	if deposed > 0 {
		parts = append(parts, num(deposed, destroyColor)+" deposed")
	}
	if m.stateShared != nil {
		if n := len(m.stateShared.marks); n > 0 {
			parts = append(parts, num(n, createColor)+" selected")
		}
	}
	summary := "  " + strings.Join(parts, ", ")
	if m.stateShared != nil && m.stateShared.version != "" {
		summary += fastMuted.Render("   (written by v" + m.stateShared.version + ")")
	}
	b.WriteString(summaryStyle.Render(summary))
	b.WriteString("\n")
	b.WriteString(m.stateStatus)
	b.WriteString("\n\n")
	return b.String()
}

// viewStateHelpFooter returns the state-mode key help: the most-used
// keys spelled out in plain words, dropping the least important ones
// (rather than abbreviating) when the terminal is narrow. The full
// reference, navigation keys included, is one '?' away.
func (m Model) viewStateHelpFooter(maxWidth int, _ string) string {
	if m.stateFooter != "" {
		return m.stateFooter
	}
	selected := 0
	if m.stateShared != nil {
		selected = len(m.stateShared.marks)
	}
	prefix := ""
	if selected > 0 {
		prefix = fmt.Sprintf("%d selected (esc: clear) • ", selected)
	}

	// In priority order; each tier drops entries from the end of the
	// previous one, but no entry is ever shortened into jargon.
	tiers := [][]string{
		{"space: select", "ctrl+space: select range", "D: remove from state", "M: move/rename", "T: taint (replace on next apply)", "U: untaint", "y: copy address", "/: search", "f: filter", "?: all keys", "q: quit"},
		{"space: select", "D: remove from state", "M: move/rename", "T: taint", "U: untaint", "/: search", "?: all keys", "q: quit"},
		{"space: select", "D: remove from state", "T: taint", "U: untaint", "?: all keys", "q: quit"},
		{"space: select", "D: remove", "T: taint", "U: untaint", "?: all keys"},
		{"?: all keys", "q: quit"},
	}
	for _, t := range tiers {
		if line := prefix + strings.Join(t, " • "); lipgloss.Width(line) <= maxWidth {
			return line
		}
	}
	return "?: all keys"
}

// stateHelpEntry is one row of the '?' key reference.
type stateHelpEntry struct {
	keys, does string
	warn       bool // the action changes state: drawn in the destroy color
	// styled, when set, replaces keys as drawn (a legend sample in its
	// real colors); keys is still used for its width.
	styled func() string
}

// stateHelpSections is the '?' key reference, grouped by task.
var stateHelpSections = []struct {
	title   string
	entries []stateHelpEntry
}{
	{"Move around", []stateHelpEntry{
		{keys: "↑ ↓  or  j k", does: "move up / down one row"},
		{keys: "d u", does: "move half a page down / up"},
		{keys: "gg  G", does: "jump to the top / bottom"},
		{keys: "→ l   ← h", does: "expand / collapse the row under the cursor"},
		{keys: "enter", does: "toggle expand / collapse"},
		{keys: "e  c", does: "expand / collapse everything under the cursor"},
		{keys: "E  C", does: "expand / collapse everything (C folds every group)"},
		{keys: "H  L", does: "scroll long lines left / right"},
	}},
	{"Find", []stateHelpEntry{
		{keys: "/", does: "search addresses and ids (id, arn, name, ...); enter to apply"},
		{keys: "n  N", does: "next / previous match"},
		{keys: "[  ]", does: "jump to the previous / next resource type group"},
		{keys: "f", does: "show only managed resources, data sources, tainted or deposed"},
		{keys: "s", does: "change the sort order (within each group)"},
	}},
	{"Select resources", []stateHelpEntry{
		{keys: "space", does: "select / unselect the resource under the cursor (on a group header: the whole group)"},
		{keys: "ctrl+space", does: "select every resource from the last selected one to the cursor"},
		{keys: "esc", does: "clear the selection, then the filter, then the search"},
	}},
	{"Change state  (acts on the selection, or the resource under the cursor; asks to confirm first)", []stateHelpEntry{
		{keys: "D", does: "remove from state (state rm): terraform forgets it; the real infrastructure is NOT destroyed", warn: true},
		{keys: "M", does: "move / rename in state (state mv): one resource to a new address, or a selection into a module", warn: true},
		{keys: "T", does: "taint: the next apply destroys and re-creates it", warn: true},
		{keys: "U", does: "untaint: undo a taint, so the next apply leaves it alone", warn: true},
	}},
	{"What the colors and symbols mean", []stateHelpEntry{
		{keys: "▼ aws_iam_role (30)", does: "a resource type group; each group has its own color, repeating, so groups read as blocks", styled: func() string {
			return expandedIndicator + " " + lipgloss.NewStyle().Bold(true).Foreground(headerColor).Render("aws_iam_role") + fastMuted.Render(" (30)")
		}},
		{keys: "• address", does: "a resource terraform manages, with nothing pending", styled: func() string {
			return lipgloss.NewStyle().Foreground(headerColor).Render("•") + " " + lipgloss.NewStyle().Bold(true).Foreground(headerColor).Render("address")
		}},
		{keys: "≤ address", does: "a data source: read on every plan, never changed by apply", styled: func() string {
			return lipgloss.NewStyle().Foreground(readColor).Render("≤") + " " + lipgloss.NewStyle().Bold(true).Foreground(readColor).Render("address")
		}},
		{keys: "± address", does: "tainted: the next apply replaces it (in any group)", styled: func() string { return replaceSymbol + " " + resourceReplaceStyle.Render("address") }},
		{keys: "- address", does: "deposed object: the next apply destroys it (in any group)", styled: func() string { return destroySymbol + " " + resourceDestroyStyle.Render("address") }},
		{keys: "●", does: "selected for D / T / U / y", styled: func() string { return fastCreate.Render("●") }},
	}},
	{"Other", []stateHelpEntry{
		{keys: "y", does: "copy the address(es) to the clipboard"},
		{keys: "Y", does: "copy the resource's attributes as JSON (secrets stay redacted unless shown)"},
		{keys: "x", does: "show / hide sensitive values"},
		{keys: "r", does: "reload the state"},
		{keys: "o", does: "show / hide the log of commands run and their output"},
		{keys: "?", does: "show this key reference"},
		{keys: "q", does: "quit"},
	}},
}

// stateHelpScreen renders the '?' key reference, scrolled down by
// offset lines (clamped), exactly height lines tall so it replaces the
// explorer without the screen jumping.
func stateHelpScreen(width, height, offset int) string {
	const keyCol = 20
	titleStyle := lipgloss.NewStyle().Foreground(headerColor).Bold(true)
	sectionStyle := lipgloss.NewStyle().Foreground(textColor).Bold(true)
	keyStyle := lipgloss.NewStyle().Foreground(createColor).Bold(true)
	warnStyle := lipgloss.NewStyle().Foreground(destroyColor)
	descWidth := width - 4 - keyCol - 2

	var body []string
	for _, sec := range stateHelpSections {
		body = append(body, "", "  "+sectionStyle.Render(truncateRunes(sec.title, width-4)))
		for _, e := range sec.entries {
			does := truncateRunes(e.does, descWidth)
			if e.warn {
				does = warnStyle.Render(does)
			}
			key := keyStyle.Render(fmt.Sprintf("%-*s", keyCol, e.keys))
			if e.styled != nil {
				key = e.styled() + strings.Repeat(" ", max(0, keyCol-lipgloss.Width(e.keys)))
			}
			body = append(body, "    "+key+"  "+does)
		}
	}

	// Title and hint line at the top stay put; the body scrolls.
	room := height - 2
	maxOffset := max(0, len(body)-room)
	offset = min(max(offset, 0), maxOffset)
	hint := "(press any key to close)"
	if maxOffset > 0 {
		hint = fmt.Sprintf("(j/k scroll, %d%% • any other key closes)", 100*offset/maxOffset)
	}
	lines := []string{"", "  " + titleStyle.Render("State explorer keys") + fastMuted.Render("   "+hint)}
	end := min(len(body), offset+room)
	lines = append(lines, body[offset:end]...)
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines[:height], "\n")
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

// startMove opens the 'M' destination prompt for the current targets:
// one resource gets its new address (prefilled with the current one),
// several get the module to move them into (prefilled with their
// shared module, if any).
func (m StateModel) startMove() (tea.Model, tea.Cmd) {
	if m.loading || m.running || !m.shared.loaded {
		return m, nil
	}
	targets := m.targets()
	if len(targets) == 0 {
		m.setFlash("Nothing selected", false)
		return m, m.flashClearCmd(false)
	}
	ti := textinput.New()
	ti.Prompt = ""
	ti.CharLimit = 512
	ti.Width = max(20, m.view.bannerWidth()-lipgloss.Width(movePromptFor(targets))-8)
	if len(targets) == 1 {
		ti.SetValue(targets[0])
	} else {
		ti.Placeholder = "module.name (empty: root module)"
		ti.SetValue(commonModule(m.resourcesByAddress(), targets))
	}
	ti.CursorEnd()
	ti.Focus()
	m.moving, m.moveSources, m.moveInput = true, targets, ti
	return m, textinput.Blink
}

func movePromptFor(sources []string) string {
	if len(sources) == 1 {
		return "Move " + sources[0] + " to:"
	}
	return fmt.Sprintf("Move %d resources into module:", len(sources))
}

func (m StateModel) movePrompt() string { return movePromptFor(m.moveSources) }

// handleMoveKey drives the destination prompt; enter validates it and
// moves on to the usual y/any-key confirmation.
func (m StateModel) handleMoveKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+c":
		m.moving = false
		return m, nil
	case "enter":
		moves, problem := planMoves(m.resourcesByAddress(), m.moveSources, strings.TrimSpace(m.moveInput.Value()))
		if problem != "" {
			m.setFlash("✗ "+problem, true)
			return m, m.flashClearCmd(true) // prompt stays open to fix it
		}
		m.moving = false
		m.confirmOp, m.confirmTargets, m.confirmMoves = runner.StateOpMove, m.moveSources, moves
		return m, nil
	}
	var cmd tea.Cmd
	m.moveInput, cmd = m.moveInput.Update(msg)
	m.flash = ""
	return m, cmd
}

// planMoves turns the prompt's value into state mv pairs, or explains
// what's wrong with it. One source: dest is its new address. Several:
// dest is a module ("" for the root), and each resource keeps its own
// address within it.
func planMoves(byAddr map[string]tfplan.Resource, sources []string, dest string) ([]runner.StateMove, string) {
	var moves []runner.StateMove
	if len(sources) == 1 {
		switch {
		case dest == "":
			return nil, "Type the new address"
		case dest == sources[0]:
			return nil, "That's the current address; type a different one"
		case byAddr[dest].Address != "":
			return nil, dest + " already exists in state"
		}
		return []runner.StateMove{{From: sources[0], To: dest}}, ""
	}
	if dest != "" && !strings.HasPrefix(dest, "module.") {
		return nil, "A module address starts with module. (e.g. module.app), or leave it empty for the root module"
	}
	for _, src := range sources {
		r := byAddr[src]
		local := src
		if r.ModuleAddress != "" {
			local = strings.TrimPrefix(src, r.ModuleAddress+".")
		}
		to := local
		if dest != "" {
			to = dest + "." + local
		}
		if to == src {
			continue // already there
		}
		if byAddr[to].Address != "" {
			return nil, to + " already exists in state"
		}
		moves = append(moves, runner.StateMove{From: src, To: to})
	}
	if len(moves) == 0 {
		return nil, "Every selected resource is already in that module"
	}
	return moves, ""
}

// commonModule returns the module every target is in, or "".
func commonModule(byAddr map[string]tfplan.Resource, targets []string) string {
	mod := byAddr[targets[0]].ModuleAddress
	for _, t := range targets[1:] {
		if byAddr[t].ModuleAddress != mod {
			return ""
		}
	}
	return mod
}

func moveConfirmText(moves []runner.StateMove) string {
	list := moves[0].From + " → " + moves[0].To
	if len(moves) > 1 {
		list += fmt.Sprintf(", +%d more", len(moves)-1)
	}
	return fmt.Sprintf("⚠ Move %s in state (no infrastructure changes; update the configuration to match): %s — press 'y' to confirm, any other key to cancel",
		countNoun(len(moves), "resource", "resources"), list)
}
