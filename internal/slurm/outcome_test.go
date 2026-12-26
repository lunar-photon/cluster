package slurm

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lunar-photon/cluster/internal/config"
)

func rec(id, state, code string) string {
	return strings.Join([]string{id, "fit", "short", state, code, "0:3700", "0:7200", "4", "", "",
		"2026-12-26T10:00:00", "2026-12-26T11:01:40", "/home/me"}, sep) + "\n"
}

func TestParseOutcomes(t *testing.T) {
	control := "JobId=2 JobName=fit JobState=TIMEOUT ExitCode=0:0 RunTime=02:00:00 TimeLimit=02:00:00 Partition=short\n" +
		"JobId=5 JobName=fit JobState=PENDING ExitCode=0:0 RunTime=00:00:00 Partition=short\n"
	out := "motd\n##SACCT\n" + rec("1", "RUNNING", "0:0") + rec("3", "COMPLETED", "0:0") + rec("7_1", "COMPLETED", "0:0") +
		"##SCONTROL\n" + control + "##RECORD\n" + rec("1", "COMPLETED", "0:0") + rec("3", "FAILED", "7:0") +
		rec("5", "COMPLETED", "0:0") + rec("8_1", "COMPLETED", "0:0")
	acc := parseOutcomes(out)

	for id, want := range map[string]string{
		"1": "COMPLETED", // sacct lags: the record knows the end
		"2": "TIMEOUT",   // only the controller saw it killed
		"3": "FAILED",    // they disagree: the failure counts
		"4": "",          // nothing knows it
		"5": "",          // requeued: the record is of the earlier run
		"7": "COMPLETED", // an array sacct lists
		"8": "",          // an array known from records only: a killed task wouldn't show
	} {
		known, missing := Outcomes([]string{id}, acc)
		got := ""
		if len(missing) == 0 {
			got = known[0].State
		}
		if got != want {
			t.Errorf("job %s: got %q, want %q", id, got, want)
		}
	}
	if known, _ := Outcomes([]string{"1"}, acc); known[0].Elapsed != 3700*time.Second {
		t.Errorf("run time %v", known[0].Elapsed)
	}
	if !(Accounting{State: StateUnknown}).Failed() {
		t.Error("an unknown end must not pass for success")
	}
}

// TestJobScript runs the batch script itself, without Slurm.
func TestJobScript(t *testing.T) {
	run := func(line string, limit time.Duration, term bool) Accounting {
		t.Helper()
		home := t.TempDir()
		cmd := exec.Command("bash", "-s")
		cmd.Stdin = strings.NewReader(JobScript("export GREETING='a b'\n", `"$HOME"`, line))
		now := time.Now()
		cmd.Env = append(os.Environ(), "HOME="+home, "SLURM_JOB_ID=42", "SLURM_ARRAY_JOB_ID=", "SLURM_JOB_NAME=fit",
			"SLURM_JOB_PARTITION=short", "SLURM_CPUS_ON_NODE=4", "SLURM_SUBMIT_DIR=/x",
			"SLURM_JOB_START_TIME="+strconv.FormatInt(now.Unix(), 10),
			"SLURM_JOB_END_TIME="+strconv.FormatInt(now.Add(limit).Unix(), 10))
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if term {
			for i := 0; i < 100; i++ { // until the line runs
				if _, err := os.Stat(filepath.Join(home, "up")); err == nil {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
		_ = cmd.Wait()
		data, _ := os.ReadFile(filepath.Join(home, ".cluster", "jobs", "42"))
		acc := ParseAccounting(string(data))
		if len(acc) != 1 {
			t.Fatalf("%q left no record: %q", line, data)
		}
		return acc[0]
	}
	for _, tc := range []struct {
		line  string
		limit time.Duration
		term  bool
		state string
		code  string
	}{
		{"true", time.Hour, false, "COMPLETED", "0:0"},
		{"exit 7", time.Hour, false, "FAILED", "7:0"},
		{"exec false", time.Hour, false, "FAILED", "1:0"},
		{`[ "$GREETING" = "a b" ] # comment`, time.Hour, false, "COMPLETED", "0:0"},
		{"touch up; sleep 30", time.Hour, true, "CANCELLED", "143:0"},
		{"touch up; sleep 30", time.Second, true, "TIMEOUT", "143:0"},
	} {
		if a := run(tc.line, tc.limit, tc.term); a.State != tc.state || a.ExitCode != tc.code || a.AllocCPUs != 4 || a.End.IsZero() {
			t.Errorf("%q: got %+v, want %s %s", tc.line, a, tc.state, tc.code)
		}
	}
}

func TestCanStart(t *testing.T) {
	node := func(state string, alloc int) *Node {
		return &Node{State: state, CPUs: 32, CPUAlloc: alloc, MemMB: 64000}
	}
	s := Summary{PartitionInfo: &PartitionInfo{Nodes: []*Node{node("MIXED", 20), node("IDLE", 0), node("IDLE+DRAIN", 0)}}}
	for _, tc := range []struct {
		cpus, nodes, gpus int
		mem               string
		want              bool
	}{
		{12, 2, 0, "", true}, {13, 2, 0, "", false}, {32, 1, 0, "60G", true}, {32, 1, 0, "70G", false}, {1, 1, 1, "", false},
	} {
		r := Request{Nodes: tc.nodes, Slurm: config.Slurm{CPUs: tc.cpus, GPUs: tc.gpus, Mem: tc.mem}}
		if got := s.CanStart(r); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
}
