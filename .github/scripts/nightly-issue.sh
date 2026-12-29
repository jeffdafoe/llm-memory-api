#!/usr/bin/env bash
# Keeps one open issue for a nightly check that fails (LLM-1632). The nightly
# checks run on no pull request, so nobody sees a red one without this. Salem's
# repository has the same script.
#
# Usage: nightly-issue.sh <name of the check> <result of its job>
#   success        closes the open issue, if there is one
#   anything else  opens the issue, or adds a comment to the open one. That
#                  includes cancelled: a job that ran out of time can end so.
#
# Needs GH_TOKEN (issues: write) and GH_REPO.
set -euo pipefail

check="$1"
result="$2"
label="nightly-failed"
title="Nightly check failed: $check"
run_url="$GITHUB_SERVER_URL/$GH_REPO/actions/runs/$GITHUB_RUN_ID"

# Matched by title, because each nightly check has its own issue under the label.
number="$(TITLE="$title" gh issue list --label "$label" --state open --limit 100 \
    --json number,title --jq '[.[] | select(.title == env.TITLE) | .number][0] // empty')"

if [ "$result" = "success" ]; then
    if [ -n "$number" ]; then
        gh issue close "$number" --comment "Green again: $run_url"
    fi
    exit 0
fi

body="$check ended with \"$result\" on commit $GITHUB_SHA: $run_url

This check runs each night on main and not on pull requests. Look at the run first: the cause can be a change since the last green night, or the runner."

if [ -n "$number" ]; then
    gh issue comment "$number" --body "$body"
else
    gh label create "$label" --color D93F0B --description "A nightly check is red (LLM-1632)" --force
    gh issue create --title "$title" --label "$label" --body "$body"
fi
