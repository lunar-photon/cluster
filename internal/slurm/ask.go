package slurm

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/lunar-photon/cluster/internal/config"
	"github.com/lunar-photon/cluster/internal/remote"
)

// Ask is what a request really asks Slurm for, with the options in Extra
// (--slurm-arg) counted in: Slurm lets those override the earlier ones.
type Ask struct {
	Name, Partition, Time string
	CPUs                  int // of one job, over all its tasks and nodes
	MemMB                 int // of one job; 0 when none is given, -1 when it can't be counted
	GPUs                  int // of one job
	Nodes                 int
	Jobs                  int // 1, or the number of tasks of a job array
	// Uncounted is an option that can add cores or GPUs nobody can count beforehand.
	Uncounted string
}

// shortOpts are the checked options' short forms.
var shortOpts = map[byte]string{'a': "array", 'c': "cpus-per-task", 'J': "job-name", 'n': "ntasks",
	'N': "nodes", 'p': "partition", 't': "time", 'B': "extra-node-info", 'G': "gpus"}

// askOpts are the options Ask looks at. Slurm also takes any unique
// beginning of a long option (--part=short).
var askOpts = append([]string{"array", "cpus-per-task", "job-name", "ntasks", "ntasks-per-node", "nodes", "partition", "time",
	"mem", "mem-per-cpu", "mem-per-gpu", "gres", "gpus", "gpus-per-node", "gpus-per-task"}, uncounted...)

var uncounted = []string{"exclusive", "mincpus", "cpus-per-gpu", "ntasks-per-gpu", "ntasks-per-socket", "ntasks-per-core",
	"cores-per-socket", "extra-node-info", "tres-per-task", "gpus-per-socket"}

