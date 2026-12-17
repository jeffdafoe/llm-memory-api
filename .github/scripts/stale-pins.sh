#!/usr/bin/env bash
# Weekly check for version pins that Dependabot does not watch (LLM-923).
#
# Dependabot plus dependabot-auto-merge.yml keeps npm, Go modules and Actions
# current for patch and minor updates. This script covers the rest:
#   - exact pins nothing else bumps: the Go toolchain, and cosign (the build
#     verifier the deploy installs, group_vars/all.yml, and its copy in the
#     verify-build CI job)
#   - major lines that only end by choice: PostgreSQL and Node.js, flagged
#     near end of life. The server's own weekly check
#     (`memory-api staleness-check`) warns on the installed versions, 90 days
#     out; this one reads the repo pins, a year out.
#   - Dependabot PRs that wait for a person (majors are not auto-merged)
#   - Go dependencies with a newer major module path, which Dependabot never
#     offers because a new major is a new import path (pgx/v5 -> pgx/v6)
#   - client tool changes on main that no release ships yet. The server is
#     rebuilt on every deploy, but the client tools ship only when someone
#     tags v*, so a toolchain bump can sit unreleased (LLM-979 did)
#
# Usage: stale-pins.sh [report|issue]
#   report  print the report (and write it to the step summary in CI). Default.
#   issue   also open, update or close the one open issue labelled stale-pins.
#
# A stale pin is a finding, not a failure: the run stays green and the issue
# carries the list. The run fails only when a check cannot complete (a source
# is down, a pin cannot be read), and then it leaves the issue alone, so an
# outage can never close an issue whose pins are still stale.
#
# Every finding has a stable ID, shown in the report. A finding someone has
# decided to live with goes in .github/stale-pins-accepted with a review date
# (LLM-1093): until that date it is listed as accepted and does not keep the
# issue open.
#
# Needs bash, curl, jq, GNU date/sed/sort and an authenticated gh (GH_TOKEN).

set -euo pipefail
# An unexpected exit under set -e would end the run with no report and no
# reason. Say so on the way out. REPORT_PRINTED is set once the report is out.
REPORT_PRINTED=""
trap 'rc=$?; if [ "$rc" -ne 0 ] && [ -z "$REPORT_PRINTED" ]; then echo "stale-pins.sh: stopped with exit $rc before the report was printed" >&2; fi' EXIT

MODE="${1:-report}"
case "$MODE" in
    report|issue) ;;
    *) echo "usage: $0 [report|issue]" >&2; exit 2 ;;
esac

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
REPO="${GITHUB_REPOSITORY:-jeffdafoe/llm-memory-api}"
LABEL="stale-pins"
ISSUE_TITLE="Stale version pins"
ACCEPTED_FILE=".github/stale-pins-accepted"
DEPENDABOT_MAX_AGE_DAYS=14
EOL_WARN_MONTHS=12

TODAY="$(date -u +%F)"
EOL_WARN_DATE="$(date -u -d "+${EOL_WARN_MONTHS} months" +%F)"

findings=()
finding_ids=()
accepted=()
errors=()

# finding ID TEXT
# ID names the finding the same way every week (it carries no version), so an
# entry in ACCEPTED_FILE keeps matching while the latest release moves on.
# It carries no location either: the copies of one pin, and one module
# required in more than one go.mod, share an ID, so one entry accepts them
# all. They are one decision and are upgraded together.
finding() {
    finding_ids+=("$1")
    findings+=("$2 ID: \`$1\`.")
}

error() {
    errors+=("$1")
}

fetch() {
    curl -fsSL --retry 2 --max-time 30 "$1"
}

# True when version $1 sorts before version $2.
version_lt() {
    [ "$1" != "$2" ] && [ "$(printf '%s\n%s\n' "$1" "$2" | sort -V | head -n 1)" = "$1" ]
}

