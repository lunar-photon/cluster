package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/lunar-photon/cluster/internal/lifecycle"
	"github.com/lunar-photon/cluster/internal/remote"
	"github.com/lunar-photon/cluster/internal/session"
	"github.com/lunar-photon/cluster/internal/slurm"
)

// logsDir holds the output of jobs started by `cluster submit`, inside the
// project's directory on the cluster. It is never synced up.
const logsDir = ".cluster-logs"

// remoteDirExpr is a remote path as a shell word: relative paths are under
// the remote home ($HOME expands on the cluster).
func remoteDirExpr(p string) string {
	if strings.HasPrefix(p, "/") {
		return remote.Quote(p)
	}
	return `"$HOME"/` + remote.Quote(strings.TrimPrefix(p, "~/"))
}

// projectPath checks a path given to --push, --fetch or cluster fetch and
// returns it relative to the project.
func projectPath(p string) (string, error) {
	c := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(p)), "./")
	if c == "." || c == ".." || strings.HasPrefix(c, "../") || filepath.IsAbs(c) {
		return "", fmt.Errorf("%q: give paths inside the project", p)
	}
	return c, nil
}

// newerFilter passes rsync's output on, except the lines naming files it
// kept because the destination's copy is newer; it collects those.
type newerFilter struct {
	out   io.Writer
	buf   []byte
	Newer []string
}

func (w *newerFilter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexAny(w.buf, "\r\n")
		if i < 0 {
			return len(p), nil
		}
		if name, ok := strings.CutSuffix(string(w.buf[:i]), " is newer"); ok {
			w.Newer = append(w.Newer, name)
		} else if _, err := w.out.Write(w.buf[:i+1]); err != nil {
			return 0, err
		}
		w.buf = w.buf[i+1:]
	}
}

