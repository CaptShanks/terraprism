package tui

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/CaptShanks/terraprism/internal/runner"
	"github.com/CaptShanks/terraprism/internal/tfplan"
)

// fakeStateScript stands in for terraform: `show` prints
// $FAKE_TF_SHOW_STDOUT (exiting $FAKE_TF_SHOW_EXIT), and every invocation
// is appended to $FAKE_TF_LOG so tests can assert what actually ran.
const fakeStateScript = `#!/bin/sh
echo "$*" >> "$FAKE_TF_LOG"
case "$1" in
  show)
    printf '%s' "$FAKE_TF_SHOW_STDOUT"
    printf '%s' "$FAKE_TF_SHOW_STDERR" >&2
    exit "${FAKE_TF_SHOW_EXIT:-0}"
    ;;
esac
echo "ok: $*"
exit "${FAKE_TF_OP_EXIT:-0}"
`

// testStateJSON is a minimal synthetic state: a tainted root resource, a
// data source, a module resource with secrets, and a for_each key
// containing '#', which row-ID-to-address mapping must survive.
const testStateJSON = `{
  "format_version": "1.0",
  "terraform_version": "1.9.5",
  "values": {"root_module": {
    "resources": [
      {"address": "aws_instance.web", "mode": "managed", "type": "aws_instance", "name": "web",
       "provider_name": "registry.terraform.io/hashicorp/aws", "schema_version": 1,
       "values": {"id": "i-0abc123", "ami": "ami-1", "tags": {"Name": "web"}},
       "sensitive_values": {"tags": {}}, "tainted": true},
      {"address": "data.aws_region.current", "mode": "data", "type": "aws_region", "name": "current",
       "provider_name": "registry.terraform.io/hashicorp/aws", "schema_version": 0,
       "values": {"id": "us-east-1", "name": "us-east-1"}, "sensitive_values": {}},
      {"address": "null_resource.k[\"a#b\"]", "mode": "managed", "type": "null_resource", "name": "k",
       "index": "a#b", "provider_name": "registry.terraform.io/hashicorp/null", "schema_version": 0,
       "values": {"id": "42"}, "sensitive_values": {}}
    ],
    "child_modules": [{"address": "module.db", "resources": [
      {"address": "module.db.aws_db_instance.main", "mode": "managed", "type": "aws_db_instance", "name": "main",
       "provider_name": "registry.terraform.io/hashicorp/aws", "schema_version": 2,
       "values": {"id": "db-1", "password": "hunter2"}, "sensitive_values": {"password": true}}
    ]}]
  }}
}`

func writeFakeStateScript(t *testing.T, stateJSON string) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "fake-tf")
	if err := os.WriteFile(bin, []byte(fakeStateScript), 0o755); err != nil {
		t.Fatalf("writing fake tf script: %v", err)
	}
	log = filepath.Join(dir, "calls.log")
	t.Setenv("FAKE_TF_LOG", log)
	t.Setenv("FAKE_TF_SHOW_STDOUT", stateJSON)
	t.Setenv("TERRAPRISM_SKIP_UPDATE_CHECK", "1")
	return bin, log
}

func readStateCalls(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// runStateCmd executes cmd the way tea.Program would -- unpacking
// batches, running each command concurrently -- and dispatches every
// state-explorer message produced within the timeout through Update.
// Long timers (spinner ticks, flash clears) are simply left behind.
func runStateCmd(t *testing.T, m StateModel, cmd tea.Cmd) StateModel {
	t.Helper()
	msgs := make(chan tea.Msg, 16)
	var launch func(c tea.Cmd)
	launch = func(c tea.Cmd) {
		if c == nil {
			return
		}
		go func() {
			msg := c()
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, sub := range batch {
					launch(sub)
				}
				return
			}
			msgs <- msg
		}()
	}
	launch(cmd)

	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-msgs:
			switch msg.(type) {
			case stateLoadedMsg, stateOpDoneMsg:
				nm, next := m.Update(msg)
				m = nm.(StateModel)
				if _, done := msg.(stateLoadedMsg); done && !m.loading {
					return m
				}
				launch(next)
			}
		case <-deadline:
			t.Fatal("timed out waiting for state explorer to settle")
			return m
		}
	}
}

func newLoadedStateModel(t *testing.T, args []string, stateJSON string) (StateModel, string) {
	t.Helper()
	bin, log := writeFakeStateScript(t, stateJSON)
	m := NewStateModel(runner.TFCommand(bin), args, "")
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
	m = nm.(StateModel)
	m = runStateCmd(t, m, m.loadCmd())
	return m, log
}

func pressStateKey(t *testing.T, m StateModel, key string) (StateModel, tea.Cmd) {
	t.Helper()
	var msg tea.KeyMsg
	switch key {
	case "esc":
		msg = tea.KeyMsg{Type: tea.KeyEsc}
	case "down":
		msg = tea.KeyMsg{Type: tea.KeyDown}
	case " ":
		msg = tea.KeyMsg{Type: tea.KeySpace, Runes: []rune(" ")}
	default:
		msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}
	}
	nm, cmd := m.Update(msg)
	return nm.(StateModel), cmd
}

func selectStateRow(t *testing.T, m *StateModel, id string) {
	t.Helper()
	nav := m.view.treeView.State()
	for i, r := range nav.Rows() {
		if r.ID == id {
			nav.SelectIndex(i)
			return
		}
	}
	t.Fatalf("row %q not visible", id)
}

// The fix for the sluggish explorer: the whole state comes from exactly
// one `show -json`, with no `state list` up front and no per-resource
// `state show`.
func TestStateExplorerLoadsWholeStateWithOneSubprocess(t *testing.T) {
	m, log := newLoadedStateModel(t, nil, testStateJSON)

	if got := readStateCalls(t, log); len(got) != 1 || got[0] != "show -json" {
		t.Fatalf("subprocess calls = %q, want exactly [\"show -json\"]", got)
	}
	if n := len(m.view.plan.Resources); n != 4 {
		t.Fatalf("loaded %d resources, want 4", n)
	}
}

func TestStateExplorerHeaderSummarizesState(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	view := stripANSI(m.View())

	for _, want := range []string{
		"State Explorer",
		"3 resources, 1 data source, 1 module, 1 tainted",
		"written by v1.9.5",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("header missing %q in:\n%s", want, view)
		}
	}
}

func TestStateExplorerResourceRowShowsIDAndTaintBadge(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	selectStateRow(t, &m, "data.aws_region.current") // move the cursor off the row under test
	view := stripANSI(m.View())

	var line string
	for _, l := range strings.Split(view, "\n") {
		if strings.Contains(l, "aws_instance.web") {
			line = l
		}
	}
	if !strings.Contains(line, "tainted") || !strings.Contains(line, "i-0abc123") {
		t.Errorf("resource row = %q, want tainted badge and id", line)
	}
}

