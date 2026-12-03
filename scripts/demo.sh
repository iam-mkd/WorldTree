#!/usr/bin/env bash
# Two agents, one app: start two worlds of the bundled Spring sample side by side, show their ports,
# prove they share no port, volume, Postgres or Redis data, then remove both.
#
# Needs Docker with Compose >= 2.24 and worldtree on PATH (or WORLDTREE=/path/to/worldtree).
# The first run builds the sample app image (a few minutes); later runs reuse it.
set -euo pipefail

wt=${WORLDTREE:-worldtree}
case $wt in
/* | [A-Za-z]:*) ;;      # absolute (incl. Windows drive paths)
*/*) wt="$PWD/$wt" ;;    # relative path: the script cds later
esac
repo=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/worldtree-demo.XXXXXX")

cleanup() {
	"$wt" down "$work/agent-a" >/dev/null 2>&1 || true
	"$wt" down "$work/agent-b" >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT

run() {
	printf '\n$ %s\n' "$*"
	"$@"
}

# Two copies of the same compose project, as two agents' worktrees would be. The sample is the
# colliding original: fixed container names and host ports 5432, 6379, 8080.
cp -R "$repo/testdata/compose/spring-notes" "$work/agent-a"
cp -R "$repo/testdata/compose/spring-notes" "$work/agent-b"
cd "$work"

run "$wt" up agent-a
run "$wt" up agent-b
run "$wt" ps
run "$wt" env agent-b
run "$wt" doctor --prove
run "$wt" down agent-a
run "$wt" down agent-b
