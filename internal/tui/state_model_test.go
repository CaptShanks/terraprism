package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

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
		"4 resources",
		"1 data sources",
		"1 modules",
		"1 tainted",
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

	rows := m.view.treeView.State().Rows()
	if len(rows) == 0 || rows[0].ID != "aws_instance.web" {
		ids := make([]string, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		t.Errorf("search by id rows = %q, want aws_instance.web first", ids)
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

// BenchmarkStateExplorerKeystroke measures one cursor move plus a full
// re-render on a 2,000-resource state, i.e. per-keystroke latency.
func BenchmarkStateExplorerKeystroke(b *testing.B) {
	st, err := tfplan.DecodeStateBytes([]byte(largeStateJSON(2000)))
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
	selectStateRow(t, &m, "data.aws_region.current")
	m, _ = pressStateKey(t, m, " ")
	selectStateRow(t, &m, "module.db.aws_db_instance.main")
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlAt})
	m = nm.(StateModel)

	want := []string{"data.aws_region.current", `null_resource.k["a#b"]`, "module.db.aws_db_instance.main"}
	if got := m.targets(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("targets after range mark = %q, want %q", got, want)
	}
	if m.shared.marks["aws_instance.web"] {
		t.Error("resource above the anchor must not be marked")
	}
}