// Regression guard: state values are the content, so expanding a
// resource must show them, not "(N unchanged attributes hidden)" the way
// the plan view folds away no-op attributes.
func TestStateExplorerExpandedResourceShowsValuesNotHiddenNote(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	m.view.treeView.State().SetCollapsed("aws_instance.web", false)
	m.view.treeView.Refresh()
	view := stripANSI(m.View())

	if strings.Contains(view, "unchanged") {
		t.Errorf("state view should not hide unchanged attributes:\n%s", view)
	}
	for _, want := range []string{`ami = "ami-1"`, `id = "i-0abc123"`} {
		if !strings.Contains(view, want) {
			t.Errorf("expanded resource missing %q:\n%s", want, view)
		}
	}
}

func TestStateExplorerRedactsSecretsUntilRevealed(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	m.view.treeView.State().SetCollapsed("module.db.aws_db_instance.main", false)
	m.view.treeView.Refresh()

	if view := stripANSI(m.View()); strings.Contains(view, "hunter2") || !strings.Contains(view, "(sensitive value)") {
		t.Fatalf("password should be redacted by default:\n%s", view)
	}
	m, _ = pressStateKey(t, m, "x")
	if view := stripANSI(m.View()); !strings.Contains(view, "hunter2") {
		t.Errorf("x should reveal the password:\n%s", view)
	}
}

func TestStateExplorerAddressFilterNarrowsAndOpensSingleMatch(t *testing.T) {
	m, _ := newLoadedStateModel(t, []string{"module.db"}, testStateJSON)

	if n := len(m.view.plan.Resources); n != 1 {
		t.Fatalf("got %d resources, want 1 for filter module.db", n)
	}
	if m.view.treeView.State().IsCollapsed("module.db.aws_db_instance.main") {
		t.Error("a single filtered resource should open expanded")
	}
}

// A cloud ID pasted from a console should find the resource owning it.
func TestStateExplorerSearchMatchesResourceID(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	m, _ = pressStateKey(t, m, "/")
	for _, r := range "i-0abc123" {
		m, _ = pressStateKey(t, m, string(r))
	}
	m, _ = pressStateKey(t, m, "enter")

	var resources []string
	for _, r := range m.view.treeView.State().Rows() {
		if info, ok := r.Payload.(rowInfo); ok && info.kind == rowResource {
			resources = append(resources, r.ID)
		}
	}
	if strings.Join(resources, ",") != "aws_instance.web" {
		t.Errorf("search by id shows resources %q, want only aws_instance.web", resources)
	}
	if id, _ := m.view.treeView.State().SelectedID(); id != "aws_instance.web" {
		t.Errorf("cursor on %q, want the matching resource (not its group header)", id)
	}
}

func TestResolveResourceAddressHandlesHashInForEachKey(t *testing.T) {
	t.Parallel()
	set := map[string]bool{`null_resource.k["a#b"]`: true, "aws_instance.web": true}
	tests := []struct{ id, want string }{
		{`null_resource.k["a#b"]`, `null_resource.k["a#b"]`},
		{`null_resource.k["a#b"]#id`, `null_resource.k["a#b"]`},
		{`null_resource.k["a#b"]#tags#noop`, `null_resource.k["a#b"]`},
		{"aws_instance.web#tags.Name", "aws_instance.web"},
		{"unknown#x", ""},
	}
	for _, tt := range tests {
		if got := resolveResourceAddress(tt.id, set); got != tt.want {
			t.Errorf("resolveResourceAddress(%q) = %q, want %q", tt.id, got, tt.want)
		}
	}
}

func TestStateExplorerMarkedRemoveRunsOneStateRmThenReloads(t *testing.T) {
	m, log := newLoadedStateModel(t, []string{"-state=prod.tfstate"}, testStateJSON)

	selectStateRow(t, &m, "aws_instance.web")
	m, _ = pressStateKey(t, m, " ")
	selectStateRow(t, &m, `null_resource.k["a#b"]`)
	m, _ = pressStateKey(t, m, " ")

	m, _ = pressStateKey(t, m, "D")
	if m.confirmOp != runner.StateOpRemove || len(m.confirmTargets) != 2 {
		t.Fatalf("confirm = %q %q, want rm of 2 targets", m.confirmOp, m.confirmTargets)
	}
	if view := stripANSI(m.View()); !strings.Contains(view, "NOT destroyed") {
		t.Errorf("rm confirmation should say infrastructure isn't destroyed:\n%s", view)
	}

	m, cmd := pressStateKey(t, m, "y")
	if !m.running {
		t.Fatal("confirming should start the command")
	}
	m = runStateCmd(t, m, cmd)

	want := []string{
		"show -json prod.tfstate",
		`state rm -state=prod.tfstate aws_instance.web null_resource.k["a#b"]`,
		"show -json prod.tfstate",
	}
	if got := readStateCalls(t, log); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(m.shared.marks) != 0 {
		t.Errorf("marks should clear after a successful op, got %v", m.shared.marks)
	}
	if !strings.Contains(m.flash, "Removed 2 resources") {
		t.Errorf("flash = %q", m.flash)
	}
	if !strings.Contains(m.view.planOutput, "ok: state rm") {
		t.Errorf("output pane should hold the command output, got %q", m.view.planOutput)
	}
}

func TestStateExplorerAnyOtherKeyCancelsConfirmation(t *testing.T) {
	m, log := newLoadedStateModel(t, nil, testStateJSON)
	selectStateRow(t, &m, "data.aws_region.current")
	m, _ = pressStateKey(t, m, "D")
	m, cmd := pressStateKey(t, m, "n")

	if m.confirmOp != "" || m.running || cmd != nil {
		t.Fatalf("confirmation should be cancelled without running anything")
	}
	if got := readStateCalls(t, log); len(got) != 1 {
		t.Errorf("calls = %q, want only the initial show", got)
	}
}

func TestStateExplorerTaintSkipsIneligibleTargets(t *testing.T) {
	tests := []struct {
		name, row, key string
		wantConfirm    bool
	}{
		{"untaint an untainted resource", `null_resource.k["a#b"]`, "U", false},
		{"taint an already tainted resource", "aws_instance.web", "T", false},
		{"taint a data source", "data.aws_region.current", "T", false},
		{"untaint a tainted resource", "aws_instance.web", "U", true},
		{"taint an untainted resource", `null_resource.k["a#b"]`, "T", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := newLoadedStateModel(t, nil, testStateJSON)
			selectStateRow(t, &m, tt.row)
			m, _ = pressStateKey(t, m, tt.key)
			if got := m.confirmOp != ""; got != tt.wantConfirm {
				t.Errorf("confirm open = %v, want %v (flash %q)", got, tt.wantConfirm, m.flash)
			}
		})
	}
}