// rsyncUpdate copies with rsync --update: a file that is newer at the
// destination is kept, and its name returned. So a push can't overwrite
// output that a running job is writing, nor a fetch a file edited here.
func rsyncUpdate(e *lifecycle.Env, quiet bool, args ...string) (newer []string, err error) {
	flags := []string{"-azu", "-e", e.R.SSHCommandLine()}
	w := &newerFilter{out: os.Stdout}
	if quiet {
		w.out = io.Discard
	}
	switch pf := progressFlag(); {
	case pf == "--info=progress2" && quiet:
		flags = append(flags, "--info=skip1")
	case pf == "--info=progress2":
		flags = append(flags, "--info=progress2,skip1")
	case !quiet:
		flags = append(flags, pf)
	}
	args = append(flags, args...)
	if e.R.DryRun {
		return nil, e.R.Local("rsync", args...)
	}
	cmd := exec.Command("rsync", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C") // newerFilter reads its messages
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, w, os.Stderr
	err = cmd.Run()
	switch remote.ExitCode(err) {
	case 10, 12, 30, 35, 255: // sockets, protocol stream, timeouts, ssh itself
		err = fmt.Errorf("%w: rsync: %v", remote.ErrConnection, err)
	}
	return w.Newer, err
}

// pushProject makes the remote directory and copies the local project, or
// only the named paths in it, there.
func pushProject(e *lifecycle.Env, localAbs, remoteDir string, paths []string, quiet bool) (newer []string, err error) {
	if err := makeLogsDir(e, remoteDir); err != nil {
		return nil, err
	}
	args := []string{"--exclude=/" + logsDir + "/"}
	for _, x := range e.Cfg.SyncExcludes() {
		args = append(args, "--exclude="+x)
	}
	if len(paths) == 0 {
		args = append(args, localAbs+"/")
	} else {
		args = append(args, "--relative")
		for _, p := range paths {
			args = append(args, localAbs+"/./"+p)
		}
	}
	return rsyncUpdate(e, quiet, append(args, e.Cfg.Host+":"+remoteDir+"/")...)
}

func makeLogsDir(e *lifecycle.Env, remoteDir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := e.R.Output(ctx, "mkdir -p "+remoteDirExpr(remoteDir+"/"+logsDir), nil)
	return err
}

// fetchPauses are the waits between tries when the connection fails while
// copying results back. The job is over, so only the copy is repeated.
var fetchPauses = []time.Duration{20 * time.Second, 40 * time.Second, time.Minute, 2 * time.Minute}

// fetchPaths copies the named project paths back, keeping their place in
// the tree.
func fetchPaths(e *lifecycle.Env, c session.CopyBack, quiet bool) (newer []string, err error) {
	args := []string{"--relative"}
	for _, p := range c.Paths {
		args = append(args, e.Cfg.Host+":"+c.Remote+"/./"+p)
	}
	args = append(args, c.Local+"/")
	for i := 0; ; i++ {
		newer, err = rsyncUpdate(e, quiet, args...)
		if !errors.Is(err, remote.ErrConnection) || i == len(fetchPauses) {
			return newer, err
		}
		fmt.Fprintf(os.Stderr, "The connection failed while copying results back; trying again in %s.\n", slurm.HumanDuration(fetchPauses[i]))
		time.Sleep(fetchPauses[i])
	}
}

// keptText says which files were not copied because the other side's were newer.
func keptText(newer []string, where string) string {
	shown := newer
	if len(shown) > 5 {
		shown = shown[:5]
	}
	s := fmt.Sprintf("Kept %s newer %s: %s", slurm.Plural(len(newer), "file"), where, strings.Join(shown, ", "))
	if len(newer) > len(shown) {
		s += ", ..."
	}
	return s
}

var nameUnsafe = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// jobKind names a job after what it runs: "python fit.py" → "fit".
func jobKind(argv []string) string {
	if len(argv) == 1 {
		argv = strings.Fields(argv[0])
	}
	pick := ""
	for i, a := range argv {
		base := filepath.Base(a)
		switch base {
		case "python", "python3", "bash", "sh", "Rscript", "julia", "srun", "mpirun", "uv", "run", "-u", "-m":
			continue
		}
		if strings.HasPrefix(a, "-") && i > 0 {
			continue
		}
		pick = strings.TrimSuffix(base, filepath.Ext(base))
		break
	}
	pick = strings.Trim(nameUnsafe.ReplaceAllString(pick, "_"), "_")
	if pick == "" {
		return "job"
	}
	return pick
}

// errSubmitUnknown: the connection broke during sbatch, so the job may or may
// not be queued. Submitting again could run it twice.
var errSubmitUnknown = errors.New("lost the connection while submitting, so the job may be in the queue; look with `cluster status` before submitting it again")

// slotPoll is how often --wait-slot looks for a free slot.
var slotPoll = 30 * time.Second

// lockSubmit makes "count the active jobs, then submit" one step among all
// cluster processes on this computer, or two could take the same free slot.
func lockSubmit() (unlock func(), err error) {
	if err := os.MkdirAll(session.Dir(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(session.Dir(), "submit.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// exports turns NAME=VALUE pairs into shell lines for the job script.
func exports(env []string) (string, error) {
	var b strings.Builder
	for _, kv := range env {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || !envName.MatchString(name) {
			return "", fmt.Errorf("--env %q: give NAME=VALUE", kv)
		}
		b.WriteString("export " + name + "=" + remote.Quote(value) + "\n")
	}
	return b.String(), nil
}

// submission is one `cluster submit`: what to run, and how it may be placed.
type submission struct {
	e           *lifecycle.Env
	req         slurm.Request // Partition is the one asked for, not the one chosen
	script      string
	output      string // --output, relative to the remote home
	fit         bool
	waitSlot    bool
	tried       map[string]bool // partitions the job was left pending in
	say         func(format string, a ...any)
	saidWaiting bool
	saidPart    string
}

// check returns the request to submit now, with its partition chosen, or
// why it can't be.
func (s *submission) check(ctx context.Context) (slurm.Request, error) {
	req := s.req
	if s.fit {
		p, err := s.e.FitPartition(ctx, req, s.tried)
		if err != nil {
			return req, err
		}
		if p != req.Partition && p != s.saidPart {
			s.say("Using partition %s.\n", p)
			s.saidPart = p
		}
		req.Partition = p
	}
	return req, s.e.CheckRequest(ctx, req)
}

// full reports a refusal that ends when other jobs do.
func full(err error) bool {
	var p *lifecycle.PolicyError
	return errors.As(err, &p) && p.Full || err != nil && strings.Contains(err.Error(), "MaxSubmitJob")
}

// submit checks and submits, holding the lock for both. With waitSlot it
// keeps trying while all slots are taken; the lock is free between tries.
func (s *submission) submit() (id string, req slurm.Request, err error) {
	try := func() (string, slurm.Request, error) {
		unlock, err := lockSubmit()
		if err != nil {
			return "", s.req, err
		}
		defer unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		req, err := s.check(ctx)
		cancel()
		if err != nil {
			return "", req, err
		}
		ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		id, err := s.e.Slurm.Submit(ctx, req, s.script, "--output="+s.output)
		if slurm.Transient(err) { // the answer was lost, not necessarily the job
			err = errSubmitUnknown
		}
		return id, req, err
	}
	for {
		id, req, err = try()
		if !s.waitSlot || !(full(err) || slurm.Transient(err)) {
			return id, req, err
		}
		if !s.saidWaiting {
			if full(err) {
				s.say("Waiting for a free slot (%v).\n", err)
			} else {
				s.say("The cluster doesn't answer; asking again (%v).\n", err)
			}
			s.saidWaiting = true
		}
		time.Sleep(slotPoll)
	}
}

// startedWithin waits for a job to leave the pending state, up to limit.
func startedWithin(e *lifecycle.Env, id string, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		j, alive, err := e.Slurm.Alive(ctx, id)
		cancel()
		if err == nil && (!alive || j.State != "PENDING") {
			return true
		}
		left := time.Until(deadline)
		if left <= 0 {
			return err != nil // not known to be pending: leave it alone
		}
		time.Sleep(min(left, 10*time.Second))
	}
}

func submitCmd(g *globals) *cobra.Command {
	var sf slurmFlags
	var name, dir, remotePath string
	var fetch, push, env []string
	var nodes int
	var maxPending time.Duration
	var noSync, detach, noFollow, asJSON, waitSlot, fit bool
	cmd := &cobra.Command{
		Use:   "submit [OPTIONS] -- COMMAND [ARGS...]",
		Short: "Sync the project, run a command as a batch job, follow it, fetch results",
		Long: `Run one command as a batch job, the whole cycle in one go:

  1. check the usage rules ([policy]) and the partition,
  2. copy the project (or only the --push paths) to the cluster,
  3. submit a batch job that runs COMMAND in the project's directory there,
  4. print its output as it comes, and how it ended,
  5. copy back the paths named with --fetch (also when the job failed).

Copies skip files that are newer at the destination, in both directions, and
say which: a push can't overwrite what a running job is writing, nor a fetch
what you edited meanwhile. If fetching fails, cluster fetch JOBID repeats it.

The project is the directory holding .cluster.toml (else the current one);
on the cluster it goes to remote_path from .cluster.toml, else a directory
of the same name in your home. Job output is kept in .cluster-logs/ there.

Variables set here don't reach the job; pass them with --env NAME=VALUE.

Without -t, and with no time limit in the config, the limit is suggested
from earlier runs with the same job name.

--wait-slot waits when the rules allow no further job now, instead of
refusing. --fit-partition keeps the partition if the time limit fits it, else
takes the shortest longer one that can start the job now. With --max-pending
10m a job still pending after that moves to the next partition that fits.

Ctrl+C stops following; the job keeps running (cluster logs -f / wait).

Exit codes:
` + exitCodesHelp + `
  cluster submit -c 4 -t 01:00:00 --fetch results/ -- python fit.py --all
  cluster submit --push code --push data --env SEED=3 -- python code/run.py
  cluster submit --detach -- ./run.sh`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := g.env()
			if err != nil {
				return err
			}
			req, _, err := sf.request(e.Cfg, "")
			if err != nil {
				return err
			}
			req.Nodes = nodes

			local := dir
			if local == "" {
				local = "."
				if e.Cfg.Project != nil {
					local = e.Cfg.Project.Dir()
				}
			}
			localAbs, err := filepath.Abs(local)
			if err != nil {
				return err
			}
			if remotePath == "" {
				remotePath = e.Cfg.RemotePathFor(localAbs)
			}
			req.Name = name
			if req.Name == "" {
				req.Name = e.Cfg.JobName(jobKind(args))
			}
			line := args[0]
			if len(args) > 1 {
				line = remote.Join(args...)
			}

			// Everything that can be wrong with the options, before anything runs.
			setup, err := exports(env)
			if err != nil {
				return err
			}
			for i, p := range push {
				if push[i], err = projectPath(p); err != nil {
					return fmt.Errorf("--push %w", err)
				}
				if _, err := os.Stat(filepath.Join(localAbs, push[i])); err != nil {
					return fmt.Errorf("--push: %w", err)
				}
			}
			for i, p := range fetch {
				if fetch[i], err = projectPath(p); err != nil {
					return fmt.Errorf("--fetch %w", err)
				}
			}
			switch {
			case noSync && len(push) > 0:
				return fmt.Errorf("--push and --no-sync contradict each other")
			case maxPending > 0 && !fit:
				return fmt.Errorf("--max-pending needs --fit-partition")
			case fit && req.Ask().Partition != req.Partition:
				return fmt.Errorf("with --fit-partition, give the partition with -p, not --slurm-arg")
			case maxPending > 0 && detach:
				return fmt.Errorf("--max-pending has to watch the job, so it can't go with --detach")
			}

			if err := e.R.EnsureMaster(); err != nil {
				return err
			}
			say := func(format string, a ...any) {
				if !asJSON {
					fmt.Fprintf(os.Stderr, format, a...)
				}
			}
			kept := func(newer []string, side, where string) {
				if len(newer) == 0 {
					return
				}
				if asJSON {
					_ = jsonLine(map[string]any{"type": "kept_newer", "side": side, "files": newer})
				} else {
					fmt.Fprintln(os.Stderr, keptText(newer, where))
				}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if req.Time == "" && !cmd.Flags().Changed("time") {
				if hist, err := e.Slurm.Accounting(ctx, nil, "now-30days"); err == nil {
					if s, ok := slurm.SuggestLimit(hist, req.Name, 10, 1.5); ok {
						req.Time = slurm.FormatDuration(s.Limit)
						say("Time limit %s, suggested from %s of %s (longest %s).\n",
							req.Time, slurm.Plural(s.Runs, "earlier run"), req.Name, slurm.HumanDuration(s.Longest))
					} else {
						say("No earlier run of %s on record to suggest a time limit from; the partition's default applies.\n", req.Name)
					}
				}
			}
			if fit && req.Partition == "" && !g.dryRun {
				if req.Partition, err = e.Slurm.DefaultPartition(ctx); err != nil {
					return err
				}
			}
			sub := &submission{e: e, req: req, fit: fit, waitSlot: waitSlot, tried: map[string]bool{}, say: say,
				script: slurm.JobScript(setup, remoteDirExpr(remotePath), line),
				// Relative to the remote home, where sbatch runs.
				output: strings.TrimPrefix(remotePath, "~/") + "/" + logsDir + "/%x_%j.out"}
			// Refuse before copying anything; submit checks again.
			if _, err := sub.check(ctx); err != nil && !(waitSlot && full(err)) {
				return err
			}

			if !noSync {
				say("Syncing %s -> %s:%s\n", localAbs, e.Cfg.Host, remotePath)
				newer, err := pushProject(e, localAbs, remotePath, push, asJSON)
				if err != nil {
					return fmt.Errorf("sync failed, so nothing was submitted: %w", err)
				}
				kept(newer, "cluster", "on the cluster; the job uses those")
			} else if err := makeLogsDir(e, remotePath); err != nil {
				return err
			}

			copyBack := session.CopyBack{Host: e.Cfg.Host, Local: localAbs, Remote: remotePath, Paths: fetch}
			start := func() (id, outPath string, used slurm.Request, err error) {
				id, used, err = sub.submit()
				if err != nil {
					return "", "", used, err
				}
				outPath = strings.NewReplacer("%x", used.Name, "%j", id).Replace(sub.output)
				if !strings.HasPrefix(outPath, "/") {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					home, herr := e.R.Run(ctx, "printenv", "HOME")
					cancel()
					if herr == nil {
						outPath = strings.TrimSpace(home) + "/" + outPath
					}
				}
				_ = session.DefaultLogCache().Remember(map[string]session.LogPath{
					id: {Path: outPath, Name: used.Name, Seen: time.Now(), Copy: &copyBack}})
				if asJSON {
					_ = jsonLine(map[string]any{"type": "submitted", "id": id, "name": used.Name, "remote_dir": remotePath, "output": outPath, "request": used.Args()})
				} else {
					fmt.Fprintf(os.Stderr, "Submitted job %s (%s): %s\nOutput: %s\n", id, used.Name, used, outPath)
				}
				return id, outPath, used, nil
			}
			id, outPath, used, err := start()
			if err != nil {
				return err
			}
			if g.dryRun {
				return nil
			}
			if detach {
				if !asJSON {
					fmt.Fprintf(os.Stderr, "Follow it with: cluster logs -f %s\n", id)
				}
				return nil
			}

			for maxPending > 0 && !startedWithin(e, id, maxPending) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				sub.tried[used.Partition] = true
				_, ferr := sub.check(ctx)
				var refused *lifecycle.RefusedError
				noPlace := errors.As(ferr, &refused)
				if ferr != nil && !noPlace && !full(ferr) || noPlace && used.Partition == req.Partition {
					cancel()
					say("Job %s is still pending in %s and no other partition can start it now; leaving it there.\n", id, used.Partition)
					break
				}
				gone, cerr := e.Slurm.CancelPending(ctx, id)
				cancel()
				if cerr != nil || !gone {
					break // it started after all, or can't be told: keep the job there is
				}
				if end := finalState(e, id); end == nil || !strings.HasPrefix(end.State, "CANCELLED") {
					break // it ran and ended just now: don't run it twice
				}
				if asJSON {
					_ = jsonLine(map[string]any{"type": "cancelled", "id": id, "reason": "pending", "partition": used.Partition})
				}
				say("Job %s was still pending in %s after %s: cancelled.\n", id, used.Partition, maxPending)
				back := noPlace && sub.tried[req.Partition] // the time fits there: wait for it there
				if noPlace && !back {
					return ferr
				}
				sub.fit = !back
				if id, outPath, used, err = start(); err != nil {
					return err
				}
				if back {
					break
				}
			}

			// Follow (or just wait), then report and fetch.
			if noFollow {
				err = runWaitQuiet(e, id)
			} else {
				var out io.Writer = os.Stdout
				var lw *jsonLineWriter
				if asJSON {
					lw = &jsonLineWriter{}
					out = lw
				}
				var interrupted bool
				interrupted, err = followOutput(e, id, outPath, -1, out)
				if lw != nil {
					lw.Flush()
				}
				if interrupted {
					err = errInterrupted
				} else if errors.Is(err, remote.ErrConnection) {
					say("Lost the connection; job %s keeps running. Waiting for it to end, without its output.\n", id)
					err = runWaitQuiet(e, id)
				}
			}
			if err == errInterrupted {
				say("\nStopped following; job %s keeps running (cluster logs -f %s, cluster wait %s).\n", id, id, id)
				return err
			} else if err != nil {
				return err
			}
			acc, err := waitOutcomes(e, []string{id}, func(string) bool { return true }, nil, time.Time{})
			if err != nil {
				return err
			}
			end := worst(acc)
			if asJSON {
				_ = jsonLine(map[string]any{"type": "end", "job": accountingJSON(*end)})
			} else {
				fmt.Fprintln(os.Stderr, endedText(*end))
			}
			jobErr := outcomeErr(acc)
			if len(fetch) > 0 {
				say("Fetching %s\n", strings.Join(fetch, ", "))
				newer, err := fetchPaths(e, copyBack, asJSON)
				kept(newer, "local", "here")
				if err != nil {
					// Not an "unreachable" error: that means nothing was submitted.
					err = fmt.Errorf("job %s has ended, but copying its results back failed (%v); repeat only the copy with: cluster fetch %s", id, err, id)
					if jobErr == nil {
						return err
					}
					fmt.Fprintln(os.Stderr, "Error:", err)
				} else if asJSON {
					_ = jsonLine(map[string]any{"type": "fetched", "paths": fetch})
				}
			}
			return jobErr
		},
	}
	sf.register(cmd)
	f := cmd.Flags()
	f.StringVar(&name, "name", "", "job name (default: the job prefix plus the script's name)")
	f.StringVar(&dir, "dir", "", "local project directory (default: the one holding .cluster.toml, else the current one)")
	f.StringVar(&remotePath, "remote-path", "", "where the project goes on the cluster (default: remote_path, else same name in home)")
	f.StringArrayVar(&push, "push", nil, "copy only this path in the project to the cluster (repeatable; default: all of it)")
	f.StringArrayVar(&fetch, "fetch", nil, "path in the project to copy back when the job ends (repeatable)")
	f.StringArrayVar(&env, "env", nil, "NAME=VALUE to set for the job (repeatable)")
	f.IntVarP(&nodes, "nodes", "N", 0, "number of nodes, each with the -c cores and one task; start the tasks with srun")
	f.BoolVar(&waitSlot, "wait-slot", false, "wait for a free slot when the rules allow no further job now")
	f.BoolVar(&fit, "fit-partition", false, "if the time limit doesn't fit the partition, use the shortest longer one that can start now")
	f.DurationVar(&maxPending, "max-pending", 0, "with --fit-partition: move a job still pending after this long, e.g. 2m")
	f.BoolVar(&noSync, "no-sync", false, "don't copy the project first")
	f.BoolVar(&detach, "detach", false, "return after submitting")
	f.BoolVar(&noFollow, "no-follow", false, "wait quietly instead of printing the output")
	f.BoolVar(&asJSON, "json", false, "one JSON object per line: submitted, line..., end, fetched (also kept_newer, cancelled)")
	f.SetInterspersed(false)
	return cmd
}

func fetchCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "fetch JOBID [PATH...]",
		Short: "Copy a submitted job's results back, without running it again",
		Long: `Copy back the results of a job that cluster submit started from this
computer: the paths named with --fetch then, or the ones given here
(relative to the project). Files that are newer here are kept.

Use it when copying failed at the end of cluster submit, or after
cluster submit --detach and cluster wait.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := g.env()
			if err != nil {
				return err
			}
			lp, ok := session.DefaultLogCache().Lookup(args[0])
			if !ok || lp.Copy == nil {
				return fmt.Errorf("job %s wasn't started by cluster submit on this computer", args[0])
			}
			c := *lp.Copy
			if c.Host != e.Cfg.Host {
				return fmt.Errorf("job %s ran on %s, not %s; pass --host %s", args[0], c.Host, e.Cfg.Host, c.Host)
			}
			if len(args) > 1 {
				c.Paths = nil
				for _, p := range args[1:] {
					p, err := projectPath(p)
					if err != nil {
						return err
					}
					c.Paths = append(c.Paths, p)
				}
			}
			if len(c.Paths) == 0 {
				return fmt.Errorf("job %s was submitted without --fetch; name the paths: cluster fetch %s PATH", args[0], args[0])
			}
			if err := e.R.EnsureMaster(); err != nil {
				return err
			}
			newer, err := fetchPaths(e, c, false)
			if len(newer) > 0 {
				fmt.Fprintln(os.Stderr, keptText(newer, "here"))
			}
			return err
		},
	}
}
