package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fakeStateTFScript records each invocation's arguments (one line per
// call) to $FAKE_TF_LOG, and fails any invocation whose arguments
// contain $FAKE_TF_FAIL_ON.
const fakeStateTFScript = `#!/bin/sh
echo "$*" >> "$FAKE_TF_LOG"
if [ -n "$FAKE_TF_FAIL_ON" ]; then
  case "$*" in
    *"$FAKE_TF_FAIL_ON"*) echo "boom: $*"; exit 1 ;;
  esac
fi
case "$1" in
  show)
    printf '%s' "$FAKE_TF_SHOW_STDOUT"
    printf '%s' "$FAKE_TF_SHOW_STDERR" >&2
    exit "${FAKE_TF_SHOW_EXIT:-0}"
    ;;
esac
echo "ok: $*"
`

const validStateJSON = `{"format_version":"1.0","terraform_version":"1.9.5","values":{"root_module":{"resources":[{"address":"null_resource.a","mode":"managed","type":"null_resource","name":"a","provider_name":"registry.terraform.io/hashicorp/null","schema_version":0,"values":{"id":"1"},"sensitive_values":{}}]}}}`

func writeFakeStateTF(t *testing.T) (bin, log string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "faketf")
	if err := os.WriteFile(bin, []byte(fakeStateTFScript), 0o755); err != nil {
		t.Fatalf("writing fake tf script: %v", err)
	}
	log = filepath.Join(dir, "calls.log")
	t.Setenv("FAKE_TF_LOG", log)
	return bin, log
}

func readCalls(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("reading call log: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestParseStateArgs(t *testing.T) {
	t.Parallel()
	sa := ParseStateArgs([]string{"-state=prod.tfstate", "module.vpc", "-lock=false", "aws_instance.web"})
	if !reflect.DeepEqual(sa.Flags, []string{"-state=prod.tfstate", "-lock=false"}) {
		t.Errorf("Flags = %v", sa.Flags)
	}
	if !reflect.DeepEqual(sa.Filters, []string{"module.vpc", "aws_instance.web"}) {
		t.Errorf("Filters = %v", sa.Filters)
	}
	if sa.StatePath() != "prod.tfstate" {
		t.Errorf("StatePath = %q", sa.StatePath())
	}
}

func TestShowStateArgsPassesStateFileAsPositional(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{"default state", nil, []string{"show", "-json"}},
		{"state file", []string{"-state=a.tfstate"}, []string{"show", "-json", "a.tfstate"}},
		{"filters are not passed", []string{"module.vpc"}, []string{"show", "-json"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ShowStateArgs(ParseStateArgs(tt.args)); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ShowStateArgs = %v, want %v", got, tt.want)
			}
		})
	}
}

// The whole point of ShowState: one subprocess for the entire state,
// however many resources it holds.
func TestShowStateRunsExactlyOneSubprocess(t *testing.T) {
	bin, log := writeFakeStateTF(t)
	t.Setenv("FAKE_TF_SHOW_STDOUT", validStateJSON)

	st, err := ShowState(context.Background(), TFCommand(bin), "", StateArgs{})
	if err != nil {
		t.Fatalf("ShowState: %v", err)
	}
	if len(st.Resources) != 1 || st.Resources[0].Address != "null_resource.a" {
		t.Fatalf("unexpected resources: %+v", st.Resources)
	}
	calls := readCalls(t, log)
	if len(calls) != 1 || calls[0] != "show -json" {
		t.Errorf("calls = %q, want exactly one \"show -json\"", calls)
	}
}

func TestShowStateSurfacesStderrOnFailure(t *testing.T) {
	bin, _ := writeFakeStateTF(t)
	t.Setenv("FAKE_TF_SHOW_STDERR", "Error: backend not initialized")
	t.Setenv("FAKE_TF_SHOW_EXIT", "1")

	_, err := ShowState(context.Background(), TFCommand(bin), "", StateArgs{})
	var showErr *ShowError
	if !errors.As(err, &showErr) {
		t.Fatalf("err = %v, want *ShowError", err)
	}
	if !strings.Contains(err.Error(), "backend not initialized") {
		t.Errorf("error should include stderr, got: %v", err)
	}
}

func TestShowStateRejectsInvalidJSON(t *testing.T) {
	bin, _ := writeFakeStateTF(t)
	t.Setenv("FAKE_TF_SHOW_STDOUT", "not json")

	if _, err := ShowState(context.Background(), TFCommand(bin), "", StateArgs{}); err == nil {
		t.Fatal("expected a decode error")
	}
}

