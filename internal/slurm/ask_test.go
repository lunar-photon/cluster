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
		{nil, Ask{"x", "short", "10", 4, 1, ""}},
		{[]string{"--partition=long", "-t", "60", "--cpus-per-task=8"}, Ask{"x", "long", "60", 8, 1, ""}},
		{[]string{"-plong", "-J", "y", "-c2"}, Ask{"y", "long", "10", 2, 1, ""}},
		{[]string{"--part=long", "--arr", "1-10"}, Ask{"x", "long", "10", 4, 10, ""}}, // Slurm takes abbreviations
		{[]string{"-Hp", "long"}, Ask{"x", "long", "10", 4, 1, ""}},
		{[]string{"--nodes=2-3", "--ntasks-per-node=2"}, Ask{"x", "short", "10", 24, 1, ""}},
		{[]string{"-n", "5", "--array=1-10:2,15%4"}, Ask{"x", "short", "10", 20, 6, ""}},
		{[]string{"--exclusive"}, Ask{"x", "short", "10", 4, 1, "--exclusive"}},
		{[]string{"--begin=now+1hour", "--time-min=5", "--mem=1G"}, Ask{"x", "short", "10", 4, 1, ""}},
	} {
		r := Request{Name: "x", Slurm: config.Slurm{Partition: "short", Time: "10", CPUs: 4, Extra: tc.extra}}
		if got := r.Ask(); got != tc.want {
			t.Errorf("%q: got %+v, want %+v", tc.extra, got, tc.want)
		}
	}
	for id, want := range map[string]int{"12": 1, "12_3": 1, "12_[4-10%2]": 7, "12_[1,3,5-6]": 4} {
		if got := (Job{ID: id}).Tasks(); got != want {
			t.Errorf("%s: %d tasks, want %d", id, got, want)
		}
	}
}
