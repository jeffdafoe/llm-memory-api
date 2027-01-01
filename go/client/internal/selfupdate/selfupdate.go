// Package selfupdate checks GitHub Releases for a newer version of the
// binary and replaces itself in-place when one is found.
//
// On Windows a running exe cannot be overwritten, so the update renames
// the current binary to a .old temp file (allowed while running), writes
// the new binary to the original path, and cleans up the .old file on
// the next run.
//
// Before anything is downloaded or replaced, the release's checksums.txt
// (written by GoReleaser, see .goreleaser.yml) must carry two valid
// signatures: checksums.txt.sig (Ed25519) and checksums.txt.mldsa.sig
// (ML-DSA-87, which a quantum computer cannot forge either). Both are
// required, so breaking one of the two algorithms is not enough. Each is
// made with one of that algorithm's release keys: the signing key, or the
// backup key that takes over when the signing key is lost or stolen. The
// keys are kept off GitHub (scripts/sign-release.sh signs each release on
// Jeff's machine); their public halves are built into the binary
// (releaseKeys, mldsaReleaseKeys). So a stolen GitHub token or a compromised
// workflow can publish a release, but not one that the tools install. Then
// the downloaded archive's SHA-256 must match its entry in the signed
// checksums.txt. A release with a signature missing or not valid, no
// checksums.txt, no entry for the archive, or a different digest is not
// applied: the error is printed and the current binary keeps running.
//
// Versions before the ML-DSA signature read only checksums.txt.sig, so each
// release keeps it and they can still update (LLM-1706).
//
// Only a newer version is installed. When "latest" points to an older
// release than the running one, nothing is downloaded.
package selfupdate

import (
    "archive/tar"
    "archive/zip"
    "bytes"
    "compress/gzip"
    "crypto/ed25519"
    "crypto/mldsa"
    "crypto/sha256"
    "crypto/x509"
    "embed"
    "encoding/hex"
    "encoding/json"
    "encoding/pem"
    "errors"
    "fmt"
    "io"
    "net/http"
    "os"
    "path/filepath"
    "runtime"
    "strings"
    "time"

    "golang.org/x/mod/semver"
)

// Version is set at build time via ldflags:
//
//	-ldflags "-X github.com/jeffdafoe/llm-memory-api/go/client/internal/selfupdate.Version=0.1.1"
//
// When unset (development builds), update checking is skipped.
var Version = "dev"

const (
    owner = "jeffdafoe"
    repo  = "llm-memory-api"

    // checksumsAssetName is GoReleaser's checksum.name_template. Each line
    // is "<sha256 hex>  <archive file name>".
    checksumsAssetName = "checksums.txt"

    // maxChecksumsSize caps how much of checksums.txt is read. The real
    // file is about 2 KB (one line per archive).
    maxChecksumsSize = 1 << 20

    // signatureAssetName is the Ed25519 signature over the exact bytes of
    // checksums.txt: 64 raw bytes, uploaded by scripts/sign-release.sh.
    signatureAssetName = checksumsAssetName + ".sig"

    // maxSignatureSize caps how much of checksums.txt.sig is read. A valid
    // signature is exactly ed25519.SignatureSize (64) bytes; the cap is
    // larger so a wrong-size file is reported with its size.
    maxSignatureSize = 1024

    // mldsaSignatureAssetName is the ML-DSA-87 signature over the same bytes
    // of checksums.txt: 4627 raw bytes, with an empty context string, which is
    // what `openssl pkeyutl -sign -rawin` makes.
    mldsaSignatureAssetName = checksumsAssetName + ".mldsa.sig"

    // maxMLDSASignatureSize caps how much of it is read, as above.
    maxMLDSASignatureSize = 8 * 1024
)

// releaseKeyFiles holds the public halves of the release keys, each a PEM
// "PUBLIC KEY" block in a file next to this one. //go:embed copies every
// file that matches a pattern into the binary at build time.
//
//   - release-ed25519.pub and release-mldsa87.pub are the signing keys.
//   - release-ed25519-backup.pub and release-mldsa87-backup.pub are the backup
//     keys. Their private halves are kept apart from the signing keys and sign
//     only when a signing key is lost or stolen (README, "Change or replace a
//     release key").
//
// scripts/sign-release.sh uses the same patterns, so the updater and the
// script cannot disagree about which keys are trusted. A stray file with
// such a name would be trusted too; TestReleaseKeysAreTheRealOnes names the
// files that may be here.
//
//go:embed release-ed25519*.pub release-mldsa87*.pub
var releaseKeyFiles embed.FS

