#!/usr/bin/env bash
# Keeps the queue of waiting Dependabot PRs moving (LLM-1500).
#
# The ruleset for main is strict: a PR merges only when it contains the newest
# main. When several Dependabot PRs wait with auto-merge armed, the first merge
# puts the others behind, and neither GitHub nor Dependabot updates a PR that
# is only behind. This script merges main into ONE of them. Its checks then
# run, GitHub merges it, and that push to main starts the next run.
#
# Usage: dependabot-queue.sh check|update
#   check   read only. Prints what it found, and writes waiting=true or
#           waiting=false to GITHUB_OUTPUT: is there a PR to update?
#   update  looks again, and merges main into the PR that has waited longest.
#
# Needs bash, jq, GNU date and gh. GH_TOKEN reads the repository. In update
# mode MERGE_TOKEN writes to it: it must be a token of the merge app, because
# GitHub holds the checks of a push made with the built-in Actions token until
# a person approves them.
#
# A PR is ours to update when Dependabot opened it, its branch is in this
# repository, and auto-merge is armed. dependabot-auto-merge.yml does not arm
# major updates, so those stay for a person. Of these PRs:
#   - one with a failed check is left alone. Nothing here changes its result.
#   - one that already contains main is on its way: nothing is updated until it
#     merges or fails, so that one CI run is spent at a time. After
#     IN_FLIGHT_MAX seconds it counts as stuck and no longer holds the others.
#   - of the rest, the one whose head commit is oldest goes first. An update
#     makes a new head commit, so a PR that never merges goes to the back.
#
# An update makes a PR current, and only a push to main puts it behind again.
# So each PR is updated at most once for each push to main, however often this
# script runs.

set -euo pipefail

MODE="${1:-}"
case "$MODE" in
    check|update) ;;
    *) echo "usage: $0 check|update" >&2; exit 2 ;;
esac

REPO="${GITHUB_REPOSITORY:-jeffdafoe/llm-memory-api}"
BASE="main"
IN_FLIGHT_MAX=7200
RETRY_SLEEP="${RETRY_SLEEP:-10}"
NOW="$(date -u +%s)"

# "[dependabot skip]" lets Dependabot treat the branch as still its own. With
# any other commit on it, Dependabot stops rebasing the PR.
COMMIT_MESSAGE="Merge branch '$BASE' into a waiting Dependabot PR [dependabot skip]"

err="$(mktemp)"
trap 'rm -f "$err"' EXIT

# aheadBy is the number of commits that main has and the PR branch lacks. It is
# exact at once, while mergeStateStatus stays UNKNOWN until GitHub works it out.
QUERY='
query($owner: String!, $name: String!, $base: String!) {
  repository(owner: $owner, name: $name) {
    pullRequests(states: OPEN, baseRefName: $base, first: 100, orderBy: {field: CREATED_AT, direction: ASC}) {
      pageInfo { hasNextPage }
      nodes {
        number
        headRefName
        isCrossRepository
        isDraft
        author { __typename login }
        autoMergeRequest { enabledAt }
        headRef { compare(headRef: $base) { aheadBy } }
        commits(last: 1) { nodes { commit { committedDate statusCheckRollup { state } } } }
      }
    }
  }
}'

# One "STATE NUMBER BRANCH" line for each PR that is ours, the oldest head
# commit first. Titles are not read at all. A branch name comes from outside:
# it is only ever used as a quoted argument, and only when it has the shape
# that Dependabot gives it.
CLASSIFY='
.data.repository.pullRequests.nodes
| map(select(
    .author.__typename == "Bot" and .author.login == "dependabot"
    and .isCrossRepository == false
    and .isDraft == false
    and .autoMergeRequest != null
    and (.headRefName | test("\\Adependabot/[A-Za-z0-9._/@+-]+\\z"))
  ))