func TestStateExplorerActionsTargetResourceFromAttributeRow(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	m.view.treeView.State().SetCollapsed(`null_resource.k["a#b"]`, false)
	selectStateRow(t, &m, `null_resource.k["a#b"]#id`)

	if got := m.targets(); len(got) != 1 || got[0] != `null_resource.k["a#b"]` {
		t.Errorf("targets from attribute row = %q", got)
	}
}

func TestStateExplorerQuitBlockedWhileCommandRuns(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	m.running = true
	if _, cmd := pressStateKey(t, m, "q"); cmd != nil {
		t.Error("q must not quit while a state command is running")
	}
	m.running = false
	if _, cmd := pressStateKey(t, m, "q"); cmd == nil {
		t.Error("q should quit once nothing is running")
	}
}

func TestStateExplorerShowFailureIsReportedAndRetryable(t *testing.T) {
	bin, _ := writeFakeStateScript(t, "")
	t.Setenv("FAKE_TF_SHOW_EXIT", "1")
	t.Setenv("FAKE_TF_SHOW_STDERR", "Error: Backend initialization required")

	m := NewStateModel(runner.TFCommand(bin), nil, "")
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
	m = runStateCmd(t, nm.(StateModel), m.loadCmd())

	view := stripANSI(m.View())
	if !strings.Contains(view, "Backend initialization required") || !strings.Contains(view, "r: retry") {
		t.Errorf("load failure should be shown with a retry hint:\n%s", view)
	}

	t.Setenv("FAKE_TF_SHOW_EXIT", "0")
	t.Setenv("FAKE_TF_SHOW_STDOUT", testStateJSON)
	m, cmd := pressStateKey(t, m, "r")
	m = runStateCmd(t, m, cmd)
	if m.loadErr != nil || len(m.view.plan.Resources) != 4 {
		t.Errorf("retry should load the state, err=%v resources=%d", m.loadErr, len(m.view.plan.Resources))
	}
}

func TestStateExplorerEmptyState(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, `{"format_version":"1.0"}`)
	if view := stripANSI(m.View()); !strings.Contains(view, "No resources in state.") {
		t.Errorf("empty state message missing:\n%s", view)
	}
}

func TestResourceValuesRedactsSensitiveUnlessRevealed(t *testing.T) {
	t.Parallel()
	st, err := tfplan.DecodeStateBytes([]byte(testStateJSON))
	if err != nil {
		t.Fatal(err)
	}
	var db tfplan.Resource
	for _, r := range st.Resources {
		if r.Address == "module.db.aws_db_instance.main" {
			db = r
		}
	}
	if got := resourceValues(db, false)["password"]; got != "(sensitive value)" {
		t.Errorf("redacted password = %v", got)
	}
	if got := resourceValues(db, true)["password"]; got != "hunter2" {
		t.Errorf("revealed password = %v", got)
	}
}

// largeStateJSON builds a synthetic state with n resources, each with a
// handful of attributes and a nested block, for the benchmark below.
func largeStateJSON(n int) string {
	var b strings.Builder
	b.WriteString(`{"format_version":"1.0","terraform_version":"1.9.5","values":{"root_module":{"resources":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"address":"aws_instance.n%d","mode":"managed","type":"aws_instance","name":"n%d","provider_name":"aws","schema_version":1,"values":{"id":"i-%08d","ami":"ami-1","instance_type":"t3.micro","tags":{"Name":"n%d","Env":"prod"},"root_block_device":[{"volume_size":20,"encrypted":true}]},"sensitive_values":{}}`, i, i, i, i)
	}
	b.WriteString(`]}}}`)
	return b.String()
}

// BenchmarkStateExplorerBuild measures decoding a 2,000-resource state
// and building the explorer's tree from it -- the work that replaced one
// `state show` subprocess per resource.
func BenchmarkStateExplorerBuild(b *testing.B) {
	raw := []byte(largeStateJSON(2000))
	shared := &stateShared{marks: map[string]bool{}, loaded: true}
	for i := 0; i < b.N; i++ {
		st, err := tfplan.DecodeStateBytes(raw)
		if err != nil {
			b.Fatal(err)
		}
		v := newStateViewModel("", shared)
		nv, _ := v.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
		v = nv.(Model)
		v.setStateResources(st.Resources)
	}
}

// BenchmarkStateExplorerKeystroke measures one cursor move plus a
// re-render, i.e. per-keystroke latency. It should stay flat as the
// state grows: only the rows on screen are rendered.
func BenchmarkStateExplorerKeystroke(b *testing.B) {
	for _, n := range []int{2000, 10000} {
		b.Run(fmt.Sprintf("resources=%d", n), func(b *testing.B) { benchStateKeystroke(b, n) })
	}
}

// BenchmarkStateExplorerSearchKeystroke measures typing one more
// character into an open search on a 10,000-resource state.
func BenchmarkStateExplorerSearchKeystroke(b *testing.B) {
	st, err := tfplan.DecodeStateBytes([]byte(largeStateJSON(10000)))
	if err != nil {
		b.Fatal(err)
	}
	shared := &stateShared{marks: map[string]bool{}, loaded: true}
	m := StateModel{view: newStateViewModel("", shared), shared: shared, addrSet: map[string]bool{}}
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
	m = nm.(StateModel)
	m.view.setStateResources(st.Resources)
	nm, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/")})
	m = nm.(StateModel)
	keys := []tea.KeyMsg{{Type: tea.KeyRunes, Runes: []rune("9")}, {Type: tea.KeyBackspace}}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		nm, _ := m.Update(keys[i%2])
		m = nm.(StateModel)
		_ = m.View()
	}
}

func benchStateKeystroke(b *testing.B, n int) {
	st, err := tfplan.DecodeStateBytes([]byte(largeStateJSON(n)))
	if err != nil {
		b.Fatal(err)
	}
	shared := &stateShared{marks: map[string]bool{}, loaded: true}
	m := StateModel{view: newStateViewModel("", shared), shared: shared, addrSet: map[string]bool{}}
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
	m = nm.(StateModel)
	m.view.setStateResources(st.Resources)
	down := tea.KeyMsg{Type: tea.KeyDown}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		nm, _ := m.Update(down)
		m = nm.(StateModel)
		_ = m.View()
	}
}

