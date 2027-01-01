package lifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lunar-photon/cluster/internal/config"
	"github.com/lunar-photon/cluster/internal/slurm"
)

func TestCheckPolicy(t *testing.T) {
	f := newFake(t)
	// One active job named cluster:terminal using 4 CPUs (see fakeSqueue).
	os.WriteFile(filepath.Join(f.dir, "job_700"), []byte("RUNNING"), 0o644)
	req := func(name, part string, cpus int) slurm.Request {
		return slurm.Request{Name: name, Slurm: config.Slurm{Partition: part, CPUs: cpus}}
	}
	extra := func(args ...string) slurm.Request {
		r := req("cluster:exec", "batch", 1)
		r.Extra = args
		return r
	}
	over := func(r slurm.Request) slurm.Request { r.OverLimit = true; return r }
	ctx := context.Background()
	for _, tc := range []struct {
		pol  config.Policy
		req  slurm.Request
		want string // substring of the refusal; "" means allowed
	}{
		{config.Policy{}, req("anything", "x", 60), ""},
		// The defaults, which count all the user's jobs (here 4 CPUs, 8G).
		{config.Policy{}, req("anything", "x", 61), "at most 64 CPUs across all your jobs (the default limit; --over-limit lets one job exceed it); 4 in use or queued, this asks for 61"},
		{config.Policy{JobPrefix: "any"}, req("anything", "x", 61), "at most 64 CPUs across all your jobs"},
		{config.Policy{MaxTotalCPUs: -1}, req("anything", "x", 500), ""},
		{config.Policy{}, extra("--mem=16G"), ""},
		{config.Policy{}, extra("--mem=17G"), "at most 16G of memory per job (the default limit; --over-limit lets one job exceed it); this asks for 17G"},
		{config.Policy{}, extra("--mem=9G", "--nodes=2"), "this asks for 18G"},
		{config.Policy{MaxMem: 20 << 10}, extra("--mem=21G"), "at most 20G of memory per job; this asks for 21G"},
		{config.Policy{MaxMem: 20 << 10}, over(extra("--mem=21G")), "at most 20G of memory per job;"},
		{config.Policy{MaxMem: -1}, extra("--mem=56G"), ""},
		{config.Policy{MaxMem: -1}, extra("--mem=57G"), "at most 64G of memory across all your jobs (the default limit; --over-limit lets one job exceed it); 8G in use or queued, this asks for 57G"},
		{config.Policy{}, extra("--mem=0"), "can't be counted"},
		// --over-limit passes the defaults, not a rule somebody set.
		{config.Policy{}, over(extra("--mem=500G", "--gres=gpu:2")), ""},
		{config.Policy{}, over(extra("--mem=0", "--exclusive")), ""},
		{config.Policy{MaxTotalMem: 100 << 10}, over(extra("--mem=500G")), "at most 100G of memory across jobs;"},
		{config.Policy{MaxJobs: 1}, over(extra("--mem=500G")), "at most 1 jobs at once"},
		{config.Policy{MaxMem: -1, MaxTotalMem: -1}, extra("--mem=0"), ""},
		{config.Policy{}, extra("--gres=gpu:1"), ""},
		{config.Policy{}, extra("--gres=gpu:1", "--array=1-2"), "at most 1 GPU(s) across all your jobs"},
		{config.Policy{MaxTotalGPUs: 2}, extra("--gres=gpu:3"), "at most 2 GPU(s) across jobs; 0 in use or queued, this asks for 3"},
		{config.Policy{JobPrefix: "pj_"}, req("cluster:exec", "batch", 1), `job names must start with "pj_"`},
		{config.Policy{MaxCPUs: 2}, req("cluster:exec", "batch", 4), "at most 2 CPUs per job; this asks for 4"},
		{config.Policy{Partitions: []string{"batch", "short"}}, req("cluster:exec", "gpu", 1), "partition gpu isn't allowed (allowed: batch, short)"},
		{config.Policy{Partitions: []string{"batch"}}, req("cluster:exec", "batch", 1), ""},
		{config.Policy{MaxJobs: 1}, req("cluster:exec", "batch", 1), "at most 1 jobs at once; 1 active (1 running, 0 pending)"},
		{config.Policy{MaxJobs: 2}, req("cluster:exec", "batch", 1), ""},
		{config.Policy{MaxTotalCPUs: 6}, req("cluster:exec", "batch", 4), "at most 6 CPUs across jobs; 4 in use or queued, this asks for 4"},
		// Only jobs with the policy's prefix count: the cluster:* job doesn't.
		{config.Policy{JobPrefix: "pj_", MaxJobs: 1}, req("pj_exec", "batch", 1), ""},
		// What --slurm-arg asks for counts too, and an array counts every task.
		{config.Policy{MaxJobs: 6}, extra("--array=1-5"), ""},
		{config.Policy{MaxJobs: 6}, extra("--array=1-6"), "1 active (1 running, 0 pending), and this array adds 6"},
		{config.Policy{Partitions: []string{"batch"}}, extra("--partition=batch,gpu"), "partition gpu isn't allowed"},
		{config.Policy{MaxCPUs: 4}, extra("--nodes=5"), "this asks for 5"},
		{config.Policy{MaxCPUs: 4}, extra("--exclusive"), "with --exclusive they can't be counted"},
		{config.Policy{JobPrefix: "cluster:"}, extra("-J", "other"), `this one is "other"`},
	} {
		f.env.Cfg.Policy = &tc.pol
		err := f.env.CheckPolicy(ctx, tc.req)
		var pe *PolicyError
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%+v: unexpected refusal %v", tc.pol, err)
		case tc.want != "" && (err == nil || !errors.As(err, &pe) || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%+v: got %v, want %q", tc.pol, err, tc.want)
		}
	}
}

