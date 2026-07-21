#!/bin/bash

# Modal proprietary release tooling. See .modal/README.md.
#
# Prints the last week of upstream commits for a human to review when
# selecting fixes to cherry-pick onto a fresh release branch (fixes for bugs
# the branch point already contains). Placeholder for the agent-driven
# classifier described in the design doc; this makes no decisions.

set -euo pipefail

usage() {
  echo "usage: $0 [days]"
  echo "  Lists commits on upstream master from the last <days> (default 7)."
  exit 1
}

declare -r upstream="${UPSTREAM_REMOTE:-upstream}"
[[ "${1:-}" == "-h" || "${1:-}" == "--help" ]] && usage
declare -r days="${1:-7}"

git fetch "${upstream}" master
git log "refs/remotes/${upstream}/master" --first-parent \
  --since="${days} days ago" --date=short --format='%h %ad %s'