// releaseKey is one entry of the trust set: a public key file and its bytes.
type releaseKey struct {
    file string
    pem  []byte
}

// releaseKeys and mldsaReleaseKeys are the trust sets, one for each
// algorithm: a release needs a signature by any one key of each. They are
// fixed when the binary is built; no flag, environment variable or file on
// disk adds a key. The tests replace these lists with keys they make
// themselves; production code never changes them.
var (
    releaseKeys      = readReleaseKeys("release-ed25519")
    mldsaReleaseKeys = readReleaseKeys("release-mldsa87")
)

// readReleaseKeys lists the embedded key files whose names start with
// prefix. Reading an embedded file cannot fail in practice; if it did, the
// key would be missing from the set, so nothing extra is trusted.
func readReleaseKeys(prefix string) []releaseKey {
    var keys []releaseKey
    entries, _ := releaseKeyFiles.ReadDir(".")
    for _, entry := range entries {
        if !strings.HasPrefix(entry.Name(), prefix) {
            continue
        }
        if data, err := releaseKeyFiles.ReadFile(entry.Name()); err == nil {
            keys = append(keys, releaseKey{entry.Name(), data})
        }
    }
    return keys
}

// These package-level variables are seams for the tests in
// selfupdate_test.go: the tests point apiBaseURL at a local fake server,
// swap replaceExecutable for a stub so the test binary is never
// overwritten, and capture output. Production code never changes them.
var (
    apiBaseURL        = "https://api.github.com"
    replaceExecutable = replaceBinary
    output            = io.Writer(os.Stderr)
)

// releaseResponse is the subset of the GitHub Releases API response we need.
type releaseResponse struct {
    TagName string  `json:"tag_name"`
    Assets  []asset `json:"assets"`
}

type asset struct {
    Name               string `json:"name"`
    BrowserDownloadURL string `json:"browser_download_url"`
}

// Check looks for a newer release on GitHub and applies it if found.
// The binaryName parameter identifies which binary to update (e.g.,
// "memory-sync" or "discuss") — it must match the GoReleaser archive
// name prefix and the binary filename inside the archive.
// Errors are non-fatal — printed to stderr but never returned. The
// caller should always proceed with normal operation regardless.
func Check(binaryName string) {
    if Version == "dev" {
        return
    }

    // Clean up .old binary from a previous update (Windows leaves it
    // behind because you can't delete a running exe, but it's deletable
    // once the old process has exited).
    cleanOld()

    // A build stamped with something other than a semantic version (a
    // custom -X value) cannot tell whether a release is newer, so it never
    // updates, and it asks GitHub nothing.
    if !semver.IsValid("v" + Version) {
        fmt.Fprintf(output, "  Update check skipped: running version v%s is not a semantic version\n", Version)
        return
    }

    latest, err := fetchLatestRelease(binaryName)
    if err != nil {
        fmt.Fprintf(output, "  Update check failed: %s\n", err)
        return
    }

    // Client releases are v* tags, and only those are covered by the
    // repository's tag rulesets, so a tag without the "v" (1.2.3) is not
    // one of ours.
    if !strings.HasPrefix(latest.TagName, "v") {
        fmt.Fprintf(output, "  Update check failed: latest release tag %q does not start with \"v\"; keeping v%s\n", latest.TagName, Version)
        return
    }
    latestVersion := strings.TrimPrefix(latest.TagName, "v")
    order, err := compareVersions(latestVersion, Version)
    if err != nil {
        fmt.Fprintf(output, "  Update check failed: %s; keeping v%s\n", err, Version)
        return
    }
    // Equal is the usual case and prints nothing. An older "latest" is
    // never installed: a downgrade could bring back a fixed bug.
    if order < 0 {
        fmt.Fprintf(output, "  Update: latest release v%s is older than v%s; keeping v%s\n", latestVersion, Version, Version)
    }
    if order <= 0 {
        return
    }

    // Find the right asset for this platform/arch
    assetName := buildAssetName(binaryName, latestVersion)
    downloadURL := findAssetURL(latest.Assets, assetName)
    if downloadURL == "" {
        fmt.Fprintf(output, "  Update: no asset found for %s/%s (%s)\n", runtime.GOOS, runtime.GOARCH, assetName)
        return
    }

    // Without checksums.txt there is nothing to verify the archive
    // against, so the update is not applied.
    checksumsURL := findAssetURL(latest.Assets, checksumsAssetName)
    if checksumsURL == "" {
        fmt.Fprintf(output, "  Update failed: release v%s has no %s; keeping v%s\n", latestVersion, checksumsAssetName, Version)
        return
    }

    // Without both signatures, checksums.txt proves only that whoever
    // uploaded the archive also uploaded a matching list, so the update is
    // not applied.
    signatureURL := findAssetURL(latest.Assets, signatureAssetName)
    if signatureURL == "" {
        fmt.Fprintf(output, "  Update failed: release v%s has no %s (it is not signed); keeping v%s\n", latestVersion, signatureAssetName, Version)
        return
    }
    mldsaSignatureURL := findAssetURL(latest.Assets, mldsaSignatureAssetName)
    if mldsaSignatureURL == "" {
        fmt.Fprintf(output, "  Update failed: release v%s has no %s (its second signature is missing); keeping v%s\n", latestVersion, mldsaSignatureAssetName, Version)
        return
    }

    fmt.Fprintf(output, "  Updating %s from v%s to v%s...\n", binaryName, Version, latestVersion)

    if err := downloadAndReplace(binaryName, downloadURL, assetName, checksumsURL, signatureURL, mldsaSignatureURL); err != nil {
        fmt.Fprintf(output, "  Update failed: %s; keeping v%s\n", err, Version)
        return
    }

    fmt.Fprintf(output, "  Updated to v%s\n", latestVersion)
}

