package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/CaptShanks/terraprism/internal/tfplan"
)

// StateArgs is the user's own extra arguments to a `terraprism state
// list|show|rm ...` invocation, split into the two roles they play:
// Flags are passed through to the mutating state commands (`state rm`,
// `taint`, `untaint`), and Filters are resource/module addresses that
// narrow what's shown, the way `terraform state list <address>` does.
type StateArgs struct {
	Flags   []string
	Filters []string
}

// ParseStateArgs splits raw arguments into flags (anything starting
// with "-") and address filters (everything else).
func ParseStateArgs(args []string) StateArgs {
	var sa StateArgs
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			sa.Flags = append(sa.Flags, a)
		} else if a != "" {
			sa.Filters = append(sa.Filters, a)
		}
	}
	return sa
}

// StatePath returns the value of a -state=<path> flag, or "" when the
// default/backend state should be used. Only the "=" form is recognized,
// which is the form terraform documents.
func (sa StateArgs) StatePath() string {
	for _, f := range sa.Flags {
		if v, ok := strings.CutPrefix(f, "-state="); ok {
			return v
		}
	}
	return ""
}

// IDFilter returns the value of a -id=<id> flag, or "" when none was
// given. `terraform state list -id=<id>` keeps only resources whose id
// attribute equals it; show -json has no such flag, so the state
// explorer applies it to the decoded resources instead.
func (sa StateArgs) IDFilter() string {
	for _, f := range sa.Flags {
		if v, ok := strings.CutPrefix(f, "-id="); ok {
			return v
		}
	}
	return ""
}

// mutatingFlags returns Flags minus the ones only `state list`
// understands, so they can be passed to `state rm`/`taint`/`untaint`
// without those commands rejecting them.
func (sa StateArgs) mutatingFlags() []string {
	var out []string
	for _, f := range sa.Flags {
		if strings.HasPrefix(f, "-id=") {
			continue
		}
		out = append(out, f)
	}
	return out
}

// ShowStateArgs returns the argument list ShowState passes to the
// terraform/tofu binary: `show -json`, plus the state file path when
// one was given via -state=<path>.
func ShowStateArgs(sa StateArgs) []string {
	args := []string{"show", "-json"}
	if p := sa.StatePath(); p != "" {
		args = append(args, p)
	}
	return args
}

// ShowState runs `<cmd> show -json [statefile]` once and decodes every
// resource in the state from its output -- one subprocess in total, no
// matter how many resources there are, instead of one
// `state show <address>` per resource. dir is the working directory (""
// for the current one).
func ShowState(ctx context.Context, cmd TFCommand, dir string, sa StateArgs) (*tfplan.State, error) {
	c := exec.CommandContext(ctx, string(cmd), ShowStateArgs(sa)...)
	c.Dir = dir
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return nil, &ShowError{Cmd: cmd, Stderr: stderr.Bytes(), Err: err}
	}
	st, err := tfplan.DecodeStateBytes(out)
	if err != nil {
		return nil, fmt.Errorf("%s show -json: %w", cmd, err)
	}
	return st, nil
}

// StateOp is a state-mutating operation the state explorer can run.
type StateOp string

const (
	// StateOpRemove runs `state rm`, forgetting resources without
	// destroying them.
	StateOpRemove StateOp = "rm"
	// StateOpTaint runs `taint`, forcing replacement on the next apply.
	StateOpTaint StateOp = "taint"
	// StateOpUntaint runs `untaint`, clearing a taint mark.
	StateOpUntaint StateOp = "untaint"
	// StateOpMove runs `state mv` (see RunStateMoves), renaming a
	// resource in state or moving it into or out of a module, without
	// touching real infrastructure.
	StateOpMove StateOp = "mv"
)

// StateMove is one `state mv` source/destination pair.
type StateMove struct {
	From, To string
}

// StateOpStep is one subprocess a RunStateOp call ran.
type StateOpStep struct {
	CmdLine string // the exact command line run
	Output  string // its combined stdout+stderr
}

// StateOpResult is what one RunStateOp call produced: one step per
// subprocess, in order (taint and untaint take one address each, so
// they run once per address).
type StateOpResult struct {
	Steps []StateOpStep
}

// RunStateOp runs op against addrs and returns everything it printed.
// `state rm` takes every address in one invocation; `taint`/`untaint`
// only accept one address each, so they run once per address, stopping
// at the first failure (the error says which address failed, and Steps
// still holds every invocation run up to and including it).
func RunStateOp(ctx context.Context, cmd TFCommand, dir string, sa StateArgs, op StateOp, addrs []string) (StateOpResult, error) {
	var res StateOpResult
	if len(addrs) == 0 {
		return res, errors.New("no addresses given")
	}

	var invocations [][]string
	switch op {
	case StateOpRemove:
		args := append([]string{"state", "rm"}, sa.mutatingFlags()...)
		invocations = append(invocations, append(args, addrs...))
	case StateOpTaint, StateOpUntaint:
		for _, a := range addrs {
			args := append([]string{string(op)}, sa.mutatingFlags()...)
			invocations = append(invocations, append(args, a))
		}
	default:
		return res, fmt.Errorf("unknown state operation %q", op)
	}

	return runInvocations(ctx, cmd, dir, invocations)
}

// RunStateMoves runs one `state mv <from> <to>` per move, in order,
// stopping at the first failure (the error names the failing command;
// Steps holds every invocation run up to and including it).
func RunStateMoves(ctx context.Context, cmd TFCommand, dir string, sa StateArgs, moves []StateMove) (StateOpResult, error) {
	if len(moves) == 0 {
		return StateOpResult{}, errors.New("no moves given")
	}
	var invocations [][]string
	for _, mv := range moves {
		if mv.From == "" || mv.To == "" {
			return StateOpResult{}, fmt.Errorf("state mv needs a source and a destination, got %q -> %q", mv.From, mv.To)
		}
		args := append([]string{"state", "mv"}, sa.mutatingFlags()...)
		invocations = append(invocations, append(args, mv.From, mv.To))
	}
	return runInvocations(ctx, cmd, dir, invocations)
}

// runInvocations runs each argument list as one subprocess, stopping at
// the first failure.
func runInvocations(ctx context.Context, cmd TFCommand, dir string, invocations [][]string) (StateOpResult, error) {
	var res StateOpResult
	for _, args := range invocations {
		line := strings.Join(append([]string{string(cmd)}, args...), " ")
		c := exec.CommandContext(ctx, string(cmd), args...)
		c.Dir = dir
		b, err := c.CombinedOutput()
		res.Steps = append(res.Steps, StateOpStep{CmdLine: line, Output: string(b)})
		if err != nil {
			return res, fmt.Errorf("%s: %w", line, err)
		}
	}
	return res, nil
}
