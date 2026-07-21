#!/bin/bash

# Modal proprietary release tooling. See .modal/README.md.
#
# Tags a release commit as YYYYMMDD.N (annotated) and pushes the tag to the
# fork. Mirrors upstream's tools/tag_release.sh, minus the Piper mapping.

set -euo pipefail

usage() {
  echo "usage: $0 [--no-push] <commit> <YYYYMMDD.N> <message-file>"
  exit 1
}

declare -r remote="${MODAL_REMOTE:-modal}"
push=true
if [[ "${1:-}" == "--no-push" ]]; then
  push=false
  shift
fi
[[ "$#" -eq 3 ]] || usage
declare -r commit="$1"
declare -r release="$2"
declare -r message_file="$3"

if ! git rev-parse --verify --quiet "${commit}^{commit}" >/dev/null; then
  echo "error: unknown commit: ${commit}"
  exit 1
fi
if ! [[ "${release}" =~ ^20[0-9]{6}\.[0-9]+$ ]]; then
  echo "error: unexpected release format: ${release}"
  echo "  ... expected like $(date +%Y%m%d.0)"
  exit 1
fi
if ! [[ -r "${message_file}" ]]; then
  echo "error: message file '${message_file}' is not readable."
  exit 1
fi

# Annotated, to record the tagger. Forced locally in case the same tag is
# being re-applied; the push is not forced and will fail on a real conflict.
git tag -f -F "${message_file}" -a "${release}" "${commit}"
if "${push}"; then
  git push "${remote}" tag "${release}"
fi
