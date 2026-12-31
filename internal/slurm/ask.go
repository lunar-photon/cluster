package slurm

import (
	"regexp"
	"strconv"
	"strings"
)

// Ask is what a request really asks Slurm for, with the options in Extra
// (--slurm-arg) counted in: Slurm lets those override the earlier ones.
type Ask struct {
	Name, Partition, Time string
	CPUs                  int // of one job, over all its tasks and nodes
	Jobs                  int // 1, or the number of tasks of a job array
	// Uncounted is an option that can add cores nobody can count beforehand.
	Uncounted string
}

// shortOpts are the checked options' short forms.
var shortOpts = map[byte]string{'a': "array", 'c': "cpus-per-task", 'J': "job-name", 'n': "ntasks",
	'N': "nodes", 'p': "partition", 't': "time", 'B': "extra-node-info"}

// askOpts are the options Ask looks at. Slurm also takes any unique
// beginning of a long option (--part=short).
var askOpts = []string{"array", "cpus-per-task", "job-name", "ntasks", "ntasks-per-node", "nodes", "partition", "time",
	"exclusive", "mincpus", "cpus-per-gpu", "ntasks-per-gpu", "ntasks-per-socket", "ntasks-per-core",
	"cores-per-socket", "extra-node-info", "tres-per-task"}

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
	tasks := largest(x["ntasks"])
	if tasks == 0 {
		tasks = max(1, largest(pick("nodes", strconv.Itoa(r.Nodes)))) * max(1, largest(x["ntasks-per-node"]))
	}
	a.CPUs = max(1, largest(pick("cpus-per-task", strconv.Itoa(r.CPUs)))) * tasks
	for _, o := range askOpts[8:] {
		if _, ok := x[o]; ok {
			a.Uncounted = "--" + o
		}
	}
	return a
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
