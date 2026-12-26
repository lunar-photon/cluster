#!/usr/bin/env bash
#
# cluster-test.sh - run the Go tests as a Slurm job on the cluster, not on
# this computer. The test programs are compiled here (static, no Go needed
# there), copied with the sources, and run each in its package's folder.
#
# Usage: tools/cluster-test.sh [-test.run REGEXP] [-test.v]
# Environment: CLUSTER_TEST_HOST (default: host from the cluster config),
#              CLUSTER_TEST_PARTITION (default: short)
set -euo pipefail
cd "$(dirname "$0")/.."

host=${CLUSTER_TEST_HOST:-$(sed -n 's/^host = "\(.*\)"$/\1/p' "${XDG_CONFIG_HOME:-$HOME/.config}/cluster/config.toml")}
[[ -n $host ]] || { echo "no host: set CLUSTER_TEST_HOST" >&2; exit 2; }
part=${CLUSTER_TEST_PARTITION:-short}
rdir=.cache/cluster-tests

stage=build/cluster-test
rm -rf "$stage"
mkdir -p "$stage"
rsync -a --exclude=.git/ --exclude=bin/ --exclude=dist/ --exclude=build/ --exclude=__pycache__/ ./ "$stage/"
for pkg in $(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.Dir}}{{end}}' ./...); do
    echo "${pkg#"$PWD"/}"
done | xargs -P 4 -I{} env CGO_ENABLED=0 go test -c -o "$stage/{}/pkg.test" "./{}"

ssho=(-o BatchMode=yes -o ConnectTimeout=20 -o LogLevel=ERROR)
ssh "${ssho[@]}" "$host" "mkdir -p $rdir"
rsync -az --delete -e "ssh ${ssho[*]}" "$stage/" "$host:$rdir/src/"

# One job runs the packages side by side; it fails if any of them does.
job='cd ~/'$rdir'/src && find . -name pkg.test -printf "%h\n" | sort | xargs -P 4 -I{} bash -c '\''
  if out=$(cd "$1" && ./pkg.test -test.count=1 '"$*"' 2>&1); then r="ok  "; else r=FAIL; fi
  printf "%s\n%s %s\n" "$out" "$r" "${1#./}"; [ "$r" != FAIL ]'\'' _ {}'
set +e
ssh "${ssho[@]}" "$host" "sbatch --wait --quiet -p $part -c 4 --mem=4G -t 00:15:00 -J cluster-tests -o $rdir/out.log --wrap $(printf %q "$job")"
rc=$?
set -e
ssh "${ssho[@]}" "$host" "cat $rdir/out.log"
exit $rc
