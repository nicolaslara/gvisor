#!/bin/bash

# Modal proprietary release tooling. See .modal/README.md.
#
# Patches a live release: cherry-picks the given fixes onto the release
# branch and tags the next YYYYMMDD.N. Repointing workspaces at the new tag
# is a deploy-side action, out of scope here.

set -euo pipefail

usage() {
  echo "usage: $0 [--no-push] <release-branch> <fix-ref>..."
  echo "  e.g.: $0 release/20260706 abc123def"
  exit 1
}

push_flag=""
if [[ "${1:-}" == "--no-push" ]]; then
  push_flag="--no-push"
  shift
fi
declare -r remote="${MODAL_REMOTE:-modal}"
[[ "$#" -ge 2 ]] || usage
declare -r branch="$1"
shift

declare -r cut_date="${branch##*/}"
if ! [[ "${cut_date}" =~ ^20[0-9]{6}$ ]]; then
  echo "error: cannot derive cut date from branch name: ${branch}"
  exit 1
fi

if [[ "$(git rev-parse --abbrev-ref HEAD)" != "${branch}" ]]; then
  git checkout "${branch}"
fi
if ! git cherry-pick -x "$@"; then
  echo "cherry-pick stopped; resolve and 'git cherry-pick --continue'," \
       "then re-run tag-release.sh by hand"
  exit 1
fi

# Next patch number: one past the highest existing YYYYMMDD.N tag.
declare -r last="$(git tag -l "${cut_date}.*" | sed "s/^${cut_date}\.//" |
  sort -n | tail -1)"
declare -r next="${cut_date}.$(( ${last:--1} + 1 ))"

declare -r message_file="$(mktemp)"
trap 'rm -f "${message_file}"' EXIT
{
  echo "Patch release ${next}."
  echo
  git log --no-walk --format='%h %s' "$@"
} > "${message_file}"

"$(dirname "$0")/tag-release.sh" ${push_flag} HEAD "${next}" "${message_file}"
if [[ -z "${push_flag}" ]]; then
  git push "${remote}" "${branch}"
fi
