package slurm

import (
	"context"
	"errors"
	"strings"

	"github.com/lunar-photon/cluster/internal/remote"
)

// How a job ended is known from three places, none of them always there:
// Slurm's accounting (sacct), which some clusters don't run; the controller
// (scontrol), which forgets a job MinJobAge (often 5 minutes) after its end;
// and the record that jobs submitted by `cluster submit` write themselves.

// StateUnknown is the state of a job that none of them knows the end of. It
// counts as failed: an unknown outcome must never pass for success.
const StateUnknown = "UNKNOWN"

// Unknown reports whether nothing says how the job ended.
func (a Accounting) Unknown() bool { return a.State == StateUnknown }

// recordDir holds one file per job, under the remote home: `cluster wait ID`
// has only the ID to go by, not the project it belongs to.
const recordDir = `"$HOME"/.cluster/jobs`

// JobScript is a batch script that runs setup (exports), changes to dir (a
// shell word), runs line, and as its last step records how that went, in
// the format of sacctFields.
//
// line runs in a subshell, so `exit` or `exec` in it can't skip the record.
// On SIGTERM bash waits for the subshell and then records that the job was cut
// short. But many clusters end a job (scancel, the time limit) without a
// signal to the batch script, and then there is no record: only Slurm knows.
func JobScript(setup, dir, line string) string {
	return `#!/bin/bash -l
# Submitted by cluster submit.
cluster_id=${SLURM_ARRAY_JOB_ID:+${SLURM_ARRAY_JOB_ID}_$SLURM_ARRAY_TASK_ID}
cluster_id=${cluster_id:-$SLURM_JOB_ID}
cluster_jobs=` + recordDir + `
cluster_t0=$(date +%s) cluster_term=
mkdir -p "$cluster_jobs"
rm -f "$cluster_jobs/$cluster_id" # of an older job, if the cluster restarted its numbering
find "$cluster_jobs" -type f -mtime +90 -delete 2>/dev/null
cluster_record() {
  trap - EXIT
  local now=$(date +%s) state=COMPLETED limit=0
  [ "$1" = 0 ] || state=FAILED
  [ -n "$SLURM_JOB_END_TIME" ] && [ -n "$SLURM_JOB_START_TIME" ] && limit=$((SLURM_JOB_END_TIME - SLURM_JOB_START_TIME))
  if [ -n "$cluster_term" ]; then
    state=CANCELLED
    [ "$limit" -gt 0 ] && [ $((now - cluster_t0)) -ge $((limit - 5)) ] && state=TIMEOUT
  fi
  printf '%s\037%s\037%s\037%s\037%s:0\0370:%s\0370:%s\037%s\037\037\037%s\037%s\037%s\n' \
    "$cluster_id" "$SLURM_JOB_NAME" "$SLURM_JOB_PARTITION" "$state" "$1" $((now - cluster_t0)) "$limit" "$SLURM_CPUS_ON_NODE" \
    "$(date -d "@$cluster_t0" +%Y-%m-%dT%H:%M:%S)" "$(date -d "@$now" +%Y-%m-%dT%H:%M:%S)" "$SLURM_SUBMIT_DIR" > "$cluster_jobs/.$cluster_id" &&
    mv "$cluster_jobs/.$cluster_id" "$cluster_jobs/$cluster_id"
  sync "$cluster_jobs/$cluster_id" 2>/dev/null || sync
}
trap 'cluster_record $?' EXIT
trap 'cluster_term=1; exit 143' TERM
` + setup + "cd " + dir + ` || exit 1
(
` + line + `
)
exit $?
`
}

// accountingScript asks all three sources in one round trip. Its arguments
// are the start time for sacct and the job IDs (none: all the user's jobs).
var accountingScript = `since=$1; shift
echo "##SACCT"
if [ $# -gt 0 ]; then set -- --jobs="$(IFS=,; echo "$*")" "$@"; else set -- --starttime="$since" ; all=1; fi
sel=$1; shift
sacct --noheader --parsable2 --delimiter=$'\037' --format=` + sacctFields + ` "$sel" ${all:+--user="$USER"} 2>/dev/null
echo "##SCONTROL"
for j; do scontrol show job -o "$j" 2>/dev/null; done
echo "##RECORD"
cd ` + recordDir + ` 2>/dev/null || exit 0
if [ -n "$all" ]; then find . -type f ! -name '.*' -exec cat {} +
else for j; do cat "$j" "$j"_* 2>/dev/null; done; fi
true`