func TestRunStateOpRemoveTakesAllAddressesInOneCall(t *testing.T) {
	bin, log := writeFakeStateTF(t)
	sa := ParseStateArgs([]string{"-state=a.tfstate", "-id=xyz"})

	res, err := RunStateOp(context.Background(), TFCommand(bin), "", sa, StateOpRemove, []string{"a.x", "b.y"})
	if err != nil {
		t.Fatalf("RunStateOp: %v", err)
	}
	calls := readCalls(t, log)
	want := []string{"state rm -state=a.tfstate a.x b.y"}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("calls = %q, want %q (-id= is state-list-only and must be dropped)", calls, want)
	}
	if len(res.Steps) != 1 || !strings.HasSuffix(res.Steps[0].CmdLine, "state rm -state=a.tfstate a.x b.y") {
		t.Fatalf("Steps = %+v", res.Steps)
	}
	if !strings.Contains(res.Steps[0].Output, "ok: state rm") {
		t.Errorf("Output = %q", res.Steps[0].Output)
	}
}

func TestRunStateOpTaintRunsOncePerAddressWithFlags(t *testing.T) {
	bin, log := writeFakeStateTF(t)
	sa := ParseStateArgs([]string{"-state=a.tfstate"})

	if _, err := RunStateOp(context.Background(), TFCommand(bin), "", sa, StateOpTaint, []string{"a.x", "b.y"}); err != nil {
		t.Fatalf("RunStateOp: %v", err)
	}
	want := []string{"taint -state=a.tfstate a.x", "taint -state=a.tfstate b.y"}
	if got := readCalls(t, log); !reflect.DeepEqual(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
}

func TestRunStateOpStopsAtFirstFailureAndKeepsOutput(t *testing.T) {
	bin, log := writeFakeStateTF(t)
	t.Setenv("FAKE_TF_FAIL_ON", "b.y")

	res, err := RunStateOp(context.Background(), TFCommand(bin), "", StateArgs{}, StateOpUntaint, []string{"a.x", "b.y", "c.z"})
	if err == nil || !strings.Contains(err.Error(), "b.y") {
		t.Fatalf("err = %v, want failure naming b.y", err)
	}
	if got := readCalls(t, log); len(got) != 2 {
		t.Errorf("calls = %q, want 2 (stop after the failing one)", got)
	}
	if len(res.Steps) != 2 {
		t.Fatalf("Steps = %+v, want both invocations", res.Steps)
	}
	if !strings.Contains(res.Steps[0].Output, "ok: untaint a.x") || !strings.Contains(res.Steps[1].Output, "boom: untaint b.y") {
		t.Errorf("each step should carry its own output, got %+v", res.Steps)
	}
}

func TestRunStateOpRejectsEmptyAddressList(t *testing.T) {
	t.Parallel()
	if _, err := RunStateOp(context.Background(), TFCommand("unused"), "", StateArgs{}, StateOpRemove, nil); err == nil {
		t.Fatal("expected an error for no addresses")
	}
}

func TestRunStateMovesRunsOncePerPairWithFlags(t *testing.T) {
	bin, log := writeFakeStateTF(t)
	sa := ParseStateArgs([]string{"-state=a.tfstate", "-id=xyz"})
	moves := []StateMove{{"aws_s3_bucket.a", "module.data.aws_s3_bucket.a"}, {"aws_s3_bucket.b", "module.data.aws_s3_bucket.b"}}

	res, err := RunStateMoves(context.Background(), TFCommand(bin), "", sa, moves)
	if err != nil {
		t.Fatalf("RunStateMoves: %v", err)
	}
	want := []string{
		"state mv -state=a.tfstate aws_s3_bucket.a module.data.aws_s3_bucket.a",
		"state mv -state=a.tfstate aws_s3_bucket.b module.data.aws_s3_bucket.b",
	}
	if got := readCalls(t, log); !reflect.DeepEqual(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
	if len(res.Steps) != 2 {
		t.Errorf("Steps = %+v", res.Steps)
	}
}

func TestRunStateMovesStopsAtFirstFailure(t *testing.T) {
	bin, log := writeFakeStateTF(t)
	t.Setenv("FAKE_TF_FAIL_ON", "b.y")
	moves := []StateMove{{"a.x", "a.x2"}, {"b.y", "b.y2"}, {"c.z", "c.z2"}}
	if _, err := RunStateMoves(context.Background(), TFCommand(bin), "", StateArgs{}, moves); err == nil || !strings.Contains(err.Error(), "b.y") {
		t.Fatalf("err = %v, want failure naming b.y", err)
	}
	if got := readCalls(t, log); len(got) != 2 {
		t.Errorf("calls = %q, want 2 (stop after the failing one)", got)
	}
}

func TestRunStateMovesRejectsEmptyAddresses(t *testing.T) {
	t.Parallel()
	for _, moves := range [][]StateMove{nil, {{"a.x", ""}}, {{"", "a.y"}}} {
		if _, err := RunStateMoves(context.Background(), TFCommand("unused"), "", StateArgs{}, moves); err == nil {
			t.Errorf("RunStateMoves(%v): expected an error", moves)
		}
	}
}

func TestStateArgsIDFilter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"none", []string{"module.vpc", "-state=x.tfstate"}, ""},
		{"set", []string{"-id=i-0abc", "module.vpc"}, "i-0abc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ParseStateArgs(tt.args).IDFilter(); got != tt.want {
				t.Errorf("IDFilter() = %q, want %q", got, tt.want)
			}
		})
	}
}
