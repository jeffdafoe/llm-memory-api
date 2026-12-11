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
# Steps, in order; any failure stops the script before step 6:
#   1. The tag names a draft release, and the tag's commit is on main.
#   2. checksums.txt from the draft lists exactly the draft's other files.
#   3. Sign the exact bytes of checksums.txt (Ed25519, OpenSSL).
#   4. Verify the signature with the committed public key.
#   5. Upload checksums.txt.sig, download both files back from the draft and
#      check they are the ones signed and verified.
#   6. Publish the release as latest. A tag with a pre-release suffix
#      (v1.7.0-rc1) is published as a pre-release, never as latest.
#
# Usage:
#   RELEASE_SIGNING_KEY=<private key file> scripts/sign-release.sh [-R owner/repo] <tag>
#
# RELEASE_SIGNING_KEY is the path of the PKCS#8 PEM private key. The script
# only passes the path to openssl; it never prints or copies the key.
# -R picks another repository, for a test against a scratch repository. The
# default is jeffdafoe/llm-memory-api.
#
# Needs bash, gh (logged in, with write access to the repository) and
# OpenSSL 3.0 or later. Runs in Git Bash on Windows and on Linux.

set -euo pipefail

repo=jeffdafoe/llm-memory-api

die() {
    echo "sign-release: $*" >&2
    echo "sign-release: stopped; the release is not published." >&2
    exit 1
}

usage() {
    echo "usage: RELEASE_SIGNING_KEY=<private key file> $0 [-R owner/repo] <tag>" >&2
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
# self-update rejects anything else.
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || die "$tag is not a client release tag (vX.Y.Z or vX.Y.Z-suffix)"

key=${RELEASE_SIGNING_KEY:-}
[ -n "$key" ] || die "RELEASE_SIGNING_KEY is not set; set it to the path of the release signing key"
[ -f "$key" ] || die "RELEASE_SIGNING_KEY names no file: $key"

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
public_key=$script_dir/../go/client/internal/selfupdate/release-ed25519.pub
[ -f "$public_key" ] || die "no public key at $public_key"

command -v gh >/dev/null || die "gh is not installed"
command -v openssl >/dev/null || die "openssl is not installed"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

echo "Release $tag in $repo"

# --- 1. A draft, for a commit on main ---

is_draft=$(gh release view "$tag" -R "$repo" --json isDraft --jq .isDraft) || die "$repo has no release $tag"
[ "$is_draft" = true ] || die "$tag is already published; a published release cannot be signed or changed"

# A draft can name a tag that does not exist yet (publishing would create
# it), so the tag is looked up on its own; a missing tag stops here. The
# full ref names matter: a bare "v1.2.3" or "main" would also match a
# branch or tag of that name.
commit=$(gh api "repos/$repo/commits/refs/tags/$tag" --jq .sha) || die "tag $tag does not exist in $repo"
# compare/A...B: "ahead" or "identical" means B (main) contains A.
on_main=$(gh api "repos/$repo/compare/$commit...refs/heads/main" --jq .status) || die "could not compare $commit with main"
case $on_main in
    ahead | identical) echo "  $tag is $commit, on main" ;;
    *) die "$tag is $commit, which is not on main (GitHub's compare status: $on_main)" ;;
esac

# --- 2. checksums.txt covers the draft's files exactly ---

gh release download "$tag" -R "$repo" --pattern checksums.txt --dir "$work" || die "could not download checksums.txt from the draft"
checksums=$work/checksums.txt
[ -s "$checksums" ] || die "checksums.txt in the draft is empty"

# The `|| true` keeps grep's "nothing left" exit status from ending the
# script under `set -o pipefail`.
draft_files=$(gh release view "$tag" -R "$repo" --json assets --jq '.assets[].name' | { grep -v -x -e checksums.txt -e checksums.txt.sig || true; } | sort)
# Each line is "<sha256>  <file name>"; a "*" before the name marks binary mode.
listed_files=$(awk '{ name = $2; sub(/^\*/, "", name); print name }' "$checksums" | sort)
if [ "$draft_files" != "$listed_files" ]; then
    echo "  files in the draft:" >&2
    echo "$draft_files" | sed 's/^/    /' >&2
    echo "  files in checksums.txt:" >&2
    echo "$listed_files" | sed 's/^/    /' >&2
    die "checksums.txt does not list exactly the draft's files"
fi
echo "  checksums.txt lists the draft's $(echo "$listed_files" | wc -l | tr -d ' ') files"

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

# --clobber replaces a checksums.txt.sig from an earlier, interrupted run.
gh release upload "$tag" -R "$repo" --clobber "$signature" || die "upload of checksums.txt.sig failed"

mkdir "$work/check"
gh release download "$tag" -R "$repo" --pattern checksums.txt --pattern checksums.txt.sig --dir "$work/check" \
    || die "could not download the signed files back from the draft"
cmp -s "$checksums" "$work/check/checksums.txt" || die "checksums.txt in the draft changed while it was signed"
cmp -s "$signature" "$work/check/checksums.txt.sig" || die "checksums.txt.sig in the draft is not the one uploaded"
openssl pkeyutl -verify -pubin -inkey "$public_key" -rawin -in "$work/check/checksums.txt" -sigfile "$work/check/checksums.txt.sig" >/dev/null \
    || die "the files in the draft do not verify"
echo "  uploaded checksums.txt.sig; the draft's files verify"

# --- 6. Publish ---

# Both flags are set here rather than trusting the draft's: a draft whose
# pre-release flag is off would otherwise become latest.
case $tag in
    *-*) gh release edit "$tag" -R "$repo" --draft=false --prerelease --latest=false >/dev/null || die "publishing failed" ;;
    *) gh release edit "$tag" -R "$repo" --draft=false --prerelease=false --latest >/dev/null || die "publishing failed" ;;
esac

is_draft=$(gh release view "$tag" -R "$repo" --json isDraft --jq .isDraft) || true
if [ "$is_draft" != false ]; then
    echo "sign-release: gh reported success, but $tag does not read as published; check it on GitHub" >&2
    exit 1
fi
echo "Published $tag."