// compareVersions orders candidate against current by semantic version
// precedence: -1 when candidate is older, 0 when equal, +1 when newer.
// 1.10.0 is after 1.9.0, 1.7.0-rc1 is before 1.7.0, and build metadata
// (1.2.3+build.1) does not count. Both are tag names without the leading
// "v". A version that is not a valid semantic version is an error, so the
// update is not applied.
func compareVersions(candidate, current string) (int, error) {
    // The semver package wants the "v" prefix.
    c, cur := "v"+candidate, "v"+current
    if !semver.IsValid(c) {
        return 0, fmt.Errorf("latest release tag v%s is not a semantic version", candidate)
    }
    if !semver.IsValid(cur) {
        return 0, fmt.Errorf("running version v%s is not a semantic version", current)
    }
    return semver.Compare(c, cur), nil
}

// findAssetURL returns the download URL of the release asset with the
// given file name, or "" when the release has no such asset.
func findAssetURL(assets []asset, name string) string {
    for _, a := range assets {
        if a.Name == name {
            return a.BrowserDownloadURL
        }
    }
    return ""
}

// fetchLatestRelease calls the GitHub Releases API.
func fetchLatestRelease(binaryName string) (*releaseResponse, error) {
    url := fmt.Sprintf("%s/repos/%s/%s/releases/latest", apiBaseURL, owner, repo)

    client := &http.Client{Timeout: 10 * time.Second}
    req, err := http.NewRequest("GET", url, nil)
    if err != nil {
        return nil, err
    }
    req.Header.Set("Accept", "application/vnd.github+json")
    req.Header.Set("User-Agent", binaryName+"/"+Version)

    resp, err := client.Do(req)
    if err != nil {
        return nil, err
    }
    defer resp.Body.Close()

    if resp.StatusCode != 200 {
        return nil, fmt.Errorf("GitHub API returned %d", resp.StatusCode)
    }

    var release releaseResponse
    if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
        return nil, err
    }
    return &release, nil
}

// buildAssetName returns the expected archive filename for the current
// platform, matching the GoReleaser name_template.
func buildAssetName(binaryName, version string) string {
    ext := "tar.gz"
    if runtime.GOOS == "windows" {
        ext = "zip"
    }
    return fmt.Sprintf("%s_%s_%s_%s.%s", binaryName, version, runtime.GOOS, runtime.GOARCH, ext)
}

