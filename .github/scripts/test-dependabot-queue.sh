#!/usr/bin/env bash
# Tests for dependabot-queue.sh (LLM-1500). Runs in CI (ci.yml, "Script Tests").
#
# No GitHub: a stub gh, first on PATH, answers the query with the PRs of the
# case and each merge with the answer the case sets. It writes down every
# merge it is asked for, and which token asked.
#
# SHARD=i SHARDS=n (i from 0) runs every n-th case, so that a machine where
# processes start slowly (Windows) can run the shards at the same time.

set -u

here="$(cd "$(dirname "$0")" && pwd)"
script="$here/dependabot-queue.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fail=0

mkdir "$work/bin"
cat > "$work/bin/gh" <<'STUB'
#!/usr/bin/env bash
# Files in $STUB: query.json, query.fails (how many times the query fails
# first), and merge.<number> per PR: "201", "204", "<status> <message>" or
# "down <times>" (no answer that many times, then 201).
if [ "$1 $2" = "api graphql" ]; then
    echo x >> "$STUB/queries"
    if [ "$(wc -l < "$STUB/queries")" -le "$(cat "$STUB/query.fails" 2>/dev/null || echo 0)" ]; then
        echo "gh: Bad Gateway (HTTP 502)" >&2
        exit 1
    fi
    cat "$STUB/query.json"
    exit 0
fi
base=""
message=""
for arg in "$@"; do
    case "$arg" in
        base=*) base="${arg#base=}" ;;
        commit_message=*) message="${arg#commit_message=}" ;;
    esac
done
number="${base##*-}"
echo "$number" >> "$STUB/merges"
printf '%s|%s|%s\n' "$GH_TOKEN" "$base" "$message" >> "$STUB/merge-details"
read -r status text < "$STUB/merge.$number"
case "$status" in
    201) echo '{"sha":"abc"}' ;;
    204) ;;
    down)
        if [ "$(grep -cx "$number" "$STUB/merges")" -le "$text" ]; then
            echo "error connecting to api.github.com" >&2
            exit 1
        fi
        echo '{"sha":"abc"}'
        ;;
    *)
        echo "{\"message\":\"$text\"}"
        echo "gh: $text (HTTP $status)" >&2
        exit 1
        ;;
esac
STUB
chmod +x "$work/bin/gh"

# start NAME: a new case with no PRs. In a case of another shard, the
# functions below do nothing.
case_count=0
cases_run=0
skip=""
start() {
    name="$1"
    skip=""
    if [ $((case_count % ${SHARDS:-1})) -ne "${SHARD:-0}" ]; then
        skip=1
    else
        cases_run=$((cases_run + 1))
    fi
    case_count=$((case_count + 1))
    export STUB="$work/case"
    rm -rf "$STUB"
    mkdir "$STUB"
    nodes='[]'
}

# pr NUMBER AGE_MINUTES CHECKS MISSING [JQ_EDIT]
# Adds a waiting Dependabot PR. AGE is the age of its head commit, CHECKS the
# rollup state (or null), MISSING the number of main's commits it lacks (or
# null). JQ_EDIT changes the node. Its merge answers 201 until the case says
# something else.
pr() {
    [ -z "$skip" ] || return 0
    local date
    date="$(date -u -d "-$2 minutes" +%FT%TZ)"
    nodes="$(jq -c --argjson n "$1" --arg date "$date" --arg checks "$3" --argjson missing "$4" '. + [{
        number: $n,
        headRefName: "dependabot/go_modules/go/server/golang.org/x/text-\($n)",
        isCrossRepository: false,
        isDraft: false,
        author: {__typename: "Bot", login: "dependabot"},
        autoMergeRequest: {enabledAt: $date},
        headRef: {compare: {aheadBy: $missing}},
        commits: {nodes: [{commit: {
            committedDate: $date,
            statusCheckRollup: (if $checks == "null" then null else {state: $checks} end)
        }}]}
    } | '"${5:-.}"']' <<< "$nodes")"
    echo 201 > "$STUB/merge.$1"
}