// Accounting looks up how the given jobs ended or, with no IDs, the user's
// jobs since `since` (a sacct time such as "now-1days"; the jobs' own
// records are not cut off there). Jobs nothing is known about are left out.
func (c *Client) Accounting(ctx context.Context, ids []string, since string) ([]Accounting, error) {
	out, err := c.R.Output(ctx, "bash -s -- "+remote.Join(append([]string{since}, ids...)...), strings.NewReader(accountingScript))
	if err != nil {
		return nil, err
	}
	return parseOutcomes(out), nil
}

func parseOutcomes(out string) []Accounting {
	_, rest, _ := strings.Cut(out, "##SACCT\n")
	sacct, rest, _ := strings.Cut(rest, "##SCONTROL\n")
	control, record, _ := strings.Cut(rest, "##RECORD\n")

	var order []string
	byID := map[string]Accounting{}
	add := func(a Accounting) {
		old, seen := byID[a.ID]
		switch {
		case !seen:
			order = append(order, a.ID)
			byID[a.ID] = a
		case !old.Final() && a.Final(), old.Final() && !old.Failed() && a.Final() && a.Failed():
			// A source that lags is overruled by one that knows the end, and
			// if two disagree about success, the failure counts.
			a.inSacct = old.inSacct
			byID[a.ID] = a
		}
	}
	for _, a := range ParseAccounting(sacct) {
		a.inSacct = true
		add(a)
	}
	pending := map[string]bool{} // e.g. requeued: a record is from an earlier run
	for _, line := range strings.Split(control, "\n") {
		if d := ParseJobDetail(line); d.ID != "" {
			a := d.accounting(line)
			pending[a.ID] = a.State == "PENDING"
			add(a)
		}
	}
	for _, a := range ParseAccounting(record) {
		if !pending[a.ID] {
			add(a)
		}
	}
	res := make([]Accounting, 0, len(order))
	for _, id := range order {
		res = append(res, byID[id])
	}
	return res
}

// accounting is the controller's view of a job as an accounting entry. An
// array task is named as sacct names it, ARRAY_TASK.
func (d JobDetail) accounting(line string) Accounting {
	id := d.ID
	if kv := keyValues(line); kv["ArrayJobId"] != "" && kv["ArrayTaskId"] != "" {
		id = kv["ArrayJobId"] + "_" + kv["ArrayTaskId"]
	}
	return Accounting{ID: id, Name: d.Name, Partition: d.Partition, State: d.State, ExitCode: d.ExitCode,
		Elapsed: d.RunTime, TimeLimit: d.TimeLimit, AllocCPUs: d.NumCPUs, MaxRSSMB: -1,
		Start: d.Start, End: d.End, WorkDir: d.WorkDir}
}

// Outcomes splits acc by the jobs asked for: those whose end is known, and
// the IDs whose end is not. An array counts as known only when sacct lists
// its tasks: in the other sources a missing task would go unnoticed.
func Outcomes(ids []string, acc []Accounting) (known []Accounting, missing []string) {
	for _, id := range ids {
		found, open := false, false
		for _, a := range acc {
			if a.ID == id || strings.HasPrefix(a.ID, id+"_") {
				if a.Final() {
					known, found = append(known, a), true
				}
				open = open || !a.Final() || (a.ID != id && !a.inSacct)
			}
		}
		if !found || open {
			missing = append(missing, id)
		}
	}
	return known, missing
}

// Transient reports an error that says nothing about the jobs: the
// connection or Slurm's controller didn't answer, so ask again.
func Transient(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return errors.Is(err, remote.ErrConnection) || strings.Contains(s, "Unable to contact slurm controller") ||
		strings.Contains(s, "Socket timed out") || strings.Contains(s, "Zero Bytes were transmitted")
}
