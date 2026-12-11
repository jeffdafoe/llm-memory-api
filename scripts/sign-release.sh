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
# The signature must not vouch for whatever CI produced: a compromised
# workflow or CI dependency could build altered binaries and a checksums.txt
# that matches them. So this script builds every binary itself, from the
# tagged commit, and signs only if CI's binaries are byte-identical to its
# own. Go builds are reproducible: with -trimpath (.goreleaser.yml), the same
# commit, toolchain and flags give the same bytes on Windows and Linux. A
# malicious dependency already pinned in go/client/go.sum is in both builds,
# so this check does not catch it; the Dependabot cooldown and the review of
# dependency updates cover that.
#
# The script works on one release, by its ID, from start to end. Steps, in
# order; any failure stops it before step 8:
#   1. The tag has exactly one draft release and no published one, and the
#      tag names the commit the maintainer approved for this release (the
#      second argument), which is on main. The approved commit comes from
#      the maintainer, not from GitHub: a tag moved to another commit on
#      main, with a matching draft built from it, is refused.
#   2. checksums.txt lists exactly the draft's other files, each with the
#      SHA-256 that GitHub reports for the stored file.
#   3. The draft has exactly the archives goreleaser's matrix makes (every
#      tool for every OS and architecture), each archive holds only what
#      goreleaser puts in it (scripts/release-archive), and each binary is
#      byte-identical to a local build of the commit (a clean, temporary
#      git worktree; the toolchain from go/client/go.mod).
#   4. Sign the exact bytes of checksums.txt (Ed25519, OpenSSL).
#   5. Verify the signature with the committed public key.
#   6. Upload checksums.txt.sig to the draft, download both files back and
#      check they are the ones signed and verified.
#   7. Check again that the release is the same draft, with the same files
#      and digests, and that the tag still names the same commit.
#   8. Publish the release as latest. A tag with a pre-release suffix
#      (v1.7.0-rc1) is published as a pre-release, never as latest.
#
# Usage:
#   RELEASE_SIGNING_KEY="C:/path/to/release-ed25519.key" scripts/sign-release.sh [-R owner/repo] vX.Y.Z <commit>
#
# <commit> is the full 40-character ID of the commit approved for release.
# RELEASE_SIGNING_KEY is the path of the PKCS#8 PEM private key. The script
# only passes the path to openssl; it never prints or copies the key.
# -R picks another repository, for a test against a scratch repository. The
# default is jeffdafoe/llm-memory-api.
#
# Run it from a checkout of this repository (it adds a temporary worktree
# there). Needs bash, git, go, gh (logged in, with write access to the
# repository), sha256sum and OpenSSL 3.0 or later. Go downloads the
# toolchain that go.mod names and the modules (checked against go.sum).
# Runs in Git Bash on Windows and on Linux. The rebuild takes a minute or
# two.

set -euo pipefail

repo=jeffdafoe/llm-memory-api

die() {
    echo "sign-release: $*" >&2
    echo "sign-release: stopped; the release is not published." >&2
    exit 1
}

usage() {
    echo "usage: RELEASE_SIGNING_KEY=\"<private key file>\" $0 [-R owner/repo] vX.Y.Z <approved commit>" >&2
    exit 2
}

while getopts "R:" option; do
    case $option in
        R) repo=$OPTARG ;;
        *) usage ;;
    esac