# $1 with leading and trailing whitespace removed.
trim() {
    local s="$1"
    s="${s#"${s%%[![:space:]]*}"}"
    s="${s%"${s##*[![:space:]]}"}"
    printf '%s' "$s"
}

# Value of a top-level key in an Ansible vars file, quotes stripped.
yaml_var() {
    sed -nE "s/^$2:[[:space:]]*\"?([^\"#[:space:]]*)\"?.*/\1/p" "$ROOT/$1" | head -n 1
}

# compare_pins NAME LATEST "where=version"...
# Flags each pin older than LATEST (skipped when LATEST is empty) and flags the
# set when the pins disagree, since every copy has to change together. The
# finding ID is NAME in lower case with dashes ("Go toolchain" is
# go-toolchain), and "<ID> mismatch" for the disagreement.
compare_pins() {
    local name="$1" latest="$2"
    shift 2
    local id pin where version seen=""
    id="$(printf '%s' "$name" | tr '[:upper:] ' '[:lower:]-')"
    for pin in "$@"; do
        where="${pin%%=*}"
        version="${pin#*=}"
        if [ -z "$version" ]; then
            error "$name: could not read the version from \`$where\`."
            continue
        fi
        if [ -n "$latest" ] && version_lt "$version" "$latest"; then
            finding "$id" "**$name**: \`$where\` pins $version. The latest stable release is $latest."
        fi
        seen+="$version"$'\n'
    done
    local distinct
    distinct="$(printf '%s' "$seen" | sort -u)"
    if [ "$(printf '%s\n' "$distinct" | grep -c .)" -gt 1 ]; then
        finding "$id mismatch" "**$name**: the pins disagree ($(printf '%s\n' "$distinct" | paste -sd, - | sed 's/,/, /g')). Change every copy together."
    fi
}

check_go_toolchain() {
    local latest
    if ! latest="$(fetch 'https://go.dev/dl/?mode=json' | jq -r '[.[] | select(.stable)][0].version // empty | ltrimstr("go")')" || [ -z "$latest" ]; then
        error "Go: could not read the latest stable release from go.dev."
        return
    fi
    compare_pins "Go toolchain" "$latest" \
        "go/server/go.mod=$(sed -n 's/^toolchain go//p' "$ROOT/go/server/go.mod")" \
        "go/client/go.mod=$(sed -n 's/^toolchain go//p' "$ROOT/go/client/go.mod")" \
        "scripts/release-archive/go.mod=$(sed -n 's/^toolchain go//p' "$ROOT/scripts/release-archive/go.mod")"
}

# cosign has no security-only signal here (its checksums are pinned beside the
# version), so any newer release is a finding. Raising it means the version
# and both checksums in group_vars/all.yml and the cosign-release in ci.yml.
check_cosign() {
    local latest
    if ! latest="$(gh api repos/sigstore/cosign/releases/latest --jq '.tag_name | ltrimstr("v")')" || [ -z "$latest" ]; then
        error "cosign: could not read the latest release from GitHub."
        return
    fi
    compare_pins "cosign" "$latest" \
        "infrastructure/group_vars/all.yml cosign_version=$(yaml_var infrastructure/group_vars/all.yml cosign_version | sed 's/^v//')" \
        ".github/workflows/ci.yml cosign-release=$(sed -nE "s/^[[:space:]]*cosign-release:[[:space:]]*'?v?([^'[:space:]]*)'?.*/\1/p" "$ROOT/.github/workflows/ci.yml" | head -n 1)"
}