# run MODE: runs the script on the case. Sets out and rc.
run() {
    [ -z "$skip" ] || return 0
    jq -c '{data: {repository: {pullRequests: {pageInfo: {hasNextPage: '"${more:-false}"'}, nodes: .}}}}' <<< "$nodes" > "$STUB/query.json"
    run_raw "$1"
}
run_raw() {
    [ -z "$skip" ] || return 0
    : > "$STUB/output"
    out="$(PATH="$work/bin:$PATH" GH_TOKEN=read-token MERGE_TOKEN="${merge_token-app-token}" \
        GITHUB_REPOSITORY=o/r GITHUB_OUTPUT="$STUB/output" RETRY_SLEEP=0 \
        bash "$script" "$1" 2>&1)"
    rc=$?
}

# expect WHAT GOT WANT
expect() {
    [ -z "$skip" ] || return 0
    if [ "$2" = "$3" ]; then
        echo "ok: $name: $1"
    else
        echo "FAIL: $name: $1: got [$2], want [$3]"
        printf '%s\n' "$out" | sed 's/^/    /'
        fail=1
    fi
}
merges() { paste -sd ' ' "$STUB/merges" 2>/dev/null; }

# both WAITING MERGES RC: runs check, then update, and compares the output of
# the first and the merges and exit code of the second.
both() {
    [ -z "$skip" ] || return 0
    run check
    expect "check" "$(cat "$STUB/output") rc=$rc merges=$(merges)" "waiting=$1 rc=0 merges="
    run update
    expect "update" "$(merges) rc=$rc" "$2 rc=$3"
}

# says TEXT: the last run printed TEXT.
says() {
    [ -z "$skip" ] || return 0
    if grep -qF -- "$1" <<< "$out"; then
        echo "ok: $name: says \"$1\""
    else
        expect "message" "$out" "$1"
    fi
}

start "no PR waits"
both false "" 0
says "No Dependabot PR waits"

start "one at a time, the longest wait first"
pr 12 100 SUCCESS 3
pr 11 300 SUCCESS 3
pr 13 200 SUCCESS 3
both true "11" 0
expect "token, branch and message" "$(cat "$STUB/merge-details")" \
    "app-token|dependabot/go_modules/go/server/golang.org/x/text-11|Merge branch 'main' into a waiting Dependabot PR [dependabot skip]"

start "behind while its checks still run (a push to main during its CI)"
pr 11 3 PENDING 1
both true "11" 0

start "a PR that contains main holds the others"
pr 11 300 SUCCESS 2
pr 12 3 PENDING 0
both false "" 0
says "PR 12 contains main and is on its way."

start "a fresh head with no checks yet is on its way"
pr 11 300 SUCCESS 2
pr 12 0 null 0
both false "" 0

start "a PR that contains main but never merges stops holding the others"
pr 11 300 SUCCESS 2
pr 12 121 PENDING 0
both true "11" 0
says "::warning::PR 12 contains main"

start "a PR that never merges goes to the back after its update"
pr 11 10 PENDING 1
pr 12 300 SUCCESS 9
both true "12" 0

start "a failed check is left alone and does not stop the others"
pr 11 300 FAILURE 5
pr 12 250 ERROR 5
pr 13 200 SUCCESS 5
both true "13" 0

start "a PR that failed after its update does not hold the others"
pr 11 5 FAILURE 0
pr 12 300 SUCCESS 5
both true "12" 0

start "only failed PRs"
pr 11 300 FAILURE 5
both false "" 0

start "a major update (auto-merge not armed) stays for a person"
pr 11 300 SUCCESS 5 '.autoMergeRequest = null'
both false "" 0

start "not ours: a fork, a person, another bot, a user named dependabot, a draft"
pr 11 300 SUCCESS 5 '.isCrossRepository = true'
pr 12 300 SUCCESS 5 '.author = {__typename: "User", login: "jeffdafoe"}'
pr 13 300 SUCCESS 5 '.author.login = "renovate"'
pr 14 300 SUCCESS 5 '.author.__typename = "User"'
pr 15 300 SUCCESS 5 '.isDraft = true'
pr 16 300 SUCCESS 5 '.author = null'
both false "" 0

start "a branch name that Dependabot does not make"
pr 11 300 SUCCESS 5 '.headRefName = "main"'
pr 12 300 SUCCESS 5 ".headRefName = \"dependabot/x\$(touch $work/pwned)-12\""
pr 13 300 SUCCESS 5 '.headRefName = "dependabot/x\n::error::y-13"'
both false "" 0
expect "nothing ran" "$(ls "$work" | paste -sd ' ' -)" "bin case"

start "the branch is gone at the query"
pr 11 300 SUCCESS null '.headRef = null'
pr 12 200 SUCCESS 5
both true "12" 0