| map(
    .commits.nodes[0].commit as $head
    | {
        number,
        branch: .headRefName,
        date: ($head.committedDate | fromdateiso8601),
        checks: ($head.statusCheckRollup.state // "NONE"),
        missing: .headRef.compare.aheadBy
      }
  )
| sort_by(.date, .number)[]
| (
    if .checks == "FAILURE" or .checks == "ERROR" then "failed"
    elif .missing == null then "unknown"
    elif .missing > 0 then "behind"
    elif ($now - .date) < $max then "in-flight"
    else "stuck"
    end
  ) + " \(.number) \(.branch)"
'

# The HTTP status of gh's last error, from the "(HTTP 409)" that ends its line,
# or nothing when GitHub gave no answer.
http_status() {
    tr -d '\r' < "$err" | sed -nE 's/.*\(HTTP ([0-9]{3})\)$/\1/p' | head -n 1
}

# Runs gh, and tries again when the network or GitHub fails (no HTTP status, or
# 5xx). Leaves gh's error text in $err and its answer in REPLY_BODY.
REPLY_BODY=""
gh_retry() {
    local attempt
    for attempt in 1 2 3; do
        if REPLY_BODY="$(gh "$@" 2>"$err")"; then
            return 0
        fi
        if [[ "$(http_status)" == 4* ]] || [ "$attempt" -eq 3 ]; then
            return 1
        fi
        sleep "$RETRY_SLEEP"
    done
}

# gh's error text on one line. It comes from outside: a line break in it could
# start a workflow command of its own.
reason() {
    tr '\r\n' '  ' < "$err"
}

# Sets PRS to the classified lines and BEHIND to the ones to try, in order.
# BEHIND stays empty while a PR is on its way.
PRS=()
BEHIND=()
look() {
    if ! gh_retry api graphql -f query="$QUERY" -f owner="${REPO%%/*}" -f name="${REPO#*/}" -f base="$BASE"; then
        echo "::error::Could not read the open pull requests: $(reason)"
        exit 1
    fi
    local lines state number branch in_flight=""
    # An answer without the expected fields is an error, not an empty queue.
    # tr: jq on Windows, where the tests also run, ends its lines with CRLF.
    if ! lines="$(jq -r --argjson now "$NOW" --argjson max "$IN_FLIGHT_MAX" "$CLASSIFY" <<< "$REPLY_BODY" | tr -d '\r')"; then
        echo "::error::Could not read GitHub's answer about the open pull requests."
        exit 1
    fi
    if [ "$(jq '.data.repository.pullRequests.pageInfo.hasNextPage' <<< "$REPLY_BODY" | tr -d '\r')" = "true" ]; then
        echo "::warning::More than 100 pull requests are open. Only the oldest 100 were looked at."
    fi
    PRS=()
    BEHIND=()
    while read -r state number branch; do
        if [ -z "$state" ]; then
            continue
        fi
        PRS+=("$state $number $branch")
        case "$state" in
            behind)
                echo "PR $number is behind $BASE."
                BEHIND+=("$number $branch")
                ;;
            in-flight)
                echo "PR $number contains $BASE and is on its way."
                in_flight="$number"
                ;;
            failed)
                echo "PR $number has a failed check and is left alone."
                ;;
            stuck)
                echo "::warning::PR $number contains $BASE and has no failed check, but has not merged for $((IN_FLIGHT_MAX / 3600)) hours. It no longer holds the others."
                ;;
            unknown)
                echo "PR $number has no branch to compare and is left alone."
                ;;
        esac
    done <<< "$lines"
    if [ "${#PRS[@]}" -eq 0 ]; then
        echo "No Dependabot PR waits with auto-merge armed."
    fi
    if [ -n "$in_flight" ]; then
        BEHIND=()
    fi
}

# try_update NUMBER BRANCH
# Returns 0 when the PR is on its way now, and 1 when the next one can be tried.
# Sets REFUSED when GitHub refused for a reason that is not known here: the next
# PR is still tried, because the reason may lie in this one, but the run fails
# when none can be updated. No answer from GitHub ends the script.
#
# Whether the PR qualifies is decided in look, not in the merge call. In the
# second between them Dependabot can rebase it, or somebody can close or disarm
# it. The merge then still happens, on a branch of Dependabot.
REFUSED=""
try_update() {
    local number="$1" branch="$2" status
    if GH_TOKEN="$MERGE_TOKEN" gh_retry api -X POST "repos/$REPO/merges" \
        -f base="$branch" -f head="$BASE" -f commit_message="$COMMIT_MESSAGE"; then
        # An empty answer is HTTP 204: the branch contains main already.
        if [ -z "$REPLY_BODY" ]; then
            echo "PR $number contains $BASE already."
        else
            echo "::notice::Merged $BASE into PR $number. It merges when its checks pass."
        fi
        return 0
    fi
    status="$(http_status)"
    if [[ "$status" != 4* ]]; then
        echo "::error::Could not merge $BASE into PR $number: $(reason)"
        exit 1
    fi
    # The app has no Workflows permission, on purpose. GitHub refuses the merge
    # commit when it holds a workflow file that no branch has yet, which needs
    # a change to one file on both sides.
    if grep -qi 'workflow' "$err"; then
        echo "::warning::GitHub refused to merge $BASE into PR $number, because it changes a workflow file. Dependabot updates the PR at its next weekly run, or update it by hand."
        return 1
    fi
    if [ "$status" = 409 ]; then
        echo "PR $number conflicts with $BASE. Dependabot rebases it."
        return 1
    fi
    if [ "$status" = 404 ] && grep -q 'Base does not exist' "$err"; then
        echo "The branch of PR $number is gone."
        return 1
    fi
    echo "::warning::GitHub refused to merge $BASE into PR $number: $(reason)"
    REFUSED=1
    return 1
}

if [ "$MODE" = "check" ]; then
    look
    waiting=false
    if [ "${#BEHIND[@]}" -gt 0 ]; then
        waiting=true
    fi
    echo "waiting=$waiting"
    echo "waiting=$waiting" >> "${GITHUB_OUTPUT:-/dev/null}"
    exit 0
fi

if [ -z "${MERGE_TOKEN:-}" ]; then
    echo "::error::MERGE_TOKEN is empty."
    exit 1
fi
look
for pr in "${BEHIND[@]}"; do
    if try_update "${pr%% *}" "${pr#* }"; then
        exit 0
    fi
done
if [ -n "$REFUSED" ]; then
    echo "::error::No PR could be updated. Look at the refusals above."
    exit 1
fi
echo "Nothing to update."