// Regression guard: the rendered screen must fit the terminal exactly.
// A chrome-height estimate that was 2 lines short pushed the title off
// the top of the screen in both the plan and the state views.
func TestViewsFitTerminalHeight(t *testing.T) {
	const width, height = 150, 32
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	nm, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	if got := strings.Count(nm.(StateModel).View(), "\n") + 1; got != height {
		t.Errorf("state view is %d lines, want %d", got, height)
	}

	pm, _ := NewModel(simplePlan(), "").Update(tea.WindowSizeMsg{Width: width, Height: height})
	if got := strings.Count(pm.(Model).View(), "\n") + 1; got != height {
		t.Errorf("plan view is %d lines, want %d", got, height)
	}
}

func TestStateExplorerCtrlSpaceMarksRangeFromAnchor(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	// On screen, grouped by type: aws_db_instance, aws_instance,
	// null_resource, then data.aws_region.
	selectStateRow(t, &m, "aws_instance.web")
	m, _ = pressStateKey(t, m, " ")
	selectStateRow(t, &m, "data.aws_region.current")
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlAt})
	m = nm.(StateModel)

	for _, a := range []string{"aws_instance.web", `null_resource.k["a#b"]`, "data.aws_region.current"} {
		if !m.shared.marks[a] {
			t.Errorf("%s is between the anchor and the cursor but wasn't selected", a)
		}
	}
	if m.shared.marks["module.db.aws_db_instance.main"] {
		t.Error("resource above the anchor must not be selected")
	}
}

func typeStateSearch(t *testing.T, m StateModel, query string) StateModel {
	t.Helper()
	m, _ = pressStateKey(t, m, "/")
	for _, r := range query {
		m, _ = pressStateKey(t, m, string(r))
	}
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	return nm.(StateModel)
}

// Regression: fuzzy (subsequence) search matched letters scattered
// across a resource's address and ARN, so short queries returned most
// of a real state. State search matches whole words instead.
func TestStateSearchDoesNotMatchScatteredLetters(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	m = typeStateSearch(t, m, "wb") // w...b is in "aws_instance.web"
	if view := stripANSI(m.View()); strings.Contains(view, "aws_instance.web") {
		t.Errorf("scattered letters should not match:\n%s", view)
	}
}

func TestStateSearchRequiresEveryWord(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	m = typeStateSearch(t, m, "db main")
	view := stripANSI(m.View())
	if !strings.Contains(view, "module.db.aws_db_instance.main") {
		t.Errorf("resource with both words missing:\n%s", view)
	}
	for _, other := range []string{"aws_instance.web", "data.aws_region.current"} {
		if strings.Contains(view, other) {
			t.Errorf("%s matches only some words but was shown:\n%s", other, view)
		}
	}
}

// A search that matched a value rather than the address shows which
// value, so the row explains why it's in the results.
func TestStateSearchShowsMatchedValueWhenAddressDoesNotMatch(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	m = typeStateSearch(t, m, "abc123")
	if view := stripANSI(m.View()); !strings.Contains(view, "id: i-0abc123") {
		t.Errorf("matched id not shown on the row:\n%s", view)
	}
}

func TestStateFooterSpellsOutActions(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	for _, width := range []int{200, 120, 80, 60} {
		nm, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
		footer := nm.(StateModel).view.viewHelpFooter()
		if !strings.Contains(footer, "?: all keys") {
			t.Errorf("width %d: footer has no pointer to the key reference: %q", width, footer)
		}
		for _, cryptic := range []string{"D rm", "T/U taint", "j/k •", "space mark"} {
			if strings.Contains(footer, cryptic) {
				t.Errorf("width %d: footer still abbreviates (%q): %q", width, cryptic, footer)
			}
		}
	}
}

func TestStateHelpScreenFitsTerminalAndAnyKeyCloses(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	for _, height := range []int{50, 20} {
		nm, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: height})
		hm, _ := pressStateKey(t, nm.(StateModel), "?")
		view := stripANSI(hm.View())
		if got := strings.Count(view, "\n") + 1; got != height {
			t.Errorf("help screen is %d lines, want %d", got, height)
		}
		if !strings.Contains(view, "State explorer keys") {
			t.Fatalf("help screen not shown:\n%s", view)
		}
		if height == 50 && !strings.Contains(view, "the real infrastructure is NOT destroyed") {
			t.Errorf("D's description missing:\n%s", view)
		}
		closed, _ := pressStateKey(t, hm, "x")
		if strings.Contains(stripANSI(closed.View()), "State explorer keys") {
			t.Error("a non-scroll key should close the help screen")
		}
	}
}

// On a short terminal the key reference scrolls (j/k) instead of hiding
// the rest, and its legend explains the row colors and symbols.
func TestStateHelpScreenScrollsToLegendOnShortTerminal(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 150, Height: 20})
	m, _ = pressStateKey(t, nm.(StateModel), "?")
	if strings.Contains(stripANSI(m.View()), "tainted: the next apply replaces it") {
		t.Fatal("legend should be below the fold on a 20-line terminal")
	}
	for i := 0; i < 60; i++ {
		m, _ = pressStateKey(t, m, "j")
	}
	view := stripANSI(m.View())
	if !strings.Contains(view, "State explorer keys") {
		t.Fatal("j should scroll the help screen, not close it")
	}
	for _, want := range []string{"tainted: the next apply replaces it", "a data source", "q                     quit"} {
		if !strings.Contains(view, want) {
			t.Errorf("scrolled to the end, missing %q:\n%s", want, view)
		}
	}
	if got := strings.Count(m.View(), "\n") + 1; got != 20 {
		t.Errorf("help screen is %d lines, want 20", got)
	}
}

// The state explorer's loading screen matches `terraprism plan`'s: the
// running-command banner plus the output pane, which hides itself once
// the state is shown.
func TestStateLoadingScreenMatchesPlanAndPaneHidesAfterLoad(t *testing.T) {
	bin, _ := writeFakeStateScript(t, testStateJSON)
	m := NewStateModel(runner.TFCommand(bin), nil, "")
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	m = nm.(StateModel)

	loading := m.View()
	if got := strings.Count(loading, "\n") + 1; got != 30 {
		t.Errorf("loading screen is %d lines, want 30", got)
	}
	plain := stripANSI(loading)
	if !strings.Contains(plain, "Running "+bin[:20]) { // the temp path is long enough to be cut off
		t.Errorf("loading banner missing:\n%s", plain)
	}
	if !strings.Contains(plain, "State Command Output") || !strings.Contains(plain, "$ "+bin[:20]) {
		t.Errorf("output pane should be open while loading:\n%s", plain)
	}

	m = runStateCmd(t, m, m.loadCmd())
	if m.view.outputPane.Visible() {
		t.Error("output pane should hide once the state is shown")
	}
	if got := strings.Count(m.View(), "\n") + 1; got != 30 {
		t.Errorf("loaded screen is %d lines, want 30", got)
	}
}

