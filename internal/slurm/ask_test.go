package slurm

import (
	"testing"

	"github.com/lunar-photon/cluster/internal/config"
)

func TestAsk(t *testing.T) {
	for _, tc := range []struct {
		extra []string
		want  Ask
	}{
		{nil, Ask{Name: "x", Partition: "short", Time: "10", CPUs: 4, Jobs: 1, Uncounted: ""}},
		{[]string{"--partition=long", "-t", "60", "--cpus-per-task=8"}, Ask{Name: "x", Partition: "long", Time: "60", CPUs: 8, Jobs: 1, Uncounted: ""}},
		{[]string{"-plong", "-J", "y", "-c2"}, Ask{Name: "y", Partition: "long", Time: "10", CPUs: 2, Jobs: 1, Uncounted: ""}},
		{[]string{"--part=long", "--arr", "1-10"}, Ask{Name: "x", Partition: "long", Time: "10", CPUs: 4, Jobs: 10, Uncounted: ""}}, // Slurm takes abbreviations
		{[]string{"-Hp", "long"}, Ask{Name: "x", Partition: "long", Time: "10", CPUs: 4, Jobs: 1, Uncounted: ""}},
		{[]string{"--nodes=2-3", "--ntasks-per-node=2"}, Ask{Name: "x", Partition: "short", Time: "10", CPUs: 24, Jobs: 1, Uncounted: ""}},
		{[]string{"-n", "5", "--array=1-10:2,15%4"}, Ask{Name: "x", Partition: "short", Time: "10", CPUs: 20, Jobs: 6, Uncounted: ""}},
		{[]string{"--exclusive"}, Ask{Name: "x", Partition: "short", Time: "10", CPUs: 4, Jobs: 1, Uncounted: "--exclusive"}},
		{[]string{"--begin=now+1hour", "--time-min=5", "--mem=1G"}, Ask{Name: "x", Partition: "short", Time: "10", CPUs: 4, Jobs: 1, Uncounted: ""}},
	} {
		r := Request{Name: "x", Slurm: config.Slurm{Partition: "short", Time: "10", CPUs: 4, Extra: tc.extra}}
		got := r.Ask()
		got.MemMB, got.GPUs, got.Nodes = 0, 0, 0 // TestAskMemGPU
		if got != tc.want {
			t.Errorf("%q: got %+v, want %+v", tc.extra, got, tc.want)
		}
	}
	for id, want := range map[string]int{"12": 1, "12_3": 1, "12_[4-10%2]": 7, "12_[1,3,5-6]": 4} {
		if got := (Job{ID: id}).Tasks(); got != want {
			t.Errorf("%s: %d tasks, want %d", id, got, want)
		}
	}
}

func TestAskMemGPU(t *testing.T) {
	for _, tc := range []struct {
		mem     string
		gpus    int
		nodes   int
		extra   []string
		mb, gpu int
	}{
		{"8G", 1, 0, nil, 8 << 10, 1},
		{"8G", 1, 2, nil, 16 << 10, 2},
		{"", 0, 0, nil, 0, 0},
		{"0", 0, 0, nil, -1, 0}, // all of a node's memory
		{"lots", 0, 0, nil, -1, 0},
		{"8G", 0, 0, []string{"--mem=100g"}, 100 << 10, 0},
		{"", 0, 0, []string{"--mem-per-cpu", "2048"}, 8 << 10, 0},
		{"", 0, 0, []string{"-G2", "--mem-per-gpu=10GB"}, 20 << 10, 2},
		{"1G", 1, 0, []string{"--gres=gpu:l40s:2,shard:4"}, 1 << 10, 2},
		{"1G", 0, 0, []string{"--gres", "gpu"}, 1 << 10, 1},
		{"1G", 0, 3, []string{"--gpus-per-node=l40s:2"}, 3 << 10, 6},
		{"1G", 0, 0, []string{"--gpus-per-t=1", "-n4"}, 1 << 10, 4},
	} {
		r := Request{Nodes: tc.nodes, Slurm: config.Slurm{CPUs: 4, Mem: tc.mem, GPUs: tc.gpus, Extra: tc.extra}}
		if got := r.Ask(); got.MemMB != tc.mb || got.GPUs != tc.gpu {
			t.Errorf("%+v: got %d MB, %d GPUs", tc, got.MemMB, got.GPUs)
		}
	}
}

func TestParseUsage(t *testing.T) {
	jobs := []Job{{ID: "1_[1-3]", Nodes: "1", CPUs: "2", Mem: "1G"}, {ID: "2", Nodes: "2", CPUs: "4", Mem: "1G", GRES: "gres/gpu:1"}}
	// Job 2 is not listed with tres-alloc, so squeue's own columns count.
	got := parseUsage(jobs, "1_[1-3]   cpu=2,mem=3G,node=1,billing=2,gres/gpu=1,gres/gpu:l40s=1  \n2   N/A  \n")
	if got["1_[1-3]"] != (Use{6, 9 << 10, 3}) || got["2"] != (Use{4, 2 << 10, 2}) {
		t.Errorf("%+v", got)
	}
}
