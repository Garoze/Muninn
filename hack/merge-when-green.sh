#!/usr/bin/env bash
# Merges a pull request once every check on its head commit has passed.
#
# GH_TOKEN should be the workflow's own token: a merge made with it starts no
# workflows, so release-please cannot run on develop before a cut's back-merge
# has brought the release tag into develop's history.
#
# Usage: merge-when-green.sh <branch>
# Requires: GH_TOKEN and GITHUB_REPOSITORY. CI_TIMEOUT (seconds, default 1200)
# and POLL_INTERVAL (seconds, default 20) are optional.
set -euo pipefail

branch="${1:?usage: merge-when-green.sh <branch>}"
timeout="${CI_TIMEOUT:-1200}"
interval="${POLL_INTERVAL:-20}"

sha="$(gh pr view "$branch" --json headRefOid --jq .headRefOid)"
deadline=$(( $(date +%s) + timeout ))

# One line per workflow run and check run: "<status> <conclusion> <kind> <name>".
ci_state() {
    gh api "repos/$GITHUB_REPOSITORY/actions/runs?head_sha=$sha&per_page=100" \
        --jq '.workflow_runs[] | "\(.status) \(.conclusion // "-") run \(.name)"'
    gh api "repos/$GITHUB_REPOSITORY/commits/$sha/check-runs?per_page=100" \
        --jq '.check_runs[] | "\(.status) \(.conclusion // "-") check \(.name)"'
}

# Runs appear seconds after the pull request opens, and a workflow can add
# checks after its first ones finish, so a pass counts only once a run exists
# and two polls in a row agree.
passes=0
while :; do
    state="$(ci_state)"
    if ! grep -q ' run ' <<< "$state" || grep -qv '^completed ' <<< "$state"; then
        passes=0
    elif failed="$(grep -vE '^completed (success|skipped|neutral) ' <<< "$state")"; then
        echo "CI did not pass on $sha:" >&2
        echo "$failed" >&2
        exit 1
    elif (( ++passes >= 2 )); then
        break
    fi

    if (( $(date +%s) >= deadline )); then
        echo "CI on $sha did not finish within ${timeout}s:" >&2
        echo "${state:-no workflow run started}" >&2
        exit 1
    fi
    sleep "$interval"
done

echo "CI passed on $sha:"
echo "$state"
gh pr merge "$branch" --merge --delete-branch --match-head-commit "$sha"