// Rows use the plan view's action vocabulary: data sources read (≤), a
// tainted resource is replaced on the next apply (±).
func TestStateRowsUsePlanActionSymbols(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	selectStateRow(t, &m, "module.db.aws_db_instance.main") // move the cursor off the rows checked
	view := stripANSI(m.View())
	for _, want := range []string{
		"≤ data.aws_region.current",
		"± aws_instance.web tainted, will be replaced on next apply",
		"• null_resource.k",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q in:\n%s", want, view)
		}
	}
}

func stateRowIDs(m StateModel) []string {
	var ids []string
	for _, r := range m.view.treeView.State().Rows() {
		ids = append(ids, r.ID)
	}
	return ids
}

func TestStateResourcesGroupedByTypeWithAlternatingColors(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	want := []string{
		"type:aws_db_instance", "module.db.aws_db_instance.main",
		"type:aws_instance", "aws_instance.web",
		"type:null_resource", `null_resource.k["a#b"]`,
		"type:data.aws_region", "data.aws_region.current",
	}
	if got := stateRowIDs(m); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("rows = %q, want %q (managed types A-Z, then data sources)", got, want)
	}
	var prev lipgloss.TerminalColor
	for _, r := range m.view.treeView.State().Rows() {
		info := r.Payload.(rowInfo)
		if info.kind != rowStateGroup {
			continue
		}
		if prev != nil && info.group.color == prev {
			t.Errorf("group %s has the same color as the group before it", info.group.key)
		}
		prev = info.group.color
	}
	if view := stripANSI(m.View()); !strings.Contains(view, "▼ aws_instance (1)") {
		t.Errorf("group header with count missing:\n%s", view)
	}
}

func TestStateSpaceOnGroupHeaderSelectsWholeGroup(t *testing.T) {
	two := strings.Replace(testStateJSON, `"values": {"id": "42"}, "sensitive_values": {}}`,
		`"values": {"id": "42"}, "sensitive_values": {}},
      {"address": "null_resource.z", "mode": "managed", "type": "null_resource", "name": "z",
       "provider_name": "registry.terraform.io/hashicorp/null", "schema_version": 0,
       "values": {"id": "43"}, "sensitive_values": {}}`, 1)
	m, _ := newLoadedStateModel(t, nil, two)
	selectStateRow(t, &m, "type:null_resource")
	m, _ = pressStateKey(t, m, " ")
	if !m.shared.marks[`null_resource.k["a#b"]`] || !m.shared.marks["null_resource.z"] || len(m.shared.marks) != 2 {
		t.Fatalf("space on the group header should select exactly its resources, got %v", m.shared.marks)
	}
	m, _ = pressStateKey(t, m, " ")
	if len(m.shared.marks) != 0 {
		t.Errorf("second space should unselect the group, got %v", m.shared.marks)
	}
}

// Search inside groups: a group stays while any of its resources match,
// shows only those, and opens even if the user had folded it.
func TestStateSearchFiltersInsideGroups(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	m.view.treeView.State().SetCollapsed("type:aws_instance", true)
	m = typeStateSearch(t, m, "web")
	want := []string{"type:aws_instance", "aws_instance.web"}
	if got := stateRowIDs(m); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("rows = %q, want %q", got, want)
	}
	if !strings.Contains(stripANSI(m.View()), "(1/1 matches)") {
		t.Errorf("match count should count resources, not group headers:\n%s", stripANSI(m.View()))
	}
}

func TestStateFilterShowsOnlyChosenKinds(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	m, _ = pressStateKey(t, m, "f")
	if !m.view.filtering {
		t.Fatal("f should open the filter picker in the state explorer")
	}
	if view := stripANSI(m.View()); !strings.Contains(view, "data sources") || !strings.Contains(view, "tainted") {
		t.Fatalf("state filter options missing:\n%s", view)
	}
	// Options: managed, data sources, tainted, deposed. Pick data sources.
	m, _ = pressStateKey(t, m, "j")
	m, _ = pressStateKey(t, m, " ")
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nm.(StateModel)

	var resources []string
	for _, r := range m.view.treeView.State().Rows() {
		if info := r.Payload.(rowInfo); info.kind == rowResource {
			resources = append(resources, r.ID)
		}
	}
	if strings.Join(resources, ",") != "data.aws_region.current" {
		t.Errorf("filtered to data sources, rows = %q", resources)
	}
	if view := stripANSI(m.View()); !strings.Contains(view, "Filter: data sources") {
		t.Errorf("filter status line missing:\n%s", view)
	}
}

func TestStateBracketsJumpBetweenGroups(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	selectStateRow(t, &m, "type:aws_db_instance")
	m, _ = pressStateKey(t, m, "]")
	if id, _ := m.view.treeView.State().SelectedID(); id != "type:aws_instance" {
		t.Errorf("] went to %q, want the next group header", id)
	}
	m, _ = pressStateKey(t, m, "[")
	if id, _ := m.view.treeView.State().SelectedID(); id != "type:aws_db_instance" {
		t.Errorf("[ went to %q, want the previous group header", id)
	}
	m, _ = pressStateKey(t, m, "[") // already the first group: stays
	if id, _ := m.view.treeView.State().SelectedID(); id != "type:aws_db_instance" {
		t.Errorf("[ on the first group moved to %q", id)
	}
}

// Regression: an applied search, an active filter or a sort status line
// each added 2 lines the layout didn't budget for, so both views grew
// past the terminal and pushed the title off the top.
func TestViewsFitTerminalWithSearchFilterAndSortActive(t *testing.T) {
	const height = 30
	lines := func(v string) int { return strings.Count(v, "\n") + 1 }

	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 120, Height: height})
	m = typeStateSearch(t, nm.(StateModel), "aws")
	if got := lines(m.View()); got != height {
		t.Errorf("state view with search is %d lines, want %d", got, height)
	}
	m, _ = pressStateKey(t, m, "f")
	m, _ = pressStateKey(t, m, " ")
	nm, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nm.(StateModel)
	m, _ = pressStateKey(t, m, "s")
	m, _ = pressStateKey(t, m, "j")
	nm, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nm.(StateModel)
	if got := lines(m.View()); got != height {
		t.Errorf("state view with search+filter+sort is %d lines, want %d", got, height)
	}
	m, _ = pressStateKey(t, m, "esc") // clears the filter
	if got := lines(m.View()); got != height {
		t.Errorf("state view after clearing the filter is %d lines, want %d", got, height)
	}

	pm, _ := NewModel(simplePlan(), "").Update(tea.WindowSizeMsg{Width: 120, Height: height})
	for _, k := range []string{"/", "n", "u", "l"} {
		pm, _ = pm.(Model).Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)})
	}
	pm, _ = pm.(Model).Update(tea.KeyMsg{Type: tea.KeyEnter})
	if got := lines(pm.(Model).View()); got != height {
		t.Errorf("plan view with search is %d lines, want %d", got, height)
	}
}