// parseExtra reads the options Ask looks at out of raw sbatch arguments.
func parseExtra(args []string) map[string]string {
	m := map[string]string{}
	for i, arg := range args {
		next := ""
		if i+1 < len(args) {
			next = args[i+1]
		}
		if long, ok := strings.CutPrefix(arg, "--"); ok {
			name, value, has := strings.Cut(long, "=")
			if !has {
				value = next
			}
			if name = longOpt(name); name != "" {
				m[name] = strings.TrimSpace(value)
			}
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		// Short options without a value can stand before one: -Hp long.
		short := strings.TrimLeft(arg[1:], "HkOQsvW")
		if short == "" {
			continue
		}
		if name := shortOpts[short[0]]; name != "" {
			value := short[1:]
			if value == "" {
				value = next
			}
			m[name] = strings.TrimSpace(value)
		}
	}
	return m
}

func longOpt(name string) string {
	found := ""
	for _, o := range askOpts {
		if o == name {
			return o
		}
		if found == "" && name != "" && strings.HasPrefix(o, name) {
			found = o
		}
	}
	return found
}

var digits = regexp.MustCompile(`\d+`)

// largest is the biggest number in an option value such as "2-4".
func largest(s string) int {
	n := 0
	for _, d := range digits.FindAllString(s, -1) {
		n = max(n, atoi(d))
	}
	return n
}

// Ask works out what the request asks for.
func (r Request) Ask() Ask {
	x := parseExtra(r.Extra)
	pick := func(opt, set string) string {
		if v := x[opt]; v != "" {
			return v
		}
		return set
	}
	a := Ask{Name: pick("job-name", r.Name), Partition: pick("partition", r.Partition), Time: pick("time", r.Time),
		Jobs: max(1, ArrayTasks(x["array"]))}
	a.Nodes = max(1, largest(pick("nodes", strconv.Itoa(r.Nodes))))
	tasks := largest(x["ntasks"])
	if tasks == 0 {
		tasks = a.Nodes * max(1, largest(x["ntasks-per-node"]))
	}
	a.CPUs = max(1, largest(pick("cpus-per-task", strconv.Itoa(r.CPUs)))) * tasks
	for _, o := range uncounted {
		if _, ok := x[o]; ok {
			a.Uncounted = "--" + o
		}
	}

	perNode := r.GPUs
	if v := x["gres"]; v != "" {
		perNode = countGPUs(v, true)
	}
	a.GPUs = max(perNode*a.Nodes, countGPUs(x["gpus"], false), countGPUs(x["gpus-per-node"], false)*a.Nodes,
		countGPUs(x["gpus-per-task"], false)*tasks)

	// shortcut: --mem is per node, and with only --ntasks Slurm may spread the
	// job over more nodes than counted here; once queued its real total counts.
	for _, m := range []struct {
		size  string
		times int
	}{{pick("mem", r.Mem), a.Nodes}, {x["mem-per-cpu"], a.CPUs}, {x["mem-per-gpu"], a.GPUs}} {
		if m.size == "" || a.MemMB < 0 {
			continue
		}
		if mb, ok := config.ParseMem(m.size); ok && mb > 0 { // 0 asks for all of a node's memory
			a.MemMB = max(a.MemMB, mb*m.times)
		} else {
			a.MemMB = -1
		}
	}
	return a
}

// countGPUs adds up a GPU list such as "2", "l40s:1,a100:2" or, for --gres,
// "gpu:l40s:2,shard:1". A GPU without a number is one.
func countGPUs(list string, gres bool) int {
	n := 0
	for _, item := range strings.Split(list, ",") {
		item = strings.TrimPrefix(strings.TrimSpace(item), "gres/")
		if item == "" || gres && item != "gpu" && !strings.HasPrefix(item, "gpu:") {
			continue
		}
		if c, err := strconv.Atoi(item[strings.LastIndexAny(item, ":=")+1:]); err == nil {
			n += c
		} else {
			n++
		}
	}
	return n
}

// Use is what an active job takes, or will take once it starts.
type Use struct{ CPUs, MemMB, GPUs int }

// Usage is what each of the given jobs takes, by job ID. An array's waiting
// tasks are counted together, like Job.Tasks.
func (c *Client) Usage(ctx context.Context, jobs []Job) (map[string]Use, error) {
	out, err := c.R.Output(ctx, `SLURM_BITSTR_LEN=0 squeue --noheader -u "$USER" -O JobArrayID:1000,tres-alloc:1000`, nil)
	if err != nil {
		return nil, err
	}
	return parseUsage(jobs, out), nil
}

func parseUsage(jobs []Job, out string) map[string]Use {
	use := map[string]Use{}
	for _, j := range jobs { // from squeue's columns, for a Slurm that doesn't list tres-alloc
		mb, _ := config.ParseMem(j.Mem)
		nodes := max(1, atoi(j.Nodes))
		use[j.ID] = Use{CPUs: atoi(j.CPUs), MemMB: mb * nodes, GPUs: j.GPUs() * nodes}
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || !strings.Contains(f[1], "cpu=") {
			continue
		}
		var u Use
		for _, kv := range strings.Split(f[1], ",") {
			switch k, v, _ := strings.Cut(kv, "="); k {
			case "cpu":
				u.CPUs = atoi(v)
			case "mem":
				u.MemMB, _ = config.ParseMem(v)
			case "gres/gpu":
				u.GPUs = atoi(v)
			}
		}
		if _, ok := use[f[0]]; ok {
			use[f[0]] = u
		}
	}
	for _, j := range jobs {
		u, n := use[j.ID], j.Tasks()
		use[j.ID] = Use{u.CPUs * n, u.MemMB * n, u.GPUs * n}
	}
	return use
}

// DefaultMem is the memory a job gets that asks for none, in MB. whole means
// it gets all of a node's memory. 0 means unknown, or memory isn't reserved.
func (c *Client) DefaultMem(ctx context.Context, partition string, cpus, nodes int) (mb int, whole bool, err error) {
	out, err := c.R.Run(ctx, "scontrol", "show", "config")
	if errors.Is(err, remote.ErrConnection) {
		return 0, false, err
	}
	conf := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(line, "=")
		conf[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	if err != nil || !strings.Contains(strings.ToUpper(conf["SelectTypeParameters"]), "MEMORY") {
		return 0, false, nil
	}
	p, _, err := c.PartitionLimits(ctx, partition)
	if err != nil {
		return 0, false, err
	}
	if p == nil {
		p = &PartitionInfo{}
	}
	for _, d := range []struct {
		size  string
		times int
	}{{p.DefMemPerCPU, cpus}, {p.DefMemPerNode, nodes}, {conf["DefMemPerCPU"], cpus}, {conf["DefMemPerNode"], nodes}} {
		if n := atoi(d.size); n > 0 {
			return n * d.times, false, nil
		}
	}
	return 0, true, nil
}

// ArrayTasks counts the tasks in an array specification such as
// "1-10:2,15%4"; %4 limits only how many run at once.
func ArrayTasks(spec string) int {
	spec, _, _ = strings.Cut(spec, "%")
	n := 0
	for _, part := range strings.Split(spec, ",") {
		rng, step, _ := strings.Cut(strings.TrimSpace(part), ":")
		from, to, isRange := strings.Cut(rng, "-")
		switch {
		case rng == "":
		case !isRange:
			n++
		default:
			n += max(0, atoi(to)-atoi(from))/max(1, atoi(step)) + 1
		}
	}
	return n
}

// Tasks is how many jobs this row stands for: squeue shows the waiting
// tasks of an array as one, 123_[4-10%2].
func (j Job) Tasks() int {
	_, spec, ok := strings.Cut(j.ID, "_[")
	if !ok {
		return 1
	}
	return max(1, ArrayTasks(strings.TrimSuffix(spec, "]")))
}
