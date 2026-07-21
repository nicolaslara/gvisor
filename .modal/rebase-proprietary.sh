#!/bin/bash

# Modal proprietary release tooling. See .modal/README.md.
#
# Replays the proprietary commit set (MODAL:-prefixed subjects) from the
# previous release branch onto a freshly cut release branch. The previous
# release branch is the source of truth for the proprietary set; there is
# no separate long-lived proprietary branch.

set -euo pipefail

usage() {
  echo "usage: $0 <prev-release-branch> <new-release-branch>"
  echo "  e.g.: $0 release/20260706 release/20260713"
  exit 1
}

declare -r remote="${MODAL_REMOTE:-modal}"
[[ "$#" -eq 2 ]] || usage
declare -r prev="$1"
declare -r new="$2"

git rev-parse --verify --quiet "${prev}" >/dev/null || {
  echo "error: unknown branch: ${prev}"; exit 1; }
git rev-parse --verify --quiet "${new}" >/dev/null || {
  echo "error: unknown branch: ${new}"; exit 1; }

# The proprietary set: MODAL: commits on the previous release branch that
# are not on master.
declare -r base="$(git merge-base "refs/remotes/${remote}/master" "${prev}")"
mapfile -t shas < <(git rev-list --reverse --grep='^MODAL:' "${base}..${prev}")
if [[ "${#shas[@]}" -eq 0 ]]; then
  echo "error: no MODAL: commits found on ${prev}"
  exit 1
fi

echo "Replaying ${#shas[@]} proprietary commit(s) onto ${new}:"
git log --no-walk --oneline "${shas[@]}"

declare -r audit_tag="modal/proprietary@${new##*/}"
git checkout "${new}"
if ! git cherry-pick "${shas[@]}"; then
  echo "cherry-pick stopped; resolve and 'git cherry-pick --continue'," \
       "then tag the tip: git tag ${audit_tag}"
  exit 1
fi

# Audit pointer to the replayed set; not a branch anyone commits onto.
git tag "${audit_tag}"