func typeInto(t *testing.T, m StateModel, text string) StateModel {
	t.Helper()
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlU}) // clear the prefill
	m = nm.(StateModel)
	for _, r := range text {
		nm, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = nm.(StateModel)
	}
	return m
}

func TestStateMoveRenamesOneResourceThenReloads(t *testing.T) {
	m, log := newLoadedStateModel(t, []string{"-state=prod.tfstate"}, testStateJSON)
	selectStateRow(t, &m, "aws_instance.web")
	m, _ = pressStateKey(t, m, "M")
	if !m.moving || m.moveInput.Value() != "aws_instance.web" {
		t.Fatalf("M should open the prompt prefilled with the address, got moving=%v %q", m.moving, m.moveInput.Value())
	}
	if view := stripANSI(m.View()); !strings.Contains(view, "Move aws_instance.web to:") {
		t.Errorf("prompt missing:\n%s", view)
	}
	m = typeInto(t, m, "aws_instance.frontend")
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nm.(StateModel)
	if m.confirmOp != runner.StateOpMove {
		t.Fatalf("enter should ask for confirmation, confirmOp = %q (flash %q)", m.confirmOp, m.flash)
	}
	if view := stripANSI(m.View()); !strings.Contains(view, "no infrastructure changes") {
		t.Errorf("move confirmation should say infrastructure is untouched:\n%s", view)
	}
	m, cmd := pressStateKey(t, m, "y")
	m = runStateCmd(t, m, cmd)

	want := []string{
		"show -json prod.tfstate",
		"state mv -state=prod.tfstate aws_instance.web aws_instance.frontend",
		"show -json prod.tfstate",
	}
	if got := readStateCalls(t, log); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("calls =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestStateMoveSelectionIntoModuleKeepsEachLocalAddress(t *testing.T) {
	m, log := newLoadedStateModel(t, nil, testStateJSON)
	for _, a := range []string{"aws_instance.web", "module.db.aws_db_instance.main"} {
		selectStateRow(t, &m, a)
		m, _ = pressStateKey(t, m, " ")
	}
	m, _ = pressStateKey(t, m, "M")
	m = typeInto(t, m, "module.app")
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m, cmd := pressStateKey(t, nm.(StateModel), "y")
	runStateCmd(t, m, cmd)

	calls := strings.Join(readStateCalls(t, log), "\n")
	for _, want := range []string{
		"state mv module.db.aws_db_instance.main module.app.aws_db_instance.main",
		"state mv aws_instance.web module.app.aws_instance.web",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing %q in calls:\n%s", want, calls)
		}
	}
}

func TestStateMoveRejectsBadDestinationsAndKeepsPromptOpen(t *testing.T) {
	m, log := newLoadedStateModel(t, nil, testStateJSON)
	selectStateRow(t, &m, "aws_instance.web")
	m, _ = pressStateKey(t, m, "M")
	m = typeInto(t, m, "data.aws_region.current") // already exists
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nm.(StateModel)
	if !m.moving || m.confirmOp != "" || !strings.Contains(m.flash, "already exists") {
		t.Fatalf("existing destination: moving=%v confirm=%q flash=%q", m.moving, m.confirmOp, m.flash)
	}
	nm, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = nm.(StateModel)
	if m.moving {
		t.Error("esc should close the prompt")
	}
	if calls := readStateCalls(t, log); len(calls) != 1 {
		t.Errorf("nothing but the initial read should have run, got %q", calls)
	}

	byAddr := m.resourcesByAddress()
	if _, problem := planMoves(byAddr, []string{"aws_instance.web", "null_resource.k[\"a#b\"]"}, "app"); problem == "" {
		t.Error("a module destination without module. should be rejected")
	}
}

// reviewStateJSON holds an id with a newline and terminal escape, plus
// empty and null containers, which the row/leaf renderers must not
// mistake for each other or let break the one-line row layout.
const reviewStateJSON = `{"format_version":"1.0","terraform_version":"1.9.5","values":{"root_module":{"resources":[
{"address":"aws_instance.web","mode":"managed","type":"aws_instance","name":"web","provider_name":"p","schema_version":1,
 "values":{"id":"i-0abc\nline2\u001b[31mred","tags":{},"ports":[],"note":null},"sensitive_values":{}},
{"address":"aws_instance.other","mode":"managed","type":"aws_instance","name":"other","provider_name":"p","schema_version":1,
 "values":{"id":"i-zzz"},"sensitive_values":{}}
]}}}`

func TestStateExplorerIDFlagShowsOnlyResourceWithThatID(t *testing.T) {
	m, _ := newLoadedStateModel(t, []string{"-id=i-zzz"}, reviewStateJSON)
	var resources []string
	for _, r := range m.view.treeView.State().Rows() {
		if r.ID == "aws_instance.web" || r.ID == "aws_instance.other" {
			resources = append(resources, r.ID)
		}
	}
	if len(resources) != 1 || resources[0] != "aws_instance.other" {
		t.Fatalf("resource rows with -id=i-zzz = %v, want only aws_instance.other", resources)
	}
}

func TestStateExplorerEmptyMapAndListDoNotRenderAsNull(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, reviewStateJSON)
	m, _ = pressStateKey(t, m, "E")
	out := stripANSI(m.View())
	for _, want := range []string{"tags = {}", "ports = []", "note = null"} {
		if !strings.Contains(out, want) {
			t.Errorf("expanded state view missing %q:\n%s", want, out)
		}
	}
}

func TestStateExplorerResourceIDWithNewlineStaysOnOneRow(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, reviewStateJSON)
	out := m.View()
	if strings.Contains(out, "\x1b[31mred") {
		t.Fatalf("raw terminal escape from the resource id reached the screen")
	}
	plain := stripANSI(out)
	if !strings.Contains(plain, `i-0abc\nline2\x1b[31mred`) {
		t.Fatalf("resource row should show the id with control characters escaped:\n%s", plain)
	}
	if n := len(strings.Split(out, "\n")); n != 40 {
		t.Fatalf("view is %d lines, want exactly the 40-line terminal", n)
	}
}

