#!/bin/bash
# Checks the server that .github/workflows/clean-install.yml installed. Runs on
# the runner, so it reaches the server from outside, through its firewall and
# nginx. SITE and ADMIN_PASSWORD come from the workflow.
set -euo pipefail

fail() {
    echo "check: $1" >&2
    exit 1
}
address() {
    docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$1"
}

# The certificate must come from Pebble, whose root is new at every start.
root=$(mktemp)
trap 'rm -f "$root"' EXIT
curl -sSfk "https://$(address pebble):15000/roots/0" -o "$root"
server=$(address server)
site() {
    local path=$1
    shift
    curl -sSf --cacert "$root" --resolve "$SITE:443:$server" "$@" "https://$SITE$path"
}

# The server needs a moment after a restart. nginx answers 502 until then.
health=$(site /health --retry 30 --retry-delay 1 --retry-all-errors)
[ "$(jq -r .status <<< "$health")" = ok ] || fail "/health answers: $health"
echo "/health answers ok"

# The password goes through stdin, never on a command line.
token=$(jq -n '{username: "ci-admin", password: env.ADMIN_PASSWORD}' \
    | site /v1/admin/login -H 'Content-Type: application/json' -d @- \
    | jq -r '.session_token // empty')
[ -n "$token" ] || fail "the admin cannot log in"
templates=$(site /v1/admin/templates/list -H "Authorization: Bearer $token" \
    -H 'Content-Type: application/json' -d '{}' | jq '.templates | length')
[ "$templates" -gt 0 ] || fail "the admin reads no templates"
echo "the admin logged in and read $templates templates"

page=$(site /admin/)
[[ "$page" == *"<script"* ]] || fail "/admin/ is not the admin UI"

# After the requests, and with the restarts, so a server that crashes and
# comes back does not pass.
docker exec server systemctl is-active memory-api-go.service
restarts=$(docker exec server systemctl show memory-api-go.service -p NRestarts --value)
[ "$restarts" = 0 ] || fail "memory-api-go restarted $restarts times"

# The weekly staleness check, run as cron runs it. sudo has a wider PATH than
# cron, so a run by hand does not show a program that cron cannot find
# (LLM-1603: needrestart is in /usr/sbin). The report is mailed on the server.
job=$(docker exec server crontab -l \
    | sed -n '/^#Ansible: memory-api staleness check$/{n;s/^\([^ ]* \)\{5\}//p}')
[ -n "$job" ] || fail "root's crontab has no staleness check"
docker exec server env -i HOME=/root LOGNAME=root SHELL=/bin/sh PATH=/usr/bin:/bin sh -c "$job" \
    || fail "the staleness check stopped: $(docker exec server tail -n 5 /var/log/llm-memory-api/staleness-check.log)"
report=$(docker exec server sudo -u postgres psql -tA memory_api \
    -c "SELECT body FROM mail WHERE subject LIKE 'Staleness check (%' ORDER BY sent_at DESC LIMIT 1")
if grep -F '`needrestart -b` failed' <<< "$report"; then
    fail "the staleness check cannot run needrestart from cron"
fi
echo "the staleness check ran needrestart from cron"

# The server runs the files under test, not those of main.
[ "$(docker exec server git -C /opt/llm-memory-api rev-parse 'HEAD^{tree}')" = "$(git rev-parse 'HEAD^{tree}')" ] \
    || fail "the server does not have the files under test"
docker exec server git -C /opt/llm-memory-api diff --quiet HEAD \
    || fail "files in the server's checkout were changed"
