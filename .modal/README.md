# Modal release tooling

Modal-proprietary tooling for maintaining our gVisor fork and cutting weekly
releases. Never upstream this directory. The policy source of truth is the
design doc:

  https://app.notion.com/p/modal-com/Modal-s-gVisor-Fork-Maintenance-Release-Process-3981e7f16949814aba40f17c0e5cf5b1

This README only documents the mechanics of the scripts.

## Invariants

- The fork's `master` is a pure fast-forward mirror of `google/gvisor`. It
  never carries Modal commits. Proprietary commits (including this directory)
  live only on `release/*` branches.
- Proprietary commit subjects are prefixed with `MODAL:` so the set is
  greppable during the weekly rebase.
- Release branches are `release/YYYYMMDD`, named for their branch point: the
  `master` commit as of end of day Pacific on that date. Cut about a week
  after the branch point date, so the contents have already soaked in Google's
  own release process. Releases are tagged `YYYYMMDD.N`.

## Weekly release flow

1. Fetch upstream and fast-forward the fork's `master`.
2. `cut-release-branch.sh <YYYYMMDD>` — cuts `release/<YYYYMMDD>` from
   `master` as of `<YYYYMMDD>`; pass a date about a week old.
3. Cherry-pick, in this order:
   1. Upstream commits from master: fixes for bugs already in the branch
      and urgently wanted features. `list-upstream-fix-candidates.sh`
      prints the last week of upstream commits to review by hand.
   2. Unlanded features: open upstream PRs tested and approved internally.
      Record both groups in `cherry-pick-manifest.yaml`, then run
      `apply-manifest.sh <new-branch>`, which applies them in file order.
   3. `rebase-proprietary.sh <prev-branch> <new-branch>` — replays the
      `MODAL:` commit set from last week's release branch on top, so the
      proprietary commits always sit last on the branch.
4. Run the gVisor test suites on the branch.
5. `tag-release.sh <commit> <YYYYMMDD.0> <message-file>` and push the branch.
6. Release to the `modal-labs` workspace, bake ~1 week, then roll out to the
   fleet.

## Patching a live release

`hotfix.sh <release-branch> <fix-ref>...` cherry-picks the fixes onto the
release branch and tags the next `YYYYMMDD.N`. Repointing workspaces at the
new tag is a deploy-side action, out of scope here.

## Not built yet

- CI automation of this process; all scripts are run by hand.
- Deploy-side automation (repointing workspaces at tags).
- The agent-driven classifier for upstream fix candidates;
  `list-upstream-fix-candidates.sh` is a manual-review placeholder.
- Consolidation of pre-existing ad hoc engineer branches into the
  proprietary commit set.