start "a conflict goes to Dependabot, and the next PR is tried"
pr 11 300 SUCCESS 5
pr 12 200 SUCCESS 5
echo "409 Merge conflict" > "$STUB/merge.11"
both true "11 12" 0
says "PR 11 conflicts with main."

start "only a conflict"
pr 11 300 SUCCESS 5
echo "409 Merge conflict" > "$STUB/merge.11"
both true "11" 0
says "Nothing to update."

start "the branch goes away before the merge"
pr 11 300 SUCCESS 5
pr 12 200 SUCCESS 5
echo "404 Base does not exist" > "$STUB/merge.11"
both true "11 12" 0

start "a workflow file that the app may not write"
pr 11 300 SUCCESS 5
pr 12 200 SUCCESS 5
echo '403 refusing to allow a GitHub App to create or update workflow `.github/workflows/ci.yml` without `workflows` permission' > "$STUB/merge.11"
both true "11 12" 0
says "::warning::GitHub refused to merge main into PR 11"

start "Dependabot rebased the PR in between"
pr 11 300 SUCCESS 5
pr 12 200 SUCCESS 5
echo 204 > "$STUB/merge.11"
both true "11" 0
says "PR 11 contains main already."

start "a refusal of an unknown kind does not stop the others"
pr 11 300 SUCCESS 5
pr 12 200 SUCCESS 5
echo "403 Resource not accessible by integration" > "$STUB/merge.11"
both true "11 12" 0
says "::warning::GitHub refused to merge main into PR 11: gh: Resource not accessible by integration (HTTP 403)"

start "the app has lost its permission"
pr 11 300 SUCCESS 5
pr 12 200 SUCCESS 5
echo "403 Resource not accessible by integration" > "$STUB/merge.11"
echo "403 Resource not accessible by integration" > "$STUB/merge.12"
both true "11 12" 1
says "::error::No PR could be updated."

start "the app cannot see the repository (404 is not always a deleted branch)"
pr 11 300 SUCCESS 5
echo "404 Not Found" > "$STUB/merge.11"
both true "11" 1

start "the text of a known answer with another status"
pr 11 300 SUCCESS 5
echo "403 Base does not exist (HTTP 409) for you" > "$STUB/merge.11"
both true "11" 1
says "::warning::GitHub refused to merge main into PR 11"

start "GitHub fails with the text of a refusal"
pr 11 300 SUCCESS 5
echo "503 the workflow service is down, HTTP 409" > "$STUB/merge.11"
both true "11 11 11" 1
says "::error::Could not merge main into PR 11"

start "a line break in GitHub's text cannot start a workflow command"
pr 11 300 SUCCESS 5
printf '422 x\r::add-mask::y\n' > "$STUB/merge.11"
both true "11" 1
expect "lines that start with ::add-mask" "$(tr '\r' '\n' <<< "$out" | grep -c '^::add-mask')" "0"

start "more than 100 open pull requests"
pr 11 300 SUCCESS 5
more=true both true "11" 0
says "::warning::More than 100 pull requests are open."

start "the network fails twice at the merge"
pr 11 300 SUCCESS 5
echo "down 2" > "$STUB/merge.11"
both true "11 11 11" 0

start "the network stays down at the merge"
pr 11 300 SUCCESS 5
echo "down 9" > "$STUB/merge.11"
both true "11 11 11" 1

start "GitHub fails twice at the query"
pr 11 300 SUCCESS 5
echo 2 > "$STUB/query.fails"
run check
expect "check" "$(cat "$STUB/output") rc=$rc" "waiting=true rc=0"

start "GitHub stays down at the query"
echo 9 > "$STUB/query.fails"
run check
expect "check" "$(cat "$STUB/output") rc=$rc" " rc=1"
says "::error::Could not read the open pull requests"

start "an answer without pull requests is an error, not an empty queue"
echo '{"data":{"repository":null}}' > "$STUB/query.json"
run_raw check
expect "check" "$(cat "$STUB/output") rc=$rc" " rc=1"

start "no app token"
pr 11 300 SUCCESS 5
merge_token="" run update
expect "update" "$(merges) rc=$rc" " rc=1"
says "::error::MERGE_TOKEN is empty."

if [ "$fail" -ne 0 ]; then
    echo "FAILED"
    exit 1
fi
echo "All cases pass ($cases_run of $case_count run)."
