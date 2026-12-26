package cli

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lunar-photon/cluster/internal/lifecycle"
	"github.com/lunar-photon/cluster/internal/remote"
	"github.com/lunar-photon/cluster/internal/slurm"
)

func TestJobKind(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{"python", "fit.py", "--all"}, "fit"},
		{[]string{"python3 -u scripts/run_model.py --n 5"}, "run_model"},
		{[]string{"./run.sh"}, "run"},
		{[]string{"bash", "jobs/make plots.sh"}, "make_plots"},
		{[]string{"uv", "run", "train.py"}, "train"},
		{[]string{"python", "-m", "pkg.cli"}, "pkg"},
		{[]string{"echo hi"}, "echo"},
	} {
		if got := jobKind(tc.argv); got != tc.want {
			t.Errorf("jobKind(%q) = %q, want %q", tc.argv, got, tc.want)
		}
	}
}

func TestRemoteDirExpr(t *testing.T) {
	for in, want := range map[string]string{
		"projects/demo": `"$HOME"/projects/demo`,
		"~/demo":        `"$HOME"/demo`,
		"/scratch/demo": `/scratch/demo`,
		"my dir":        `"$HOME"/'my dir'`,
	} {
		if got := remoteDirExpr(in); got != want {
			t.Errorf("remoteDirExpr(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestExports(t *testing.T) {
	got, err := exports([]string{"SEED=3", "TITLE=it's a = b"})
	if err != nil || got != "export SEED=3\nexport TITLE="+remote.Quote("it's a = b")+"\n" {
		t.Errorf("got %q, %v", got, err)
	}
	for _, bad := range []string{"SEED", "=3", "A-B=1", "X;rm=1"} {
		if _, err := exports([]string{bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestProjectPath(t *testing.T) {
	for in, want := range map[string]string{"results/": "results", "./a/b": "a/b", "a/../b": "b",
		"../x": "", "/etc": "", ".": "", "a/../..": ""} {
		if got, err := projectPath(in); got != want || (want == "") != (err != nil) {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
	}
}

func TestNewerFilter(t *testing.T) {
	var out bytes.Buffer
	w := &newerFilter{out: &out}
	for _, chunk := range []string{"  10%\rout/a.t", "xt is newer\n 100%\r\nb is newer\n"} {
		fmt.Fprint(w, chunk)
	}
	if got := strings.Join(w.Newer, ","); got != "out/a.txt,b" {
		t.Errorf("newer: %q", got)
	}
	if out.String() != "  10%\r 100%\r\n" {
		t.Errorf("passed on: %q", out.String())
	}
}

func TestExitCode(t *testing.T) {
	failed, unknown, ok := slurm.Accounting{State: "FAILED"}, slurm.Accounting{State: slurm.StateUnknown}, slurm.Accounting{State: "COMPLETED"}
	for _, tc := range []struct {
		err  error
		want int
	}{
		{errors.New("other"), 1},
		{&lifecycle.PolicyError{Msg: "x"}, 3},
		{fmt.Errorf("a: %w", &lifecycle.RefusedError{Msg: "x"}), 3},
		{fmt.Errorf("a: %w", remote.ErrConnection), 4},
		{errInterrupted, 130},
		{errSubmitUnknown, 5},
		{outcomeErr([]slurm.Accounting{ok, unknown}), 5},
		{outcomeErr([]slurm.Accounting{unknown, failed}), 6},
	} {
		if got := exitCode(tc.err); got != tc.want {
			t.Errorf("%v: %d, want %d", tc.err, got, tc.want)
		}
	}
	if err := outcomeErr([]slurm.Accounting{ok}); err != nil {
		t.Error(err)
	}
}
