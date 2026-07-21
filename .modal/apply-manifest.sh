#!/bin/bash

# Modal proprietary release tooling. See .modal/README.md.
#
# Cherry-picks every commit listed in cherry-pick-manifest.yaml onto the
# given release branch, in manifest order. The manifest is the curated
# execution input; this script makes no decisions about what to include.

set -euo pipefail

usage() {
  echo "usage: $0 <release-branch> [manifest]"
  echo "  e.g.: $0 release/20260706"
  exit 1
}

declare -r upstream="${UPSTREAM_REMOTE:-upstream}"
[[ "$#" -ge 1 ]] || usage
declare -r branch="$1"
declare -r manifest="${2:-$(dirname "$0")/cherry-pick-manifest.yaml}"
[[ -r "${manifest}" ]] || { echo "error: cannot read ${manifest}"; exit 1; }

# Refuse to apply a manifest curated for a different release.
declare -r release="$(sed -n \
  's/^release: *"\{0,1\}\([0-9]\{8\}\)"\{0,1\}.*/\1/p' "${manifest}")"
if [[ "release/${release}" != "${branch}" ]]; then
  echo "error: manifest is for release/${release}, not ${branch}"
  exit 1
fi

# Commit shas in file order, from both single 'commit:' entries and
# 'commits:' block lists of bare shas.
mapfile -t shas < <(awk '
  /^[[:space:]]*-?[[:space:]]*commit:/ {
    s = $0; sub(/.*commit:[[:space:]]*/, "", s)
    sub(/[[:space:]#].*/, "", s); gsub(/["'\'']/, "", s)
    if (s != "") print s
    next
  }
  /^[[:space:]]*-[[:space:]]*[0-9a-f]+[[:space:]]*(#.*)?$/ {
    s = $0; sub(/^[[:space:]]*-[[:space:]]*/, "", s)
    sub(/[[:space:]#].*/, "", s)
    print s
  }' "${manifest}")
if [[ "${#shas[@]}" -eq 0 ]]; then
  echo "error: no commits listed in ${manifest}"
  exit 1
fi

# Make sure every sha is present locally; fetch listed PR heads if not.
missing=false
for sha in "${shas[@]}"; do
  git cat-file -e "${sha}^{commit}" 2>/dev/null || missing=true
done
if "${missing}"; then
  mapfile -t prs < <(awk '/^[[:space:]]*- pr:/ {
    s = $0; sub(/.*pr:[[:space:]]*/, "", s); sub(/[[:space:]#].*/, "", s)
    print s }' "${manifest}")
  for pr in "${prs[@]}"; do
    git fetch "${upstream}" "pull/${pr}/head"
  done
  git fetch "${upstream}"
  for sha in "${shas[@]}"; do
    git cat-file -e "${sha}^{commit}" 2>/dev/null || {
      echo "error: commit ${sha} not found after fetching"; exit 1; }
  done
fi

if [[ "$(git rev-parse --abbrev-ref HEAD)" != "${branch}" ]]; then
  git checkout "${branch}"
fi

echo "Cherry-picking ${#shas[@]} commit(s) onto ${branch}:"
git log --no-walk --oneline "${shas[@]}"
if ! git cherry-pick -x "${shas[@]}"; then
  echo "cherry-pick stopped; resolve and 'git cherry-pick --continue'"
  exit 1
fi