func TestPolicyRefusesBeforeSubmitting(t *testing.T) {
	f := newFake(t, "0")
	f.env.Cfg.Policy = &config.Policy{MaxCPUs: 2}
	err := f.env.StartShell(shellOpts()) // asks for 4 CPUs
	if err == nil || !strings.Contains(err.Error(), "policy: at most 2 CPUs per job") {
		t.Fatalf("got %v", err)
	}
	if f.read("sbatch_args") != "" {
		t.Error("nothing may be submitted when the policy refuses")
	}
}

// fakeScontrol knows one partition, "medium", with a 1-hour limit.
const fakeScontrol = `#!/usr/bin/env bash
if [[ "$1 $2" == "show partition" ]]; then
  if [[ "$4" == medium ]]; then echo "PartitionName=medium MaxTime=01:00:00 State=UP"; exit 0; fi
  echo "Partition $4 not found"; exit 1  # scontrol says this on stdout
fi
exit 1
`

func TestCheckRequestPartitionLimits(t *testing.T) {
	f := newFake(t)
	os.WriteFile(filepath.Join(f.dir, "bin", "scontrol"), []byte(fakeScontrol), 0o755)
	ctx := context.Background()
	req := func(part, tm string) slurm.Request {
		return slurm.Request{Name: "x", Slurm: config.Slurm{Partition: part, Time: tm, CPUs: 1}}
	}
	if err := f.env.CheckRequest(ctx, req("medium", "00:30:00")); err != nil {
		t.Errorf("within the limit: %v", err)
	}
	err := f.env.CheckRequest(ctx, req("medium", "04:00:00"))
	if err == nil || !strings.Contains(err.Error(), "partition medium allows at most 01:00:00 per job, but this asks for 04:00:00; pass -t 01:00:00 or less") {
		t.Errorf("over the limit: %v", err)
	}
	if err := f.env.CheckRequest(ctx, req("nosuch", "")); err == nil || !strings.Contains(err.Error(), `no partition "nosuch"`) {
		t.Errorf("unknown partition: %v", err)
	}
}

func TestPickPartition(t *testing.T) {
	part := func(name, limit string, free int) slurm.Summary {
		return slurm.Summary{Allowed: true, PartitionInfo: &slurm.PartitionInfo{Name: name, MaxTime: limit,
			Nodes: []*slurm.Node{{State: "MIXED", CPUs: 32, CPUAlloc: 32 - free, MemMB: 64000}}}}
	}
	gpu := part("gpu", "2-00:00:00", 32)
	gpu.GPUsTotal = 2
	parts := []slurm.Summary{part("extended", "15-00:00:00", 32), part("short", "02:00:00", 0),
		part("long", "2-00:00:00", 8), gpu, part("xlong", "5-00:00:00", 32)}
	for _, tc := range []struct {
		base, time string
		cpus       int
		allowed    []string
		tried      map[string]bool
		want       string // "" means refused
	}{
		{"short", "01:00:00", 4, nil, nil, "short"}, // fits, though it is full now
		{"short", "10:00:00", 4, nil, nil, "long"},
		{"short", "10:00:00", 16, nil, nil, "xlong"}, // long has no room for 16 cores
		{"short", "10:00:00", 4, []string{"short", "extended"}, nil, "extended"},
		{"short", "10:00:00", 4, nil, map[string]bool{"long": true}, "xlong"},
		{"short", "01:00:00", 4, nil, map[string]bool{"short": true}, "long"},
		{"short", "30-00:00:00", 4, nil, nil, ""},
		{"short", "10:00:00", 64, nil, nil, ""},
		{"nosuch", "10:00:00", 4, nil, nil, "nosuch"}, // for CheckRequest to refuse
	} {
		got, err := pickPartition(parts, slurm.Request{Slurm: config.Slurm{Partition: tc.base, Time: tc.time, CPUs: tc.cpus}}, tc.allowed, tc.tried)
		var refused *RefusedError
		if got != tc.want || (tc.want == "") != errors.As(err, &refused) {
			t.Errorf("%+v: got %q, %v", tc, got, err)
		}
	}
}

// A request without -m gets Slurm's default memory, and that counts.
func TestDefaultMemCounts(t *testing.T) {
	for _, tc := range []struct{ conf, want string }{
		{"SelectTypeParameters = CR_CORE_MEMORY\nDefMemPerCPU = 5976\n", "this asks for 358560M"},
		{"SelectTypeParameters = CR_CORE_MEMORY\nDefMemPerNode = UNLIMITED\n", "without -m this cluster gives a job all"},
		{"SelectTypeParameters = CR_CORE\n", ""}, // memory isn't reserved there
	} {
		f := newFake(t)
		os.WriteFile(filepath.Join(f.dir, "conf"), []byte(tc.conf), 0o644)
		os.WriteFile(filepath.Join(f.dir, "bin", "scontrol"), []byte("#!/bin/sh\n"+
			`if [ "$2" = config ]; then cat "$FAKE/conf"; else echo "PartitionName=x DefMemPerNode=UNLIMITED"; fi`+"\n"), 0o755)
		err := f.env.CheckPolicy(context.Background(), slurm.Request{Name: "x", Slurm: config.Slurm{Partition: "x", CPUs: 60}})
		if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v, want %q", tc.conf, err, tc.want)
		}
	}
}