done
shift $((OPTIND - 1))
[ $# -eq 2 ] || usage
tag=$1
approved_commit=$2

# A client release tag: vX.Y.Z, with an optional pre-release suffix. The
# self-update rejects anything else. The pattern also makes the tag safe to
# place inside the jq filters below.
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || die "$tag is not a client release tag (vX.Y.Z or vX.Y.Z-suffix)"
[[ $approved_commit =~ ^[0-9a-f]{40}$ ]] || die "$approved_commit is not a full 40-character commit ID"

key=${RELEASE_SIGNING_KEY:-}
[ -n "$key" ] || die "RELEASE_SIGNING_KEY is not set; set it to the path of the release signing key"
[ -f "$key" ] || die "RELEASE_SIGNING_KEY names no file: $key"

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
public_key=$script_dir/../go/client/internal/selfupdate/release-ed25519.pub
[ -f "$public_key" ] || die "no public key at $public_key"

for tool in git go gh openssl sha256sum; do
    command -v "$tool" >/dev/null || die "$tool is not installed"
done
repo_root=$(git -C "$script_dir" rev-parse --show-toplevel) || die "$script_dir is not in a git checkout"

work=$(mktemp -d)
src=
# The temporary worktree is removed through git, so the checkout does not
# keep a record of it; then the rest of the temporary directory goes.
cleanup() {
    if [ -n "$src" ] && [ -d "$src" ]; then
        git -C "$repo_root" worktree remove --force "$src" >/dev/null 2>&1 || true
    fi
    rm -rf "$work"
}
trap cleanup EXIT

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
[ "$commit" = "$approved_commit" ] || die "$tag names $commit, not the approved commit $approved_commit"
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

# --- 3. CI's binaries are byte-identical to a local build ---

version=${tag#v}
# The tagged commit is fetched by its ID from the repository the draft is
# in, then checked out in a temporary worktree: a clean tree, so the
# version control facts go build records (vcs.revision, vcs.modified) are
# CI's.
git -C "$repo_root" fetch --quiet --no-tags "https://github.com/$repo.git" "$commit" </dev/null || die "could not fetch $commit from $repo"
src=$work/src
git -C "$repo_root" worktree add --quiet --detach "$src" "$commit" </dev/null || die "could not check out $commit"
[ "$(git -C "$src" rev-parse HEAD)" = "$commit" ] || die "the worktree is not at $commit"
[ -z "$(git -C "$src" status --porcelain)" ] || die "the worktree of $commit is not clean"

toolchain=$(awk '$1 == "toolchain" { print $2 }' "$src/go/client/go.mod")
[[ $toolchain =~ ^go[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "go/client/go.mod at $commit has no toolchain line (go1.X.Y)"

# Every go command below ignores the caller's persisted settings (GOENV,
# from `go env -w`) and any go.work file, which could change a build.
export GOENV=off GOWORK=off

# release-archive checks an archive's members and takes the binary out the
# way the self-update does. It is built from this checkout, not the tag,
# with exactly the toolchain its own go.mod names (LLM-1305): a toolchain
# line alone is only a minimum, and GOTOOLCHAIN=local would build it with
# whatever Go is installed.
checker_toolchain=$(awk '$1 == "toolchain" { print $2 }' "$script_dir/release-archive/go.mod")
[[ $checker_toolchain =~ ^go[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "scripts/release-archive/go.mod has no toolchain line (go1.X.Y)"
mkdir "$work/archives" "$work/ci" "$work/local"
(cd "$script_dir/release-archive" && env -u GOFLAGS GOTOOLCHAIN="$checker_toolchain" go build -o "$work/release-archive.exe" . </dev/null) || die "could not build scripts/release-archive with $checker_toolchain"

# The archives goreleaser makes (.goreleaser.yml: builds goos x goarch,
# archives name_template), .zip for Windows and .tar.gz otherwise. The
# draft must have every one and nothing else, so no client is left
# without an update and no unchecked file is signed.
expected_archives=$(
    for tool in memory-sync discuss mail-send; do
        for goos in linux windows darwin; do
            for goarch in amd64 arm64; do
                extension=tar.gz
                [ "$goos" = windows ] && extension=zip
                echo "${tool}_${version}_${goos}_${goarch}.${extension}"
            done
        done
    done | sort
)
draft_archives=$(sed '1d' <<<"$state" | awk '$3 != "checksums.txt" { print $3 }' | sort)
if [ "$draft_archives" != "$expected_archives" ]; then
    echo "  archives the release must have, missing from the draft:" >&2
    comm -23 <(echo "$expected_archives") <(echo "$draft_archives") | sed 's/^/    /' >&2
    echo "  files in the draft that are not release archives:" >&2
    comm -13 <(echo "$expected_archives") <(echo "$draft_archives") | sed 's/^/    /' >&2
    die "the draft does not have exactly goreleaser's $(wc -l <<<"$expected_archives") archives"
fi

archive_pattern="^(memory-sync|discuss|mail-send)_${version//./\\.}_(linux|darwin|windows)_(amd64|arm64)\\.(tar\\.gz|zip)$"
mismatched=()
compared=0
echo "  rebuilding $commit with $toolchain to compare with CI's binaries"
# The list is read on file descriptor 3, so a command in the loop that
# reads standard input cannot consume it.
while read -r -u 3 asset_id digest name; do
    [ "$name" = checksums.txt ] && continue
    # The names were checked against the expected set above.
    [[ $name =~ $archive_pattern ]] || die "the draft has a file that is not a client tool archive: $name"
    tool=${BASH_REMATCH[1]} goos=${BASH_REMATCH[2]} goarch=${BASH_REMATCH[3]}

    archive=$work/archives/$name
    download_asset "$asset_id" "$archive" </dev/null || die "could not download $name"
    [ "$(sha256sum <"$archive" | cut -d' ' -f1)" = "$digest" ] || die "the downloaded $name does not match its stored digest"
    ci_binary=$work/ci/${tool}_${goos}_${goarch}
    "$work/release-archive.exe" "$archive" "$tool" "$src" "$ci_binary" </dev/null || die "$name is not an archive goreleaser makes"

    # go version prints "<file>: go1.X.Y" for a Go binary. The version is
    # the last field, since the file's path may contain spaces.
    ci_toolchain=$(go version "$ci_binary" </dev/null | awk '{ print $NF }') || die "could not read the Go version of $tool in $name"
    [ "$ci_toolchain" = "$toolchain" ] || die "$name was built with $ci_toolchain, not $toolchain from go.mod"

    # These settings repeat .goreleaser.yml's build (flags, ldflags, env).
    # GOFLAGS and GOEXPERIMENT from the caller's environment would change
    # the build, so they are removed (GOENV and GOWORK are off above);
    # GOAMD64 and GOARM64 are goreleaser's defaults, and GOTOOLCHAIN names
    # the exact toolchain.
    local_binary=$work/local/${tool}_${goos}_${goarch}
    (cd "$src/go/client" && env -u GOFLAGS -u GOEXPERIMENT CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
        GOAMD64=v1 GOARM64=v8.0 GOTOOLCHAIN="$toolchain" \
        go build -trimpath -ldflags "-s -w -X github.com/jeffdafoe/llm-memory-api/go/client/internal/selfupdate.Version=$version" \
        -o "$local_binary" "./cmd/$tool/" </dev/null) || die "the local build of $tool for $goos/$goarch failed"

    if cmp -s "$ci_binary" "$local_binary"; then
        echo "    $tool $goos/$goarch: identical"
    else
        echo "    $tool $goos/$goarch: DIFFERENT" >&2
        mismatched+=("$name")
    fi
    compared=$((compared + 1))
done 3< <(sed '1d' <<<"$state")
[ "$compared" -gt 0 ] || die "the draft has no archives"
[ ${#mismatched[@]} -eq 0 ] || die "CI's binary differs from the local build in: ${mismatched[*]}"
echo "  all $compared binaries are byte-identical to the local build"

# --- 4. Sign ---

signature=$work/checksums.txt.sig
# -rawin: pure Ed25519 over the file's bytes, which is what the clients'
# ed25519.Verify checks.
openssl pkeyutl -sign -inkey "$key" -rawin -in "$checksums" -out "$signature" || die "signing failed"
size=$(wc -c <"$signature" | tr -d ' ')
[ "$size" -eq 64 ] || die "the signature is $size bytes; an Ed25519 signature is 64"

# --- 5. Verify with the key the clients have ---

openssl pkeyutl -verify -pubin -inkey "$public_key" -rawin -in "$checksums" -sigfile "$signature" >/dev/null \
    || die "the signature does not verify with $public_key: RELEASE_SIGNING_KEY is not the release signing key"
echo "  signed checksums.txt; the signature verifies with release-ed25519.pub"

# --- 6. Upload, and check what the draft now holds ---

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

# --- 7. Same draft, same files, same commit ---

# This narrows the window between the checks and the publish; it cannot
# close it. A file swapped after this point no longer matches the signed
# checksums.txt, so the clients refuse it.
[ "$(release_state)" = "$state" ] || die "release $release_id changed while it was signed (draft flag, tag, or files)"
signature_now=$(gh api "repos/$repo/releases/$release_id" --jq '[.assets[] | select(.name == "checksums.txt.sig") | "\(.id) \(.digest | ltrimstr("sha256:"))"] | join(",")') \
    || die "could not read release $release_id"
[ "$signature_now" = "$signature_id $(sha256sum <"$signature" | cut -d' ' -f1)" ] || die "checksums.txt.sig in the draft changed after the upload"
[ "$(tag_commit)" = "$commit" ] || die "tag $tag moved while the release was signed"

# --- 8. Publish ---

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