// downloadAndReplace checks the release's two signatures over checksums.txt,
// downloads the release archive, checks its SHA-256 against the signed
// checksums.txt, extracts the binary, and replaces the currently running
// executable. Nothing is extracted or replaced unless both signatures
// verify and the digest matches.
func downloadAndReplace(binaryName, url, assetName, checksumsURL, signatureURL, mldsaSignatureURL string) error {
    client := &http.Client{Timeout: 60 * time.Second}

    // Fetch the expected digest first: these are small files, and a
    // release that is not signed, or has no entry for this archive, fails
    // before the big download.
    want, err := fetchExpectedDigest(client, checksumsURL, signatureURL, mldsaSignatureURL, assetName)
    if err != nil {
        return err
    }

    resp, err := client.Get(url)
    if err != nil {
        return fmt.Errorf("download: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != 200 {
        return fmt.Errorf("download returned %d", resp.StatusCode)
    }

    // The archive goes to a temp file so it can be hashed in full before
    // any of it is unpacked (and zip needs random access anyway).
    // `defer` runs when this function returns, last-registered first:
    // the file is closed, then deleted (Windows cannot delete an open file).
    tmp, err := os.CreateTemp("", binaryName+"-update-*")
    if err != nil {
        return fmt.Errorf("create temp file: %w", err)
    }
    defer os.Remove(tmp.Name())
    defer tmp.Close()

    // io.MultiWriter sends every byte read from the response to both the
    // temp file and the SHA-256 hasher, so the file is read only once.
    hasher := sha256.New()
    size, err := io.Copy(io.MultiWriter(tmp, hasher), resp.Body)
    if err != nil {
        return fmt.Errorf("download: %w", err)
    }

    got := hasher.Sum(nil)
    if !bytes.Equal(got, want) {
        return fmt.Errorf("checksum mismatch for %s: %s says %s, download is %s",
            assetName, checksumsAssetName, hex.EncodeToString(want), hex.EncodeToString(got))
    }

    // Extract binary bytes from the verified archive
    var binaryData []byte
    if strings.HasSuffix(assetName, ".zip") {
        binaryData, err = extractFromZip(binaryName, tmp, size)
    } else {
        // The copy left the file offset at the end; rewind to read it again.
        if _, err := tmp.Seek(0, io.SeekStart); err != nil {
            return fmt.Errorf("rewind temp file: %w", err)
        }
        binaryData, err = extractFromTarGz(binaryName, tmp)
    }
    if err != nil {
        return fmt.Errorf("extract: %w", err)
    }

    // Replace the running binary
    return replaceExecutable(binaryName, binaryData)
}

// fetchExpectedDigest downloads checksums.txt and its two signatures, checks
// both, and returns the SHA-256 listed for assetName.
func fetchExpectedDigest(client *http.Client, checksumsURL, signatureURL, mldsaSignatureURL, assetName string) ([]byte, error) {
    body, err := fetchSmallAsset(client, checksumsURL, checksumsAssetName, maxChecksumsSize)
    if err != nil {
        return nil, err
    }
    signature, err := fetchSmallAsset(client, signatureURL, signatureAssetName, maxSignatureSize)
    if err != nil {
        return nil, err
    }
    mldsaSignature, err := fetchSmallAsset(client, mldsaSignatureURL, mldsaSignatureAssetName, maxMLDSASignatureSize)
    if err != nil {
        return nil, err
    }
    // The signatures cover the exact bytes that are parsed next, so no
    // entry in checksums.txt is trusted before both verify.
    if err := verifyChecksumsSignature(body, signature); err != nil {
        return nil, err
    }
    if err := verifyChecksumsMLDSASignature(body, mldsaSignature); err != nil {
        return nil, err
    }
    return parseChecksums(body, assetName)
}

// fetchSmallAsset downloads a release file of at most limit bytes. name is
// the file's name, for error messages.
func fetchSmallAsset(client *http.Client, url, name string, limit int) ([]byte, error) {
    resp, err := client.Get(url)
    if err != nil {
        return nil, fmt.Errorf("download %s: %w", name, err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != 200 {
        return nil, fmt.Errorf("download %s returned %d", name, resp.StatusCode)
    }

    // Read one byte past the cap: io.LimitReader just stops at the limit,
    // so without the extra byte an oversized file would look complete and
    // a conflicting entry after the cut would go unseen.
    body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
    if err != nil {
        return nil, fmt.Errorf("download %s: %w", name, err)
    }
    if len(body) > limit {
        return nil, fmt.Errorf("%s is larger than %d bytes", name, limit)
    }
    return body, nil
}

// verifyChecksumsSignature checks that signature is a valid Ed25519
// signature, by one of the release keys, over the exact bytes of
// checksums.txt.
func verifyChecksumsSignature(checksums, signature []byte) error {
    if len(signature) != ed25519.SignatureSize {
        return fmt.Errorf("%s is %d bytes; an Ed25519 signature is %d", signatureAssetName, len(signature), ed25519.SignatureSize)
    }
    return verifyWithAnyKey(releaseKeys, signatureAssetName, func(pemBytes []byte) (bool, error) {
        key, err := parseReleasePublicKey(pemBytes)
        if err != nil {
            return false, err
        }
        return ed25519.Verify(key, checksums, signature), nil
    })
}

// verifyChecksumsMLDSASignature does the same for the ML-DSA-87 signature and
// its own release keys.
func verifyChecksumsMLDSASignature(checksums, signature []byte) error {
    if want := mldsa.MLDSA87().SignatureSize(); len(signature) != want {
        return fmt.Errorf("%s is %d bytes; an ML-DSA-87 signature is %d", mldsaSignatureAssetName, len(signature), want)
    }
    return verifyWithAnyKey(mldsaReleaseKeys, mldsaSignatureAssetName, func(pemBytes []byte) (bool, error) {
        key, err := parseMLDSAReleasePublicKey(pemBytes)
        if err != nil {
            return false, err
        }
        // nil options mean an empty context string, as OpenSSL signs.
        return mldsa.Verify(key, checksums, signature, nil) == nil, nil
    })
}

// verifyWithAnyKey runs verify with each key until one accepts the signature
// in the file signatureName. verify returns an error only for a key that it
// cannot use.
//
// A key file that does not parse is never trusted, but it does not stop the
// other key: a client that refused everything because of one damaged file
// could not be repaired by an update. TestReleaseKeysAreTheRealOnes stops
// such a file before it ships.
func verifyWithAnyKey(keys []releaseKey, signatureName string, verify func(pemBytes []byte) (bool, error)) error {
    var unusable []string
    for _, trusted := range keys {
        ok, err := verify(trusted.pem)
        if err != nil {
            unusable = append(unusable, fmt.Sprintf("%s: %s", trusted.file, err))
            continue
        }
        if ok {
            return nil
        }
    }
    if len(unusable) == len(keys) {
        return fmt.Errorf("this build has no usable release key for %s (%s)", signatureName, strings.Join(unusable, "; "))
    }
    reason := fmt.Sprintf("%s does not verify %s with any release key this version trusts", signatureName, checksumsAssetName)
    if len(unusable) > 0 {
        reason += fmt.Sprintf(" (unusable: %s)", strings.Join(unusable, "; "))
    }
    return errors.New(reason)
}

// parseReleasePublicKey decodes a PEM "PUBLIC KEY" block (the format
// `openssl pkey -pubout` writes) that holds an Ed25519 key.
func parseReleasePublicKey(pemBytes []byte) (ed25519.PublicKey, error) {
    key, err := parsePublicKey(pemBytes)
    if err != nil {
        return nil, err
    }
    // parsePublicKey returns `any`; the type assertion with ", ok"
    // checks the key's type without panicking when it is another kind.
    edKey, ok := key.(ed25519.PublicKey)
    if !ok {
        return nil, fmt.Errorf("a %T, not an Ed25519 key", key)
    }
    return edKey, nil
}

// parseMLDSAReleasePublicKey does the same for an ML-DSA-87 key. The smaller
// ML-DSA-44 and ML-DSA-65 have the same Go type, so the size is checked too.
func parseMLDSAReleasePublicKey(pemBytes []byte) (*mldsa.PublicKey, error) {
    key, err := parsePublicKey(pemBytes)
    if err != nil {
        return nil, err
    }
    mldsaKey, ok := key.(*mldsa.PublicKey)
    if !ok {
        return nil, fmt.Errorf("a %T, not an ML-DSA-87 key", key)
    }
    if mldsaKey.Parameters() != mldsa.MLDSA87() {
        return nil, fmt.Errorf("an %s key, not an ML-DSA-87 key", mldsaKey.Parameters())
    }
    return mldsaKey, nil
}

// parsePublicKey decodes a PEM "PUBLIC KEY" block that holds any kind of key.
func parsePublicKey(pemBytes []byte) (any, error) {
    block, _ := pem.Decode(pemBytes)
    if block == nil || block.Type != "PUBLIC KEY" {
        return nil, errors.New("not a PEM public key")
    }
    key, err := x509.ParsePKIXPublicKey(block.Bytes)
    if err != nil {
        return nil, fmt.Errorf("not a public key: %w", err)
    }
    return key, nil
}

// parseChecksums finds assetName in a checksums.txt body. Each line is
// "<sha256 hex>  <file name>" (the sha256sum format; a leading "*" on the
// name marks binary mode and is ignored). It fails when the file has no
// entry for assetName, when the entry is not a SHA-256, or when two
// entries for assetName disagree.
func parseChecksums(body []byte, assetName string) ([]byte, error) {
    var found []byte
    for _, line := range strings.Split(string(body), "\n") {
        fields := strings.Fields(line)
        if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != assetName {
            continue
        }
        digest, err := hex.DecodeString(fields[0])
        if err != nil || len(digest) != sha256.Size {
            return nil, fmt.Errorf("%s has a malformed entry for %s", checksumsAssetName, assetName)
        }
        if found != nil && !bytes.Equal(found, digest) {
            return nil, fmt.Errorf("%s has conflicting entries for %s", checksumsAssetName, assetName)
        }
        found = digest
    }
    if found == nil {
        return nil, fmt.Errorf("%s has no entry for %s", checksumsAssetName, assetName)
    }
    return found, nil
}

// extractFromTarGz extracts the named binary from a .tar.gz archive.
func extractFromTarGz(binaryName string, r io.Reader) ([]byte, error) {
    gz, err := gzip.NewReader(r)
    if err != nil {
        return nil, err
    }
    defer gz.Close()

    tr := tar.NewReader(gz)
    for {
        header, err := tr.Next()
        if err == io.EOF {
            break
        }
        if err != nil {
            return nil, err
        }
        name := filepath.Base(header.Name)
        if name == binaryName || name == binaryName+".exe" {
            return io.ReadAll(tr)
        }
    }
    return nil, fmt.Errorf("%s binary not found in archive", binaryName)
}

// extractFromZip extracts the named binary from a .zip archive.
// Zip needs random access (its index is at the end of the file), so it
// takes an io.ReaderAt — here the temp file the download was saved to.
func extractFromZip(binaryName string, r io.ReaderAt, size int64) ([]byte, error) {
    zr, err := zip.NewReader(r, size)
    if err != nil {
        return nil, err
    }

    for _, f := range zr.File {
        name := filepath.Base(f.Name)
        if name == binaryName || name == binaryName+".exe" {
            rc, err := f.Open()
            if err != nil {
                return nil, err
            }
            defer rc.Close()
            return io.ReadAll(rc)
        }
    }
    return nil, fmt.Errorf("%s binary not found in archive", binaryName)
}

// replaceBinary swaps the currently running executable with new binary data.
// On Windows: rename current → .old, write new, clean up .old next run.
// On Unix: write to temp file in same dir, rename over current (atomic).
func replaceBinary(binaryName string, newBinary []byte) error {
    execPath, err := os.Executable()
    if err != nil {
        return fmt.Errorf("find executable path: %w", err)
    }
    execPath, err = filepath.EvalSymlinks(execPath)
    if err != nil {
        return fmt.Errorf("resolve symlinks: %w", err)
    }

    dir := filepath.Dir(execPath)

    if runtime.GOOS == "windows" {
        // Windows: can't overwrite running exe, but can rename it
        oldPath := execPath + ".old"
        _ = os.Remove(oldPath) // clean up any leftover from failed update
        if err := os.Rename(execPath, oldPath); err != nil {
            return fmt.Errorf("rename current binary: %w", err)
        }
        if err := os.WriteFile(execPath, newBinary, 0755); err != nil {
            // Try to restore the old binary
            _ = os.Rename(oldPath, execPath)
            return fmt.Errorf("write new binary: %w", err)
        }
        // .old will be cleaned up on next run by cleanOld()
    } else {
        // Unix: write to temp file, then atomic rename
        tmp, err := os.CreateTemp(dir, binaryName+"-new-*")
        if err != nil {
            return fmt.Errorf("create temp file: %w", err)
        }
        tmpPath := tmp.Name()

        if _, err := tmp.Write(newBinary); err != nil {
            tmp.Close()
            os.Remove(tmpPath)
            return fmt.Errorf("write temp file: %w", err)
        }
        tmp.Close()

        if err := os.Chmod(tmpPath, 0755); err != nil {
            os.Remove(tmpPath)
            return fmt.Errorf("chmod temp file: %w", err)
        }

        if err := os.Rename(tmpPath, execPath); err != nil {
            os.Remove(tmpPath)
            return fmt.Errorf("rename new binary into place: %w", err)
        }
    }

    return nil
}

// cleanOld removes the .old binary left behind by a previous Windows update.
func cleanOld() {
    execPath, err := os.Executable()
    if err != nil {
        return
    }
    execPath, _ = filepath.EvalSymlinks(execPath)
    oldPath := execPath + ".old"
    if _, err := os.Stat(oldPath); err == nil {
        _ = os.Remove(oldPath)
    }
}