// deposedStateJSON is a failed create_before_destroy replacement: the
// current object and a deposed one share an address, as `show -json`
// reports them.
const deposedStateJSON = `{"format_version":"1.0","terraform_version":"1.9.5","values":{"root_module":{"resources":[
{"address":"aws_instance.web","mode":"managed","type":"aws_instance","name":"web","provider_name":"p","schema_version":1,
 "values":{"id":"i-new","ami":"ami-2"},"sensitive_values":{}},
{"address":"aws_instance.web","mode":"managed","type":"aws_instance","name":"web","provider_name":"p","schema_version":1,
 "values":{"id":"i-old","ami":"ami-1"},"sensitive_values":{},"deposed_key":"00000001"}
]}}}`

const deposedRowID = "aws_instance.web#deposed:00000001"

func TestStateExplorerDeposedObjectGetsItsOwnRow(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, deposedStateJSON)
	ids := map[string]int{}
	for _, r := range m.view.treeView.State().Rows() {
		ids[r.ID]++
	}
	for id, n := range ids {
		if n > 1 {
			t.Errorf("row ID %q appears %d times; every row needs a unique ID", id, n)
		}
	}
	if ids["aws_instance.web"] != 1 || ids[deposedRowID] != 1 {
		t.Fatalf("want one current and one deposed row, got IDs %v", ids)
	}
	view := stripANSI(m.View())
	if !strings.Contains(view, "1 resource, 1 deposed") {
		t.Errorf("header should count the deposed object apart from resources:\n%s", view)
	}
	if !strings.Contains(view, "- aws_instance.web deposed object 00000001, will be destroyed on next apply") {
		t.Errorf("deposed row should carry the destroy symbol and note:\n%s", view)
	}

	// Expanding the deposed object must not expand the current one.
	selectStateRow(t, &m, deposedRowID)
	m, _ = pressStateKey(t, m, "l")
	nav := m.view.treeView.State()
	if nav.IsCollapsed(deposedRowID) || !nav.IsCollapsed("aws_instance.web") {
		t.Fatalf("expanding the deposed row changed the wrong fold: deposed collapsed=%v current collapsed=%v",
			nav.IsCollapsed(deposedRowID), nav.IsCollapsed("aws_instance.web"))
	}
	if view := stripANSI(m.View()); !strings.Contains(view, `"i-old"`) || strings.Contains(view, `"i-new"`) {
		t.Errorf("expanded deposed row should show only the deposed object's values:\n%s", view)
	}
}

func TestStateExplorerDeposedRowActionsTargetAddressOnce(t *testing.T) {
	m, log := newLoadedStateModel(t, nil, deposedStateJSON)
	selectStateRow(t, &m, deposedRowID)
	m, _ = pressStateKey(t, m, " ")
	selectStateRow(t, &m, "aws_instance.web")
	m, _ = pressStateKey(t, m, " ") // unmark: both rows share the address mark
	m, _ = pressStateKey(t, m, " ")
	if got := m.targets(); strings.Join(got, ",") != "aws_instance.web" {
		t.Fatalf("targets() = %q, want the address once", got)
	}
	m, _ = pressStateKey(t, m, "D")
	m, cmd := pressStateKey(t, m, "y")
	m = runStateCmd(t, m, cmd)
	calls := readStateCalls(t, log)
	var rm []string
	for _, c := range calls {
		if strings.HasPrefix(c, "state rm") {
			rm = append(rm, c)
		}
	}
	if len(rm) != 1 || rm[0] != "state rm aws_instance.web" {
		t.Errorf("state rm calls = %q, want one `state rm aws_instance.web`", rm)
	}
}

func TestStateFilterDeposedShowsOnlyDeposedObjects(t *testing.T) {
	m, _ := newLoadedStateModel(t, nil, deposedStateJSON)
	m, _ = pressStateKey(t, m, "f")
	for range 3 { // managed, data sources, tainted, deposed
		m, _ = pressStateKey(t, m, "j")
	}
	m, _ = pressStateKey(t, m, " ")
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nm.(StateModel)
	var resources []string
	for _, r := range m.view.treeView.State().Rows() {
		if info := r.Payload.(rowInfo); info.kind == rowResource {
			resources = append(resources, r.ID)
		}
	}
	if strings.Join(resources, ",") != deposedRowID {
		t.Errorf("deposed filter rows = %q, want only the deposed object", resources)
	}
}

// captureClipboard redirects copyToClipboard for the rest of the test
// and returns a func decoding what was last copied from its OSC 52
// sequence.
func captureClipboard(t *testing.T) func() string {
	t.Helper()
	t.Setenv("TMUX", "")
	var buf strings.Builder
	old := clipboardOut
	clipboardOut = &buf
	t.Cleanup(func() { clipboardOut = old })
	return func() string {
		s := buf.String()
		i := strings.LastIndex(s, "]52;c;")
		if i < 0 {
			t.Fatalf("no OSC 52 sequence written: %q", s)
		}
		payload := strings.TrimRight(s[i+len("]52;c;"):], "\a\x1b\\")
		b, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			t.Fatalf("decoding OSC 52 payload %q: %v", payload, err)
		}
		return string(b)
	}
}

func TestStateExplorerYCopiesMarkedAddresses(t *testing.T) {
	copied := captureClipboard(t)
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	selectStateRow(t, &m, "aws_instance.web")
	m, _ = pressStateKey(t, m, " ")
	selectStateRow(t, &m, "module.db.aws_db_instance.main")
	m, _ = pressStateKey(t, m, " ")
	m, _ = pressStateKey(t, m, "y")
	if got := copied(); got != "aws_instance.web\nmodule.db.aws_db_instance.main" {
		t.Errorf("y copied %q, want both marked addresses, one per line", got)
	}
	if view := stripANSI(m.View()); !strings.Contains(view, "Copied 2 addresses") {
		t.Errorf("copy flash missing:\n%s", view)
	}
}

func TestStateExplorerShiftYCopiesJSONWithSecretsRedactedUntilRevealed(t *testing.T) {
	copied := captureClipboard(t)
	m, _ := newLoadedStateModel(t, nil, testStateJSON)
	m, _ = pressStateKey(t, m, "E")
	selectStateRow(t, &m, "module.db.aws_db_instance.main#password")
	m, _ = pressStateKey(t, m, "Y")
	got := copied()
	if !strings.Contains(got, `"id": "db-1"`) || strings.Contains(got, "hunter2") || !strings.Contains(got, "(sensitive value)") {
		t.Errorf("Y from an attribute row should copy the resource's JSON with the secret redacted, got:\n%s", got)
	}
	m, _ = pressStateKey(t, m, "x")
	m, _ = pressStateKey(t, m, "Y")
	if got := copied(); !strings.Contains(got, `"password": "hunter2"`) {
		t.Errorf("Y after x should include the revealed secret, got:\n%s", got)
	}
}

