package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lunar-photon/cluster/internal/config"
	"github.com/lunar-photon/cluster/internal/remote"
	"github.com/lunar-photon/cluster/internal/slurm"
)

// CheckRequest is what every command runs before submitting: the request
// must fit the partition (so it can ever start) and the usage rules.
func (e *Env) CheckRequest(ctx context.Context, req slurm.Request) error {
	if err := e.checkPartition(ctx, req); err != nil {
		return err
	}
	return e.CheckPolicy(ctx, req)
}

// checkPartition refuses requests Slurm would accept but never start, such
// as a time limit longer than the partition allows. If the partition can't
// be read (an unusual Slurm setup), it lets the request through.
func (e *Env) checkPartition(ctx context.Context, req slurm.Request) error {
	if e.R.DryRun {
		return nil
	}
	ask := req.Ask()
	for _, part := range strings.Split(ask.Partition, ",") { // Slurm takes a list
		if err := e.fitsPartition(ctx, part, ask.Time); err != nil {
			return err
		}
	}
	return nil
}

func (e *Env) fitsPartition(ctx context.Context, part, limit string) error {
	p, found, err := e.Slurm.PartitionLimits(ctx, part)
	switch {
	case errors.Is(err, remote.ErrConnection):
		return err
	case err != nil:
		return nil
	case !found && part != "":
		return &RefusedError{fmt.Sprintf("the cluster has no partition %q (cluster info lists them)", part)}
	case !found:
		return nil
	}
	if want, max := slurm.ParseDuration(limit), slurm.ParseDuration(p.MaxTime); want > 0 && max > 0 && want > max {
		return &RefusedError{fmt.Sprintf("partition %s allows at most %s per job, but this asks for %s; pass -t %s or less",
			p.Name, slurm.FormatDuration(max), slurm.FormatDuration(want), slurm.FormatDuration(max))}
	}
	return nil
}

// FitPartition picks the partition for a request by its time limit: the
// requested one if the time fits there, otherwise the shortest longer one
// that can start the job now. Partitions in tried are
// passed over. It refuses when there is none.
func (e *Env) FitPartition(ctx context.Context, req slurm.Request, tried map[string]bool) (string, error) {
	req.Time = req.Ask().Time
	if e.R.DryRun || req.Partition == "" || (req.Time == "" && !tried[req.Partition]) {
		return req.Partition, nil
	}
	info, err := e.Slurm.ClusterInfo(ctx)
	if err != nil {
		return "", err
	}
	return pickPartition(info.Summarize(), req, e.Cfg.EffectivePolicy().Partitions, tried)
}

func pickPartition(parts []slurm.Summary, req slurm.Request, allowed []string, tried map[string]bool) (string, error) {
	base, want := req.Partition, slurm.ParseDuration(req.Time)
	limit := func(s slurm.Summary) time.Duration {
		if d := slurm.ParseDuration(s.MaxTime); d > 0 {
			return d
		}
		return math.MaxInt64 // unlimited
	}
	var longer []slurm.Summary
	known := false
	for _, s := range parts {
		if s.Name == base {
			known = true
			if want <= limit(s) && !tried[base] {
				return base, nil
			}
			continue
		}
		if s.Allowed && want <= limit(s) && !tried[s.Name] && (s.GPUsTotal > 0) == (req.GPUs > 0) &&
			(len(allowed) == 0 || containsString(allowed, s.Name)) && s.CanStart(req) {
			longer = append(longer, s)
		}
	}
	if !known {
		return base, nil // CheckRequest says what is wrong with it
	}
	if len(longer) == 0 {
		return "", &RefusedError{fmt.Sprintf("no other partition that allows %s can start this job now, and %s doesn't fit it; try later, or split the work into shorter jobs",
			slurm.FormatDuration(want), base)}
	}
	sort.SliceStable(longer, func(i, j int) bool { return limit(longer[i]) < limit(longer[j]) })
	return longer[0].Name, nil
}

// RefusedError is a request the cluster has no place for.
type RefusedError struct{ Msg string }

func (e *RefusedError) Error() string { return e.Msg }

// PolicyError is a request the configured usage rules don't allow. Full
// means only for now: it would pass once other jobs have ended.
type PolicyError struct {
	Msg  string
	Full bool
}

func (e *PolicyError) Error() string { return "policy: " + e.Msg }

