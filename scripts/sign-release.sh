#!/usr/bin/env bash
#
# sign-release.sh: sign a client release (a v* tag) and publish it.
#
# release.yml builds each v* tag into a DRAFT release and cannot publish it.
# This script, run on Jeff's machine with the release signing key, is how a
# draft becomes public. The clients' self-update installs only a release
# whose checksums.txt.sig verifies with the public key built into them
# (go/client/internal/selfupdate/release-ed25519.pub), so a release nobody
# signed here never reaches a client.
#
# The script works on one release, by its ID, from start to end. Steps, in
# order; any failure stops it before step 7:
#   1. The tag has exactly one draft release and no published one, and the
#      tag's commit is on main.
#   2. checksums.txt lists exactly the draft's other files, each with the
#      SHA-256 that GitHub reports for the stored file.
#   3. Sign the exact bytes of checksums.txt (Ed25519, OpenSSL).
#   4. Verify the signature with the committed public key.
#   5. Upload checksums.txt.sig to the draft, download both files back and
#      check they are the ones signed and verified.
#   6. Check again that the release is the same draft, with the same files
#      and digests, and that the tag still names the same commit.
#   7. Publish the release as latest. A tag with a pre-release suffix
#      (v1.7.0-rc1) is published as a pre-release, never as latest.
#
# Usage:
#   RELEASE_SIGNING_KEY="C:/path/to/release-ed25519.key" scripts/sign-release.sh [-R owner/repo] vX.Y.Z
#
# RELEASE_SIGNING_KEY is the path of the PKCS#8 PEM private key. The script
# only passes the path to openssl; it never prints or copies the key.
# -R picks another repository, for a test against a scratch repository. The
# default is jeffdafoe/llm-memory-api.
#
# Needs bash, gh (logged in, with write access to the repository),
# sha256sum and OpenSSL 3.0 or later. Runs in Git Bash on Windows and on
# Linux.

set -euo pipefail

repo=jeffdafoe/llm-memory-api

die() {
    echo "sign-release: $*" >&2
    echo "sign-release: stopped; the release is not published." >&2
    exit 1
}

usage() {
    echo "usage: RELEASE_SIGNING_KEY=\"<private key file>\" $0 [-R owner/repo] vX.Y.Z" >&2
    exit 2
}

while getopts "R:" option; do
    case $option in
        R) repo=$OPTARG ;;
        *) usage ;;
    esac
