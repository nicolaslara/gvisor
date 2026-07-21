#!/bin/bash

# Modal proprietary release tooling. See .modal/README.md.
#
# Cuts release/<YYYYMMDD> from the fork's master as of <YYYYMMDD>. A release
# branch is named for its branch point, not for the day it was cut. Cut about
# a week after the branch point date, so everything in the branch has soaked
# in Google's own release process for at least a week.

set -euo pipefail

usage() {
  echo "usage: $0 [--no-push] <YYYYMMDD>"
  echo "  Creates release/<YYYYMMDD> at master as of <YYYYMMDD> and pushes"
  echo "  it to the '\${MODAL_REMOTE:-modal}' remote. Pass a date about a"
  echo "  week old."
  exit 1
}

declare -r remote="${MODAL_REMOTE:-modal}"
push=true
if [[ "${1:-}" == "--no-push" ]]; then
  push=false
  shift
fi
[[ "$#" -eq 1 ]] || usage
declare -r bp_date="$1"

if ! [[ "${bp_date}" =~ ^20[0-9]{6}$ ]]; then
  echo "error: unexpected branch point date format: ${bp_date}"
  echo "  ... expected like $(date +%Y%m%d)"
  exit 1
fi

declare -r branch="release/${bp_date}"
if git rev-parse --verify --quiet "refs/heads/${branch}" >/dev/null; then
  echo "error: ${branch} already exists"
  exit 1
fi

git fetch "${remote}" master

# Branch point: master tip as of end of day (PT) on the branch point date.
declare -r until="$(TZ=America/Los_Angeles \
  date -d "$(date -d "${bp_date}" +%Y-%m-%d) 23:59:59" \
  +"%Y-%m-%dT%H:%M:%S%z")"
declare -r commit="$(git log "refs/remotes/${remote}/master" --first-parent \
  -1 --format=%H --until="${until}")"
if [[ -z "${commit}" ]]; then
  echo "error: no commit on ${remote}/master before ${until}"
  exit 1
fi

echo "Branch point (master as of ${bp_date} PT):"
git log -1 --oneline "${commit}"
git branch "${branch}" "${commit}"
if "${push}"; then
  git push "${remote}" "${branch}"
fi