# file_pins NAME FILE KEY VALUE_RE GROUP
# Sets FILE_PINS to one "FILE:LINE=major" pin for each active (not commented)
# YAML line "KEY: value" in FILE. Every such value must match VALUE_RE, and
# capture group GROUP is the major. A value that does not match (an expression,
# a new spelling, an unrelated value under the same key) is an error, so one job
# cannot drop out of the check while the others keep it green. No KEY line at
# all is an error too: the pin moved or was renamed. It fills a global instead
# of printing, because error() must run in this shell, not in a command
# substitution.
FILE_PINS=()
file_pins() {
    local name="$1" file="$2" key="$3" value_re="$4" group="$5"
    local lines rc=0 entry number value found=0
    FILE_PINS=()
    if [ ! -r "$ROOT/$file" ]; then
        error "$name: cannot read \`$file\`."
        return
    fi
    # grep exits 1 for no match and 2 for a read error.
    lines="$(grep -nE "^[[:space:]]*(-[[:space:]]+)?${key}:" "$ROOT/$file")" || rc=$?
    if [ "$rc" -gt 1 ]; then
        error "$name: cannot read \`$file\`."
        return
    fi
    while IFS= read -r entry; do
        if [ -z "$entry" ]; then
            continue
        fi
        number="${entry%%:*}"
        value="${entry#*:}"
        value="${value#*"${key}":}"
        value="${value%%#*}"
        value="${value#"${value%%[![:space:]]*}"}"
        value="${value%"${value##*[![:space:]]}"}"
        if [[ "$value" =~ ^\'(.*)\'$ ]] || [[ "$value" =~ ^\"(.*)\"$ ]]; then
            value="${BASH_REMATCH[1]}"
        fi
        found=1
        if [[ "$value" =~ $value_re ]]; then
            FILE_PINS+=("$file:$number=${BASH_REMATCH[$group]}")
        else
            error "$name: cannot read the version in \`$file\` line $number (\`$value\`)."
        fi
    done <<< "$lines"
    if [ "$found" -eq 0 ]; then
        error "$name: found no version in \`$file\`."
    fi
}

# check_eol PRODUCT NAME "where=major"...
# endoflife.date returns eol as a date, or false while no date is set.
check_eol() {
    local product="$1" name="$2"
    shift 2
    compare_pins "$name major" "" "$@"

    local majors major json eol
    # sed, not grep: grep exits 1 when every pin is unreadable, and under
    # pipefail that would end the script before the report is printed.
    majors="$(for pin in "$@"; do printf '%s\n' "${pin#*=}"; done | sed '/^$/d' | sort -u)"
    for major in $majors; do
        # Anything but a boolean or a real YYYY-MM-DD date is an error. A
        # missing or null eol must not read as "still supported".
        if ! json="$(fetch "https://endoflife.date/api/$product/$major.json")" \
            || ! eol="$(printf '%s' "$json" | jq -er '.eol | if type == "boolean" then tostring elif type == "string" and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}$") then . else error("bad eol") end')" \
            || { [ "$eol" != "true" ] && [ "$eol" != "false" ] && [ "$(date -u -d "$eol" +%F 2>/dev/null)" != "$eol" ]; }; then
            error "$name: could not read the end-of-life date of $major from endoflife.date."
            continue
        fi
        if [ "$eol" = "false" ]; then
            continue
        fi
        if [ "$eol" = "true" ]; then
            finding "eol $product $major" "**$name $major** is past end of life."
        elif [[ "$eol" < "$TODAY" ]]; then
            finding "eol $product $major" "**$name $major** reached end of life on $eol."
        elif [[ "$eol" < "$EOL_WARN_DATE" ]]; then
            finding "eol $product $major" "**$name $major** reaches end of life on $eol, less than $EOL_WARN_MONTHS months from now."
        fi
    done
}

check_postgres() {
    # The only images in ci.yml are the Postgres service containers
    # (pgvector/pgvector:pgNN, pulled from a mirror), so every image line
    # must name a Postgres major. A new, unrelated image makes this an error until it is handled
    # here, which is louder than skipping a Postgres job by mistake.
    file_pins "PostgreSQL" .github/workflows/ci.yml image \
        '^((mirror\.gcr\.io/)?pgvector/pgvector:pg|postgres:)([0-9]+)([.-].*)?$' 3
    check_eol postgresql "PostgreSQL" \
        "infrastructure/group_vars/all.yml postgresql_version=$(yaml_var infrastructure/group_vars/all.yml postgresql_version)" \
        "${FILE_PINS[@]}"
}

check_node() {
    file_pins "Node.js" .github/workflows/ci.yml node-version '^([0-9]+)(\.[0-9x]+)*$' 1
    check_eol nodejs "Node.js" "${FILE_PINS[@]}"
}

check_dependabot_prs() {
    local cutoff prs limit=200
    cutoff="$(date -u -d "-${DEPENDABOT_MAX_AGE_DAYS} days" +%FT%TZ)"
    # The age filter runs on the server, so the limit applies only to old PRs.
    # dependabot.yml caps open PRs far below it; a full page still means the
    # list may be cut short, and that is an error rather than a clean result.
    if ! prs="$(gh pr list -R "$REPO" --author app/dependabot --state open --limit "$limit" \
        --search "created:<$cutoff" --json number,title,createdAt,url \
        --jq ".[] | \"[#\(.number)](\(.url)) \(.title) (open since \(.createdAt[0:10]))\"")"; then
        error "Dependabot: could not list open pull requests."
        return
    fi
    if [ "$(printf '%s\n' "$prs" | grep -c .)" -ge "$limit" ]; then
        error "Dependabot: $limit or more old PRs are open, so the list may be incomplete."
        return
    fi
    local pr
    while IFS= read -r pr; do
        if [ -z "$pr" ]; then
            continue
        fi
        if [[ "$pr" =~ ^\[#([0-9]+)\] ]]; then
            finding "dependabot #${BASH_REMATCH[1]}" "**Dependabot PR waiting more than $DEPENDABOT_MAX_AGE_DAYS days**: $pr"
        else
            error "Dependabot: cannot read the PR number from \`$pr\`."
        fi
    done <<< "$prs"
}

# Direct requirements of a go.mod as "path version" lines.
direct_requires() {
    awk '
        /^require \(/ { block = 1; next }
        block && /^\)/ { block = 0; next }
        block && NF >= 2 && !/\/\/ indirect/ { print $1, $2 }
        /^require [^(]/ && !/\/\/ indirect/ { print $2, $3 }
    ' "$1"
}

# Module path of the next major version, or nothing when there is none to look
# for. A v0 module goes to v1 at the same path, and Dependabot offers that one.
next_major_path() {
    local path="$1" version="$2"
    case "$version" in
        v0.*|*+incompatible) return ;;
    esac
    if [[ "$path" =~ ^(gopkg\.in/.+)\.v([0-9]+)$ ]]; then
        echo "${BASH_REMATCH[1]}.v$((BASH_REMATCH[2] + 1))"
    elif [[ "$path" =~ ^(.+)/v([0-9]+)$ ]] && [ "${BASH_REMATCH[2]}" -ge 2 ]; then
        echo "${BASH_REMATCH[1]}/v$((BASH_REMATCH[2] + 1))"
    else
        echo "$path/v2"
    fi
}

# check_go_majors GO_MOD
# Asks the module proxy whether the next major path has a tagged stable release.
# Only N+1 is probed. A module that skips a major (v5 straight to v7) is missed.
check_go_majors() {
    local gomod="$1" path version next escaped code stable
    local body
    body="$(mktemp)"
    while read -r path version; do
        next="$(next_major_path "$path" "$version")"
        if [ -z "$next" ]; then
            continue
        fi
        # The proxy wants upper-case letters escaped as "!" plus lower case.
        escaped="$(printf '%s' "$next" | sed -E 's/([A-Z])/!\L\1/g')"
        # Without -f, curl exits non-zero only when the transfer itself fails.
        # That can happen after a 200 header, and a cut-off list must not pass.
        if ! code="$(curl -sS -o "$body" -w '%{http_code}' --retry 2 --max-time 30 "https://proxy.golang.org/$escaped/@v/list")"; then
            error "Go modules: could not download the version list for \`$next\`."
            continue
        fi
        case "$code" in
            200)
                stable="$(grep -v -- '-' "$body" | sort -V | tail -n 1 || true)"
                if [ -n "$stable" ]; then
                    finding "go-major $next" "**Go module major**: \`$gomod\` requires \`$path\` $version. \`$next\` is out ($stable). The upgrade changes the import path, so Dependabot does not offer it."
                fi
                ;;
            404|410)
                ;;
            *)
                error "Go modules: the module proxy answered HTTP ${code:-none} for \`$next\`."
                ;;
        esac
    done < <(direct_requires "$ROOT/$gomod")
    rm -f "$body"
}

# client_release_changes TAG
# go_mod_build_view: reads a go.mod on stdin and prints, sorted, the
# directives that reach the build: go, toolchain, replace, exclude, godebug,
# and requires without "// indirect". An entry inside a "( ... )" block takes
# the block's directive. Comments and extra spaces are dropped, so a comment
# edit is not a change. tool, module and retract lines are left out.
go_mod_build_view() {
    awk '
        {
            line = $0
            indirect = (line ~ /\/\/[ \t]*indirect([ \t;]|$)/)
            sub(/\/\/.*/, "", line)
            gsub(/[ \t]+/, " ", line)
            sub(/^ /, "", line)
            sub(/ $/, "", line)
        }
        line == "" { next }
        block != "" && line == ")" { block = ""; next }
        block == "" && line ~ /^[a-z]+ ?\($/ { block = line; sub(/ ?\($/, "", block); next }
        {
            if (block != "") {
                dir = block
                rest = line
            } else {
                dir = line
                sub(/ .*/, "", dir)
                rest = (index(line, " ") ? substr(line, index(line, " ") + 1) : "")
            }
            if (dir == "require" && indirect) next
            if (dir ~ /^(go|toolchain|replace|exclude|godebug|require)$/) print dir " " rest
        }
    ' | sort
}

# go/client/go.mod at REV, or nothing when REV has no such file. ls-tree
# prints nothing for a missing path but fails for a bad revision or a read
# error, so only a real absence reads as empty.
client_go_mod_at() {
    local entry
    entry="$(git -C "$ROOT" ls-tree "$1" -- go/client/go.mod)" || return 1
    if [ -n "$entry" ]; then
        git -C "$ROOT" show "$1:go/client/go.mod" || return 1
    fi
}

# client_release_changes TAG
# Prints "sha subject", oldest first, for each commit in TAG..HEAD that
# changes what the client binaries are built from: non-test Go files under
# go/client, .goreleaser.yml, or the build view of go/client/go.mod (above).
# Indirect requires and tool lines do not count: today every go/client
# requirement is an indirect dependency of the govulncheck tool, which
# Dependabot bumps weekly and which is not in the shipped binaries. If a
# direct dependency is added later, a bump of one of its own indirect
# dependencies is missed.
#
# The caller runs this in an "if !", which turns set -e off inside it, so
# every git call checks its own status. A failed git must not read as
# "no changes".
client_release_changes() {
    local tag="$1" code_shas mod_shas sha before after shas="" log
    # In a pathspec, * also matches /, so these cover every package.
    code_shas="$(git -C "$ROOT" log --format=%H "$tag..HEAD" -- \
        'go/client/*.go' ':(exclude)go/client/*_test.go' .goreleaser.yml)" || return 1
    mod_shas="$(git -C "$ROOT" log --format=%H "$tag..HEAD" -- go/client/go.mod)" || return 1
    for sha in $mod_shas; do
        before="$(client_go_mod_at "$sha^" | go_mod_build_view)" || return 1
        after="$(client_go_mod_at "$sha" | go_mod_build_view)" || return 1
        if [ "$before" != "$after" ]; then
            shas+="$sha"$'\n'
        fi
    done
    shas+="$code_shas"
    if [ -z "$(printf '%s' "$shas" | tr -d '[:space:]')" ]; then
        return 0
    fi
    log="$(git -C "$ROOT" log --reverse --format='%H %h %s' "$tag..HEAD")" || return 1
    # Keep the log's order; print "short subject" for each wanted SHA.
    awk 'NR == FNR { if ($1 != "") want[$1] = 1; next }
         ($1 in want) { sub(/^[^ ]+ /, ""); print }' \
        <(printf '%s\n' "$shas") <(printf '%s\n' "$log")
}

# The latest release is the one the tools page (deploy-tools.yml) and the
# clients' self-update hand out, so compare main with that tag, not with the
# newest v* tag in git.
check_client_release() {
    local tag changes count list
    if ! tag="$(gh api "repos/$REPO/releases/latest" --jq .tag_name)" || [ -z "$tag" ]; then
        error "Client tools: could not read the latest release from GitHub."
        return
    fi
    if ! git -C "$ROOT" rev-parse -q --verify "refs/tags/$tag^{commit}" >/dev/null; then
        error "Client tools: the latest release tag \`$tag\` is not in the checkout. The workflow needs the full history (fetch-depth: 0)."
        return
    fi
    if ! changes="$(client_release_changes "$tag")"; then
        error "Client tools: could not list the commits since \`$tag\`."
        return
    fi
    count="$(printf '%s\n' "$changes" | grep -c . || true)"
    if [ "$count" -eq 0 ]; then
        return
    fi
    # "`sha` subject; `sha` subject", at most 10. sed, not head: head exits
    # early, and under pipefail the writer's SIGPIPE would end the script.
    list="$(printf '%s\n' "$changes" | sed -n '1,10p' | sed 's/^\([^ ]*\) /`\1` /' | paste -sd ';' - | sed 's/;/; /g')"
    if [ "$count" -gt 10 ]; then
        list+="; and $((count - 10)) more"
    fi
    finding "client-release" "**Client tools**: $count commit(s) since \`$tag\`, the latest release, change what memory-sync, mail-send and discuss are built from: $list. The tools page and self-update ship only the latest release. Tag a new \`v*\` release."
}

# apply_accepted
# Reads ACCEPTED_FILE, one "ID | YYYY-MM-DD | reason" entry per line (blank
# lines and # comments skipped), and moves each finding whose ID has an entry
# dated today or later to the accepted list. After the date, the finding
# stays a finding and says that its acceptance ran out. An entry that no
# finding used becomes a finding of its own, so the list does not outlive
# the upgrade that ended it. That step is skipped when any check failed: a
# check that did not complete reports nothing for its entries to match. An
# unreadable file, a line that does not parse, a bad date and a repeated ID
# are errors.
apply_accepted() {
    local file="$ROOT/$ACCEPTED_FILE" contents
    # Read the whole file first: a failed read inside the loop below would
    # look like the end of the file, and an empty list must not come from that.
    if [ ! -f "$file" ] || ! contents="$(cat -- "$file")"; then
        error "Accepted list: cannot read \`$ACCEPTED_FILE\`."
        return
    fi
    local -A review_by=() reason_of=() used=()
    local order=() line number=0 id date reason
    while IFS= read -r line || [ -n "$line" ]; do
        number=$((number + 1))
        line="${line%$'\r'}"
        if [[ "$line" =~ ^[[:space:]]*(#.*)?$ ]]; then
            continue
        fi
        # The reason may itself contain "|": only the first two split.
        if ! [[ "$line" =~ ^([^|]*)\|([^|]*)\|(.*)$ ]]; then
            error "Accepted list: line $number of \`$ACCEPTED_FILE\` is not \`ID | YYYY-MM-DD | reason\`."
            continue
        fi
        id="$(trim "${BASH_REMATCH[1]}")"
        date="$(trim "${BASH_REMATCH[2]}")"
        reason="$(trim "${BASH_REMATCH[3]}")"
        if [ -z "$id" ] || [ -z "$reason" ]; then
            error "Accepted list: line $number of \`$ACCEPTED_FILE\` needs an ID and a reason."
            continue
        fi
        if ! [[ "$date" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]] || [ "$(date -u -d "$date" +%F 2>/dev/null)" != "$date" ]; then
            error "Accepted list: line $number of \`$ACCEPTED_FILE\` has \`$date\`, which is not a YYYY-MM-DD date."
            continue
        fi
        if [ -n "${review_by[$id]+x}" ]; then
            error "Accepted list: \`$id\` is listed twice in \`$ACCEPTED_FILE\`."
            continue
        fi
        review_by[$id]="$date"
        reason_of[$id]="$reason"
        order+=("$id")
    done <<< "$contents"

    local i kept=() kept_ids=()
    for i in "${!findings[@]}"; do
        id="${finding_ids[$i]}"
        if [ -z "${review_by[$id]+x}" ]; then
            kept+=("${findings[$i]}")
            kept_ids+=("$id")
            continue
        fi
        used[$id]=1
        if [[ "${review_by[$id]}" < "$TODAY" ]]; then
            kept+=("${findings[$i]} It was accepted until ${review_by[$id]} (${reason_of[$id]}). Look at it again, then raise the date or remove the entry from \`$ACCEPTED_FILE\`.")
            kept_ids+=("$id")
        else
            accepted+=("${findings[$i]} Accepted until ${review_by[$id]}: ${reason_of[$id]}")
        fi
    done
    findings=(${kept[@]+"${kept[@]}"})
    finding_ids=(${kept_ids[@]+"${kept_ids[@]}"})

    if [ "${#errors[@]}" -gt 0 ]; then
        return
    fi
    for id in ${order[@]+"${order[@]}"}; do
        if [ -z "${used[$id]+x}" ]; then
            finding "accepted-unused $id" "**Accepted list**: the entry for \`$id\` matches no finding. Remove it from \`$ACCEPTED_FILE\`."
        fi
    done
}

check_go_toolchain
check_cosign
check_postgres
check_node
check_dependabot_prs
check_go_majors go/server/go.mod
check_go_majors go/client/go.mod
check_client_release
apply_accepted

report="$(mktemp)"
{
    echo "## $ISSUE_TITLE"
    echo
    if [ "${#findings[@]}" -eq 0 ] && [ "${#errors[@]}" -gt 0 ]; then
        echo "No stale pins in the checks that completed."
    elif [ "${#findings[@]}" -eq 0 ] && [ "${#accepted[@]}" -gt 0 ]; then
        echo "Nothing needs a person now. The accepted findings are below."
    elif [ "${#findings[@]}" -eq 0 ]; then
        echo "All pins are current."
    else
        echo "These pins are behind and need a person to update them."
        echo
        printf -- '- %s\n' "${findings[@]}"
    fi
    if [ "${#accepted[@]}" -gt 0 ]; then
        echo
        echo "### Accepted"
        echo
        echo "Known, and accepted until the date given in \`$ACCEPTED_FILE\`."
        echo
        printf -- '- %s\n' "${accepted[@]}"
    fi
    if [ "${#errors[@]}" -gt 0 ]; then
        echo
        echo "### The check could not complete"
        echo
        printf -- '- %s\n' "${errors[@]}"
    fi
    echo
    echo "---"
    run=""
    if [ -n "${GITHUB_RUN_ID:-}" ]; then
        run=" ([run](${GITHUB_SERVER_URL}/${GITHUB_REPOSITORY}/actions/runs/${GITHUB_RUN_ID}))"
    fi
    echo "Checked on $TODAY by \`.github/workflows/stale-pins.yml\`$run. The check is described in LLM-923."
} > "$report"

cat "$report"
REPORT_PRINTED=1
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    cat "$report" >> "$GITHUB_STEP_SUMMARY"
fi

if [ "${#errors[@]}" -gt 0 ]; then
    rm -f "$report"
    exit 1
fi

if [ "$MODE" = "issue" ]; then
    number="$(gh issue list -R "$REPO" --label "$LABEL" --state open --limit 1 --json number --jq '.[0].number // empty')"
    if [ "${#findings[@]}" -gt 0 ]; then
        if [ -n "$number" ]; then
            gh issue edit "$number" -R "$REPO" --body-file "$report"
        else
            gh label create "$LABEL" -R "$REPO" --color FBCA04 \
                --description "Version pins behind the latest release (LLM-923)" --force
            gh issue create -R "$REPO" --title "$ISSUE_TITLE" --label "$LABEL" --body-file "$report"
        fi
    elif [ -n "$number" ]; then
        if [ "${#accepted[@]}" -gt 0 ]; then
            gh issue close "$number" -R "$REPO" --comment "Nothing needs a person as of $TODAY. ${#accepted[@]} finding(s) are accepted in \`$ACCEPTED_FILE\` until their review date."
        else
            gh issue close "$number" -R "$REPO" --comment "All pins are current as of $TODAY."
        fi
    fi
fi

rm -f "$report"