done
shift $((OPTIND - 1))
[ $# -eq 1 ] || usage
tag=$1

# A client release tag: vX.Y.Z, with an optional pre-release suffix. The
# self-update rejects anything else. The pattern also makes the tag safe to
# place inside the jq filters below.
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || die "$tag is not a client release tag (vX.Y.Z or vX.Y.Z-suffix)"

key=${RELEASE_SIGNING_KEY:-}
[ -n "$key" ] || die "RELEASE_SIGNING_KEY is not set; set it to the path of the release signing key"
[ -f "$key" ] || die "RELEASE_SIGNING_KEY names no file: $key"

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
public_key=$script_dir/../go/client/internal/selfupdate/release-ed25519.pub
[ -f "$public_key" ] || die "no public key at $public_key"

for tool in gh openssl sha256sum; do
    command -v "$tool" >/dev/null || die "$tool is not installed"
done

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

echo "Release $tag in $repo"

# --- Helpers ---

# tag_commit prints the commit the tag names. The full ref name matters: a
# bare "v1.2.3" would also match a branch of that name.
tag_commit() {
    gh api "repos/$repo/commits/refs/tags/$tag" --jq .sha
}

# release_state prints the release's draft flag and tag, then one line per
# file other than checksums.txt.sig: "<asset id> <sha256 hex> <name>",
# sorted. Two equal outputs mean the same draft with the same stored files.
release_state() {
    gh api "repos/$repo/releases/$release_id" --jq '
        "draft=\(.draft) tag=\(.tag_name)",
        ([.assets[] | select(.name != "checksums.txt.sig")
            | "\(.id) \(.digest | ltrimstr("sha256:")) \(.name)"] | sort | .[])'
}

# download_asset writes the stored bytes of asset ID $1 to file $2.
download_asset() {
    gh api -H "Accept: application/octet-stream" "repos/$repo/releases/assets/$1" >"$2"
}

# --- 1. One draft, for a commit on main ---

# The releases list (unlike the by-tag lookup) includes drafts. --paginate
# runs the --jq filter on each page, so each match is its own line.
matches=$(gh api --paginate "repos/$repo/releases?per_page=100" \
    --jq '.[] | select(.tag_name == "'"$tag"'") | "\(.id) \(.draft)"') || die "could not list the releases of $repo"
if grep -q -x -e '[0-9]* false' <<<"$matches"; then
    die "$tag is already published; a published release cannot be signed or changed"
fi
# GitHub's list can lag a just-created draft by a few seconds.
[ -n "$matches" ] || die "$repo has no draft release for $tag (if release.yml has just finished, try again in a minute)"
[ "$(wc -l <<<"$matches")" -eq 1 ] || die "$repo has more than one draft for $tag; delete the extra drafts first"
release_id=${matches%% *}
echo "  draft release $release_id"

# A draft can name a tag that does not exist yet (publishing would create
# it), so the tag is looked up on its own; a missing tag stops here.
commit=$(tag_commit) || die "tag $tag does not exist in $repo"
# compare/A...B: "ahead" or "identical" means B (main) contains A.
on_main=$(gh api "repos/$repo/compare/$commit...refs/heads/main" --jq .status) || die "could not compare $commit with main"
case $on_main in
    ahead | identical) echo "  $tag is $commit, on main" ;;
    *) die "$tag is $commit, which is not on main (GitHub's compare status: $on_main)" ;;
esac

# --- 2. checksums.txt describes the draft's files exactly ---

state=$(release_state) || die "could not read release $release_id"
[ "$(head -n 1 <<<"$state")" = "draft=true tag=$tag" ] || die "release $release_id is no longer a draft for $tag"
checksums_line=$(grep ' checksums\.txt$' <<<"$state") || die "the draft has no checksums.txt"
read -r checksums_id checksums_digest _ <<<"$checksums_line"

checksums=$work/checksums.txt
download_asset "$checksums_id" "$checksums" || die "could not download checksums.txt from the draft"
[ -s "$checksums" ] || die "checksums.txt in the draft is empty"
[ "$(sha256sum <"$checksums" | cut -d' ' -f1)" = "$checksums_digest" ] || die "the downloaded checksums.txt does not match its stored digest"

# GitHub's digests for every stored file except checksums.txt, as
# "<sha256 hex> <name>". sed with '1d' drops the draft/tag line.
stored=$(sed '1d' <<<"$state" | awk '$3 != "checksums.txt" { print $2, $3 }' | sort)
# checksums.txt lines are "<sha256 hex>  <name>"; a "*" before the name
# marks binary mode, and the hex may be upper case.
listed=$(awk '{ name = $2; sub(/^\*/, "", name); print tolower($1), name }' "$checksums" | sort)
[ -n "$listed" ] || die "checksums.txt lists no files"
if [ "$stored" != "$listed" ]; then
    echo "  files in the draft, with GitHub's digests:" >&2
    sed 's/^/    /' <<<"$stored" >&2
    echo "  files in checksums.txt:" >&2
    sed 's/^/    /' <<<"$listed" >&2
    die "checksums.txt does not list exactly the draft's files and digests"
fi
echo "  checksums.txt lists the draft's $(wc -l <<<"$listed") files with their stored digests"

# --- 3. Sign ---

signature=$work/checksums.txt.sig
# -rawin: pure Ed25519 over the file's bytes, which is what the clients'
# ed25519.Verify checks.
openssl pkeyutl -sign -inkey "$key" -rawin -in "$checksums" -out "$signature" || die "signing failed"
size=$(wc -c <"$signature" | tr -d ' ')
[ "$size" -eq 64 ] || die "the signature is $size bytes; an Ed25519 signature is 64"