func TestStateExplorerShiftYOnDeposedRowCopiesDeposedObject(t *testing.T) {
	copied := captureClipboard(t)
	m, _ := newLoadedStateModel(t, nil, deposedStateJSON)
	selectStateRow(t, &m, deposedRowID)
	m, _ = pressStateKey(t, m, "Y")
	if got := copied(); !strings.Contains(got, "i-old") || strings.Contains(got, "i-new") {
		t.Errorf("Y on the deposed row copied the wrong object:\n%s", got)
	}
}

func TestSnippetAround(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 50) + "MATCH" + strings.Repeat("b", 50)
	tests := []struct {
		name, s   string
		at, width int
		want      string
	}{
		{"short value unchanged", "abc", 1, 10, "abc"},
		{"match in middle keeps context both sides", long, 50, 15, "…aaaaaMATCHbbbbb…"},
		{"match at start has no leading ellipsis", "MATCH" + strings.Repeat("x", 30), 0, 10, "MATCHxxxxx…"},
		{"match at end has no trailing ellipsis", strings.Repeat("x", 30) + "MATCH", 30, 10, "…xxxxxMATCH"},
		{"multibyte runes counted as runes", strings.Repeat("é", 20) + "MATCH" + strings.Repeat("é", 20), 40, 9, "…ééé" + "MATCH" + "é…"},
		{"tight width shrinks the lead so the whole match fits", long, 50, 6, "…aMATCH…"},
		{"width equal to match shows just the match", long, 50, 5, "…MATCH…"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := snippetAround(tt.s, tt.at, len("MATCH"), tt.width)
			if got != tt.want {
				t.Errorf("snippetAround(..., %d, %d) = %q, want %q", tt.at, tt.width, got, tt.want)
			}
			if !strings.Contains(got, "MATCH") && strings.Contains(tt.s, "MATCH") {
				t.Errorf("snippet lost the match: %q", got)
			}
		})
	}
}

func TestStateSearchOnLongValueShowsTrimmedSnippetWithMatch(t *testing.T) {
	arn := "arn:aws:iam::123456789012:role/" + strings.Repeat("platform-", 20) + "needle-role"
	state := `{"format_version":"1.0","terraform_version":"1.9.5","values":{"root_module":{"resources":[
{"address":"aws_iam_role.r","mode":"managed","type":"aws_iam_role","name":"r","provider_name":"p","schema_version":0,
 "values":{"id":"r","arn":"` + arn + `"},"sensitive_values":{}}]}}}`
	m, _ := newLoadedStateModel(t, nil, state)
	m, _ = pressStateKey(t, m, "/")
	for _, r := range "needle" {
		m, _ = pressStateKey(t, m, string(r))
	}
	var row string
	for _, l := range strings.Split(stripANSI(m.View()), "\n") {
		if strings.Contains(l, "aws_iam_role.r") {
			row = l
		}
	}
	if !strings.Contains(row, "needle") || !strings.Contains(row, "…") || strings.Contains(row, arn) {
		t.Errorf("search hit should show a trimmed snippet around the match, got row %q", row)
	}
}

func TestStateConfirmationWrapsInsteadOfHidingTargetsAndChoice(t *testing.T) {
	long := `module.eks.module.addons.aws_iam_role_policy_attachment.this["arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy"]`
	state := `{"format_version":"1.0","terraform_version":"1.9.5","values":{"root_module":{"child_modules":[
{"address":"module.eks.module.addons","resources":[
{"address":` + fmt.Sprintf("%q", long) + `,"mode":"managed","type":"aws_iam_role_policy_attachment","name":"this",
 "index":"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy","provider_name":"p","schema_version":0,"values":{"id":"x"},"sensitive_values":{}}]}]}}}`
	m, _ := newLoadedStateModel(t, nil, state)
	nm, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
	m = nm.(StateModel)
	selectStateRow(t, &m, long)

	check := func(what string, wants ...string) {
		t.Helper()
		out := m.View()
		if n := len(strings.Split(out, "\n")); n != 30 {
			t.Errorf("%s: view is %d lines, want the 30-line terminal", what, n)
		}
		flat := strings.Join(strings.Fields(stripANSI(out)), " ")
		for _, w := range wants {
			if !strings.Contains(flat, w) {
				t.Errorf("%s: confirmation should show %q, got:\n%s", what, w, stripANSI(out))
			}
		}
	}

	m, _ = pressStateKey(t, m, "D")
	check("remove", "AmazonEKSWorkerNodePolicy", "press 'y' to confirm", "NOT destroyed")
	m, _ = pressStateKey(t, m, "n")
	check("after cancel")

	m, _ = pressStateKey(t, m, "M")
	nm, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	m = nm.(StateModel)
	for _, r := range "module.eks.aws_iam_role_policy_attachment.moved" {
		nm, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = nm.(StateModel)
	}
	nm, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = nm.(StateModel)
	check("move", "→ module.eks.aws_iam_role_policy_attachment.moved", "press 'y' to confirm")
}

func TestStateSearchHitStaysOnScreenAfterLongModuleAddress(t *testing.T) {
	addr := `module.eks[0].module.self_managed_node_group["ng1"].aws_autoscaling_group.this[0]`
	arn := "arn:aws:autoscaling:us-east-1:123456789012:autoScalingGroup:0f1e2d3c-4b5a-6978-8f9e-0a1b2c3d4e5f:autoScalingGroupName/team-dev-ng1-20260409"
	state := `{"format_version":"1.0","terraform_version":"1.9.5","values":{"root_module":{"child_modules":[
{"address":"module.eks[0].module.self_managed_node_group[\"ng1\"]","resources":[
{"address":` + fmt.Sprintf("%q", addr) + `,"mode":"managed","type":"aws_autoscaling_group","name":"this","index":0,
 "provider_name":"p","schema_version":0,"values":{"id":"x","arn":"` + arn + `"},"sensitive_values":{}}]}]}}}`
	m, _ := newLoadedStateModel(t, nil, state)
	const width = 120
	nm, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
	m = nm.(StateModel)
	m, _ = pressStateKey(t, m, "/")
	for _, r := range "team-dev-ng1" {
		m, _ = pressStateKey(t, m, string(r))
	}
	for _, l := range strings.Split(stripANSI(m.View()), "\n") {
		if strings.Contains(l, "aws_autoscaling_group.this[0]") {
			if visible := []rune(l); len(visible) > width && !strings.Contains(string(visible[:width]), "team-dev-ng1") ||
				!strings.Contains(l, "team-dev-ng1") {
				t.Fatalf("matched value cut off past column %d:\n%q", width, l)
			}
			return
		}
	}
	t.Fatal("resource row not found")
}