// CheckPolicy refuses a request that breaks the effective policy (the
// user's [policy] plus the project's .cluster.toml). It counts the user's
// active jobs on the cluster for max_jobs and max_total_cpus.
func (e *Env) CheckPolicy(ctx context.Context, req slurm.Request) error {
	pol := e.Cfg.EffectivePolicy()
	set := e.Cfg.SetPolicy()
	if req.OverLimit {
		pol = set
	}
	ask := req.Ask()
	if ask.Uncounted != "" && (pol.MaxCPUs > 0 || pol.MaxTotalCPUs > 0 || pol.MaxTotalGPUs > 0) {
		return &PolicyError{Msg: fmt.Sprintf("CPUs and GPUs are limited here, and with %s they can't be counted beforehand; use -c, -N and --gpus", ask.Uncounted)}
	}
	const overHint = " (the default limit; --over-limit lets one job exceed it)"
	// Without -m the cluster decides the memory; that counts towards the total.
	if pol.MaxMem > 0 && ask.MemMB > int(pol.MaxMem) {
		hint := ""
		if set.MaxMem == 0 {
			hint = overHint
		}
		return &PolicyError{Msg: fmt.Sprintf("at most %s of memory per job%s; this asks for %s", pol.MaxMem, hint, config.Mem(ask.MemMB))}
	}
	if ask.MemMB < 0 && (pol.MaxMem > 0 || pol.MaxTotalMem > 0) {
		return &PolicyError{Msg: "memory is limited here, and this request's can't be counted (0 means all of a node's); give an amount, such as -m 16G"}
	}
	if pol.JobPrefix != "" && !strings.HasPrefix(ask.Name, pol.JobPrefix) {
		return &PolicyError{Msg: fmt.Sprintf("job names must start with %q; this one is %q", pol.JobPrefix, ask.Name)}
	}
	cpus := ask.CPUs
	if pol.MaxCPUs > 0 && cpus > pol.MaxCPUs {
		return &PolicyError{Msg: fmt.Sprintf("at most %d CPUs per job; this asks for %d", pol.MaxCPUs, cpus)}
	}
	if len(pol.Partitions) > 0 {
		part := ask.Partition
		if part == "" && !e.R.DryRun {
			p, err := e.Slurm.DefaultPartition(ctx)
			if err != nil {
				return err
			}
			part = p
		}
		for _, p := range strings.Split(part, ",") {
			if p != "" && !containsString(pol.Partitions, p) {
				return &PolicyError{Msg: fmt.Sprintf("partition %s isn't allowed (allowed: %s)", p, strings.Join(pol.Partitions, ", "))}
			}
		}
	}
	if (pol.MaxJobs <= 0 && pol.MaxTotalCPUs <= 0 && pol.MaxTotalMem <= 0 && pol.MaxTotalGPUs <= 0) || e.R.DryRun {
		return nil
	}
	jobs, err := e.Slurm.Jobs(ctx)
	if err != nil {
		return err
	}
	active := jobs[:0]
	for _, j := range jobs {
		if slurm.IsActive(j.State) {
			active = append(active, j)
		}
	}
	counted := func(j slurm.Job) bool { return pol.JobPrefix == "" || strings.HasPrefix(j.Name, pol.JobPrefix) }
	scope := "jobs"
	if pol.JobPrefix != "" {
		scope = pol.JobPrefix + "* jobs"
	}
	running, pending := 0, 0
	for _, j := range active {
		switch {
		case !counted(j):
		case j.State == "PENDING":
			pending += j.Tasks()
		default:
			running += j.Tasks()
		}
	}
	if pol.MaxJobs > 0 && running+pending+ask.Jobs > pol.MaxJobs {
		array := ""
		if ask.Jobs > 1 {
			array = fmt.Sprintf(", and this array adds %d", ask.Jobs)
		}
		return &PolicyError{Full: ask.Jobs <= pol.MaxJobs, Msg: fmt.Sprintf("at most %d %s at once; %d active (%d running, %d pending)%s",
			pol.MaxJobs, scope, running+pending, running, pending, array)}
	}

	if ask.MemMB == 0 && pol.MaxTotalMem > 0 {
		part, _, _ := strings.Cut(ask.Partition, ",")
		mb, whole, err := e.Slurm.DefaultMem(ctx, part, cpus, ask.Nodes)
		if err != nil {
			return err
		}
		if whole {
			return &PolicyError{Msg: "memory is limited here, and without -m this cluster gives a job all of a node's; give an amount, such as -m 16G"}
		}
		ask.MemMB = mb
	}
	use, err := e.Slurm.Usage(ctx, active)
	if err != nil {
		return err
	}
	num := func(n int) string { return strconv.Itoa(n) }
	for _, t := range []struct {
		limit     int
		isDefault bool // a default: it counts all the user's jobs, whatever a project's prefix
		asks      int
		of        func(slurm.Use) int
		show      func(int) string
		what      string
	}{
		{pol.MaxTotalCPUs, set.MaxTotalCPUs == 0, cpus, func(u slurm.Use) int { return u.CPUs }, num, "CPUs"},
		{int(pol.MaxTotalMem), set.MaxTotalMem == 0, ask.MemMB, func(u slurm.Use) int { return u.MemMB },
			func(mb int) string { return config.Mem(mb).String() }, "of memory"},
		{pol.MaxTotalGPUs, set.MaxTotalGPUs == 0, ask.GPUs, func(u slurm.Use) int { return u.GPUs }, num, "GPU(s)"},
	} {
		asks, used, over := t.asks*ask.Jobs, 0, scope
		if t.isDefault {
			over = "all your jobs"
		}
		for _, j := range active {
			if t.isDefault || counted(j) {
				used += t.of(use[j.ID])
			}
		}
		// A job that takes none of it isn't held up by those that do.
		if t.limit > 0 && asks > 0 && used+asks > t.limit {
			hint := ""
			if t.isDefault {
				hint = overHint
			}
			return &PolicyError{Full: asks <= t.limit, Msg: fmt.Sprintf("at most %s %s across %s%s; %s in use or queued, this asks for %s",
				t.show(t.limit), t.what, over, hint, t.show(used), t.show(asks))}
		}
	}
	return nil
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