# --- 4. Verify with the key the clients have ---

openssl pkeyutl -verify -pubin -inkey "$public_key" -rawin -in "$checksums" -sigfile "$signature" >/dev/null \
    || die "the signature does not verify with $public_key: RELEASE_SIGNING_KEY is not the release signing key"
echo "  signed checksums.txt; the signature verifies with release-ed25519.pub"

# --- 5. Upload, and check what the draft now holds ---

# A checksums.txt.sig from an earlier, interrupted run is replaced.
old_signatures=$(gh api "repos/$repo/releases/$release_id" --jq '.assets[] | select(.name == "checksums.txt.sig") | .id') \
    || die "could not read release $release_id"
for old_id in $old_signatures; do
    gh api -X DELETE "repos/$repo/releases/assets/$old_id" >/dev/null || die "could not delete the old checksums.txt.sig"
done
signature_id=$(gh api -X POST "https://uploads.github.com/repos/$repo/releases/$release_id/assets?name=checksums.txt.sig" \
    -H "Content-Type: application/octet-stream" --input "$signature" --jq .id) || die "upload of checksums.txt.sig failed"

download_asset "$checksums_id" "$work/checksums.check" || die "could not download checksums.txt back from the draft"
download_asset "$signature_id" "$work/signature.check" || die "could not download checksums.txt.sig back from the draft"
cmp -s "$checksums" "$work/checksums.check" || die "checksums.txt in the draft changed while it was signed"
cmp -s "$signature" "$work/signature.check" || die "checksums.txt.sig in the draft is not the one uploaded"
openssl pkeyutl -verify -pubin -inkey "$public_key" -rawin -in "$work/checksums.check" -sigfile "$work/signature.check" >/dev/null \
    || die "the files in the draft do not verify"
echo "  uploaded checksums.txt.sig; the draft's files verify"

# --- 6. Same draft, same files, same commit ---

# This narrows the window between the checks and the publish; it cannot
# close it. A file swapped after this point no longer matches the signed
# checksums.txt, so the clients refuse it.
[ "$(release_state)" = "$state" ] || die "release $release_id changed while it was signed (draft flag, tag, or files)"
signature_now=$(gh api "repos/$repo/releases/$release_id" --jq '[.assets[] | select(.name == "checksums.txt.sig") | "\(.id) \(.digest | ltrimstr("sha256:"))"] | join(",")') \
    || die "could not read release $release_id"
[ "$signature_now" = "$signature_id $(sha256sum <"$signature" | cut -d' ' -f1)" ] || die "checksums.txt.sig in the draft changed after the upload"
[ "$(tag_commit)" = "$commit" ] || die "tag $tag moved while the release was signed"

# --- 7. Publish ---

# Both flags are set here rather than trusting the draft's: a draft whose
# pre-release flag is off would otherwise become latest.
case $tag in
    *-*) prerelease=true make_latest=false ;;
    *) prerelease=false make_latest=true ;;
esac
if ! gh api -X PATCH "repos/$repo/releases/$release_id" -F draft=false -F prerelease=$prerelease -f make_latest=$make_latest >/dev/null; then
    echo "sign-release: the publish request for release $release_id failed." >&2
    echo "sign-release: GitHub may have applied it anyway; check the release before running this again." >&2
    exit 1
fi

published=$(gh api "repos/$repo/releases/$release_id" --jq '"draft=\(.draft) tag=\(.tag_name) prerelease=\(.prerelease)"') || published=unknown
if [ "$published" != "draft=false tag=$tag prerelease=$prerelease" ]; then
    echo "sign-release: GitHub accepted the publish, but release $release_id reads as: $published; check it on GitHub" >&2
    exit 1
fi
echo "Published $tag (release $release_id)."
