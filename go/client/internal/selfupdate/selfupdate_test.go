package selfupdate

// These tests run the update against a fake GitHub: an httptest server (a
// real HTTP server on a random local port, started and stopped by the
// test) that serves the "latest release" API response, the release archive
// checksums.txt and its two signatures. The package-level seams in
// selfupdate.go point the code at that server, stub out the final binary
// swap, so the test binary on disk is never touched, and replace the
// release keys with throwaway keys that each test generates.

import (
    "archive/tar"
    "archive/zip"
    "bytes"
    "compress/gzip"
    "crypto/ecdsa"
    "crypto/ed25519"
    "crypto/elliptic"
    "crypto/mldsa"
    "crypto/rand"
    "crypto/sha256"
    "crypto/x509"
    "encoding/base64"
    "encoding/hex"
    "encoding/json"
    "encoding/pem"
    "fmt"
    "net/http"
    "net/http/httptest"
    "os"
    "runtime"
    "strconv"
    "strings"
    "sync/atomic"
    "testing"
)

const (
    testBinary      = "mail-send"
    testOldVersion  = "1.0.0"
    testNewVersion  = "1.1.0"
    testBinaryBytes = "new mail-send binary contents"
)

// fakeRelease describes what the fake GitHub serves. A nil checksums
// leaves checksums.txt out of the release's asset list.
type fakeRelease struct {
    archive   []byte
    checksums []byte
    // checksumsStatus, when set, is the HTTP status for checksums.txt
    // (the asset is still listed in the release).
    checksumsStatus int
    // truncateArchive declares the full archive length but sends only half
    // of it, like a connection that drops mid-download.
    truncateArchive bool
    // tagName, when set, is the release's tag; the default is
    // "v" + testNewVersion.
    tagName string
    // omitSignature leaves checksums.txt.sig out of the release's asset
    // list. Otherwise the release has one whenever it has checksums.txt.
    omitSignature bool
    // signatureStatus, when set, is the HTTP status for checksums.txt.sig
    // (the asset is still listed in the release).
    signatureStatus int
    // signature, when set, makes the signature that is served, from the
    // signing key the updater trusts in this test and the checksums.txt
    // bytes that are served. The default signs those bytes with that key: a
    // validly signed release.
    signature func(trusted ed25519.PrivateKey, checksums []byte) []byte
    // signedByBackup signs checksums.txt with the backup keys instead.
    signedByBackup bool
    // The same three for checksums.txt.mldsa.sig, the ML-DSA-87 signature.
    omitMLDSASignature   bool
    mldsaSignatureStatus int
    mldsaSignature       func(trusted *mldsa.PrivateKey, checksums []byte) []byte
}

// replaceCall records what the update tried to install.
type replaceCall struct {
    binaryName string
    data       []byte
}

// fakeGitHub is what a test inspects afterwards. replaced stays nil when
// the update never reached the binary swap.
type fakeGitHub struct {
    url             string
    out             bytes.Buffer
    replaced        *replaceCall
    archiveRequests atomic.Int32
    latestRequests  atomic.Int32
    // signingKey and backupKey are the two keys the updater trusts in this
    // test.
    signingKey, backupKey ed25519.PrivateKey
    // mldsaSigningKey and mldsaBackupKey are the same for ML-DSA-87.
    mldsaSigningKey, mldsaBackupKey *mldsa.PrivateKey
}

// newSigningKey generates a throwaway Ed25519 key pair and returns the
// private key and the public key as PEM, the format of release-ed25519.pub.
func newSigningKey(t *testing.T) (ed25519.PrivateKey, []byte) {
    t.Helper()
    // nil means crypto/rand: a fresh random key on every run.
    public, private, err := ed25519.GenerateKey(nil)
    if err != nil {
        t.Fatal(err)
    }
    der, err := x509.MarshalPKIXPublicKey(public)
    if err != nil {
        t.Fatal(err)
    }
    return private, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

// newMLDSAKey does the same for ML-DSA, with the format of release-mldsa87.pub.
func newMLDSAKey(t *testing.T, params mldsa.Parameters) (*mldsa.PrivateKey, []byte) {
    t.Helper()
    private, err := mldsa.GenerateKey(params)
    if err != nil {
        t.Fatal(err)
    }
    der, err := x509.MarshalPKIXPublicKey(private.PublicKey())
    if err != nil {
        t.Fatal(err)
    }
    return private, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

// signMLDSA signs as `openssl pkeyutl -sign -rawin` does: no context string.
func signMLDSA(key *mldsa.PrivateKey, message []byte) []byte {
    signature, err := key.Sign(nil, message, &mldsa.Options{})
    if err != nil {
        panic(err)
    }
    return signature
}

// startFakeGitHub serves release under archiveName and points the package
// seams at it. The t.Cleanup calls restore the seams after the test, like
// a tearDown().
func startFakeGitHub(t *testing.T, archiveName string, release fakeRelease) *fakeGitHub {
    t.Helper()

    fake := &fakeGitHub{}
    mux := http.NewServeMux()
    server := httptest.NewServer(mux)
    t.Cleanup(server.Close)
    fake.url = server.URL

    // The updater trusts these keys for the length of the test.
    trustedKey, trustedKeyPEM := newSigningKey(t)
    var backupKeyPEM []byte
    fake.backupKey, backupKeyPEM = newSigningKey(t)
    fake.signingKey = trustedKey
    var signature []byte
    if release.signedByBackup {
        signature = ed25519.Sign(fake.backupKey, release.checksums)
    } else if release.signature != nil {
        signature = release.signature(trustedKey, release.checksums)
    } else {
        signature = ed25519.Sign(trustedKey, release.checksums)
    }

    var mldsaKeyPEM, mldsaBackupKeyPEM []byte
    fake.mldsaSigningKey, mldsaKeyPEM = newMLDSAKey(t, mldsa.MLDSA87())
    fake.mldsaBackupKey, mldsaBackupKeyPEM = newMLDSAKey(t, mldsa.MLDSA87())
    var mldsaSignature []byte
    if release.mldsaSignature != nil {
        mldsaSignature = release.mldsaSignature(fake.mldsaSigningKey, release.checksums)
    } else if release.signedByBackup {
        mldsaSignature = signMLDSA(fake.mldsaBackupKey, release.checksums)
    } else {
        mldsaSignature = signMLDSA(fake.mldsaSigningKey, release.checksums)
    }

    assets := []asset{{Name: archiveName, BrowserDownloadURL: server.URL + "/download/" + archiveName}}
    if release.checksums != nil {
        assets = append(assets, asset{Name: checksumsAssetName, BrowserDownloadURL: server.URL + "/download/" + checksumsAssetName})
        if !release.omitSignature {
            assets = append(assets, asset{Name: signatureAssetName, BrowserDownloadURL: server.URL + "/download/" + signatureAssetName})
        }
        if !release.omitMLDSASignature {
            assets = append(assets, asset{Name: mldsaSignatureAssetName, BrowserDownloadURL: server.URL + "/download/" + mldsaSignatureAssetName})
        }
    }

    tagName := release.tagName
    if tagName == "" {
        tagName = "v" + testNewVersion
    }
    mux.HandleFunc("/repos/"+owner+"/"+repo+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
        fake.latestRequests.Add(1)
        json.NewEncoder(w).Encode(releaseResponse{TagName: tagName, Assets: assets})
    })
    mux.HandleFunc("/download/"+archiveName, func(w http.ResponseWriter, r *http.Request) {
        fake.archiveRequests.Add(1)
        if release.truncateArchive {
            // The server closes the connection when a handler writes less
            // than the Content-Length it declared.
            w.Header().Set("Content-Length", strconv.Itoa(len(release.archive)))
            w.Write(release.archive[:len(release.archive)/2])
            return
        }
        w.Write(release.archive)
    })
    mux.HandleFunc("/download/"+checksumsAssetName, func(w http.ResponseWriter, r *http.Request) {
        if release.checksumsStatus != 0 {
            w.WriteHeader(release.checksumsStatus)
            return
        }
        w.Write(release.checksums)
    })
    mux.HandleFunc("/download/"+signatureAssetName, func(w http.ResponseWriter, r *http.Request) {
        if release.signatureStatus != 0 {
            w.WriteHeader(release.signatureStatus)
            return
        }
        w.Write(signature)
    })
    mux.HandleFunc("/download/"+mldsaSignatureAssetName, func(w http.ResponseWriter, r *http.Request) {
        if release.mldsaSignatureStatus != 0 {
            w.WriteHeader(release.mldsaSignatureStatus)
            return
        }
        w.Write(mldsaSignature)
    })

    savedBase, savedReplace, savedOutput, savedVersion, savedKeys, savedMLDSAKeys := apiBaseURL, replaceExecutable, output, Version, releaseKeys, mldsaReleaseKeys
    t.Cleanup(func() {
        apiBaseURL, replaceExecutable, output, Version, releaseKeys, mldsaReleaseKeys = savedBase, savedReplace, savedOutput, savedVersion, savedKeys, savedMLDSAKeys
    })
    apiBaseURL = server.URL
    output = &fake.out
    Version = testOldVersion
    releaseKeys = []releaseKey{{"signing.pub", trustedKeyPEM}, {"backup.pub", backupKeyPEM}}
    mldsaReleaseKeys = []releaseKey{{"mldsa-signing.pub", mldsaKeyPEM}, {"mldsa-backup.pub", mldsaBackupKeyPEM}}
    replaceExecutable = func(binaryName string, data []byte) error {
        fake.replaced = &replaceCall{binaryName: binaryName, data: data}
        return nil
    }

    return fake
}

// isolateTempDir points os.TempDir at an empty directory for this test
// (TMPDIR on Unix, TMP/TEMP on Windows), so the test can check that the
// update left no temp files behind.
func isolateTempDir(t *testing.T) string {
    t.Helper()
    dir := t.TempDir()
    t.Setenv("TMPDIR", dir)
    t.Setenv("TMP", dir)
    t.Setenv("TEMP", dir)
    return dir
}

func assertTempDirEmpty(t *testing.T, dir string) {
    t.Helper()
    entries, err := os.ReadDir(dir)
    if err != nil {
        t.Fatal(err)
    }
    for _, e := range entries {
        t.Errorf("temp file left behind: %s", e.Name())
    }
}

// hostFormat is the archive format the release uses for this platform.
func hostFormat() string {
    if runtime.GOOS == "windows" {
        return "zip"
    }
    return "tar.gz"
}

// buildArchive packs contents as the binary in the given format ("zip"
// or "tar.gz").
func buildArchive(t *testing.T, format, contents string) []byte {
    t.Helper()
    var buf bytes.Buffer
    if format == "zip" {
        zw := zip.NewWriter(&buf)
        f, err := zw.Create(testBinary + ".exe")
        if err != nil {
            t.Fatal(err)
        }
        f.Write([]byte(contents))
        if err := zw.Close(); err != nil {
            t.Fatal(err)
        }
        return buf.Bytes()
    }
    gz := gzip.NewWriter(&buf)
    tw := tar.NewWriter(gz)
    if err := tw.WriteHeader(&tar.Header{Name: testBinary, Mode: 0755, Size: int64(len(contents))}); err != nil {
        t.Fatal(err)
    }
    tw.Write([]byte(contents))
    if err := tw.Close(); err != nil {
        t.Fatal(err)
    }
    if err := gz.Close(); err != nil {
        t.Fatal(err)
    }
    return buf.Bytes()
}

func sha256Hex(data []byte) string {
    sum := sha256.Sum256(data)
    return hex.EncodeToString(sum[:])
}

// checksumsFile renders a checksums.txt the way GoReleaser does, with an
// unrelated line first so the lookup has to pick the right entry.
func checksumsFile(entries map[string]string) []byte {
    var b strings.Builder
    fmt.Fprintf(&b, "%s  %s\n", strings.Repeat("ab", 32), "discuss_"+testNewVersion+"_linux_amd64.tar.gz")
    for name, digest := range entries {
        fmt.Fprintf(&b, "%s  %s\n", digest, name)
    }
    return []byte(b.String())
}

// --- Check, end to end, with this platform's archive name ---

func TestCheckInstallsArchiveThatMatchesChecksum(t *testing.T) {
    tempDir := isolateTempDir(t)
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, testNewVersion)
    fake := startFakeGitHub(t, archiveName, fakeRelease{
        archive:   archive,
        checksums: checksumsFile(map[string]string{archiveName: sha256Hex(archive)}),
    })

    Check(testBinary)

    if fake.replaced == nil {
        t.Fatalf("binary was not replaced; output:\n%s", &fake.out)
    }
    if fake.replaced.binaryName != testBinary || string(fake.replaced.data) != testBinaryBytes {
        t.Fatalf("replaced with %q / %q, want %q / %q", fake.replaced.binaryName, fake.replaced.data, testBinary, testBinaryBytes)
    }
    if !strings.Contains(fake.out.String(), "Updated to v"+testNewVersion) {
        t.Fatalf("output missing success line:\n%s", &fake.out)
    }
    assertTempDirEmpty(t, tempDir)
}

func TestCheckRejectsChecksumMismatch(t *testing.T) {
    tempDir := isolateTempDir(t)
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, testNewVersion)
    // The digest of a different archive: what a swapped or corrupted
    // download looks like.
    other := buildArchive(t, hostFormat(), "tampered binary")
    fake := startFakeGitHub(t, archiveName, fakeRelease{
        archive:   archive,
        checksums: checksumsFile(map[string]string{archiveName: sha256Hex(other)}),
    })

    Check(testBinary)

    assertNotReplaced(t, fake, "checksum mismatch for "+archiveName)
    assertTempDirEmpty(t, tempDir)
}

func TestCheckRejectsMissingChecksumEntry(t *testing.T) {
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, testNewVersion)
    fake := startFakeGitHub(t, archiveName, fakeRelease{
        archive:   archive,
        checksums: checksumsFile(map[string]string{"memory-sync_" + testNewVersion + "_linux_amd64.tar.gz": sha256Hex(archive)}),
    })

    Check(testBinary)

    assertNotReplaced(t, fake, "no entry for "+archiveName)
}

func TestCheckRejectsReleaseWithoutChecksumsFile(t *testing.T) {
    fake := startFakeGitHub(t, buildAssetName(testBinary, testNewVersion), fakeRelease{
        archive: buildArchive(t, hostFormat(), testBinaryBytes),
    })

    Check(testBinary)

    assertNotReplaced(t, fake, "has no checksums.txt")
}

func TestCheckRejectsUnreadableChecksumsFile(t *testing.T) {
    fake := startFakeGitHub(t, buildAssetName(testBinary, testNewVersion), fakeRelease{
        archive:         buildArchive(t, hostFormat(), testBinaryBytes),
        checksums:       []byte{},
        checksumsStatus: http.StatusNotFound,
    })

    Check(testBinary)

    assertNotReplaced(t, fake, "download checksums.txt returned 404")
}

// An oversized checksums.txt is rejected whole. Here the correct entry is
// on line 2 and a conflicting one sits past the size cap; reading only up
// to the cap would accept the first and never see the second.
func TestCheckRejectsOversizedChecksumsFile(t *testing.T) {
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, testNewVersion)
    body := checksumsFile(map[string]string{archiveName: sha256Hex(archive)})
    padding := []byte(strings.Repeat("#\n", maxChecksumsSize/2))
    body = append(body, padding...)
    body = append(body, []byte(strings.Repeat("cd", 32)+"  "+archiveName+"\n")...)
    fake := startFakeGitHub(t, archiveName, fakeRelease{archive: archive, checksums: body})

    Check(testBinary)

    assertNotReplaced(t, fake, "checksums.txt is larger than")
    if n := fake.archiveRequests.Load(); n != 0 {
        t.Fatalf("archive was requested %d times; want 0", n)
    }
}

// --- Check against the release signature (checksums.txt.sig) ---

// signedRelease is a release whose archive and checksums.txt match, for the
// signature tests to break one way or another.
func signedRelease(t *testing.T) (string, fakeRelease) {
    t.Helper()
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, testNewVersion)
    return archiveName, fakeRelease{
        archive:   archive,
        checksums: checksumsFile(map[string]string{archiveName: sha256Hex(archive)}),
    }
}

// A release published without going through scripts/sign-release.sh: what
// a stolen token or a compromised workflow can make.
func TestCheckRejectsUnsignedRelease(t *testing.T) {
    archiveName, release := signedRelease(t)
    release.omitSignature = true
    fake := startFakeGitHub(t, archiveName, release)

    Check(testBinary)

    assertNotReplaced(t, fake, "has no checksums.txt.sig (it is not signed)")
    assertNoArchiveRequest(t, fake)
}

func TestCheckRejectsUnreadableSignature(t *testing.T) {
    archiveName, release := signedRelease(t)
    release.signatureStatus = http.StatusNotFound
    fake := startFakeGitHub(t, archiveName, release)

    Check(testBinary)

    assertNotReplaced(t, fake, "download checksums.txt.sig returned 404")
    assertNoArchiveRequest(t, fake)
}

// A well-formed signature over the right bytes, by a key the updater does
// not trust.
func TestCheckRejectsSignatureByAnotherKey(t *testing.T) {
    otherKey, _ := newSigningKey(t)
    archiveName, release := signedRelease(t)
    release.signature = func(_ ed25519.PrivateKey, checksums []byte) []byte {
        return ed25519.Sign(otherKey, checksums)
    }
    fake := startFakeGitHub(t, archiveName, release)

    Check(testBinary)

    assertNotReplaced(t, fake, "checksums.txt.sig does not verify checksums.txt with any release key this version trusts")
    assertNoArchiveRequest(t, fake)
}

// The attack the signature exists for: someone swaps the archive and
// rewrites checksums.txt to match it, but cannot sign the new list. The
// signature is the real one, over the checksums.txt that was signed.
func TestCheckRejectsTamperedChecksums(t *testing.T) {
    tempDir := isolateTempDir(t)
    archiveName, release := signedRelease(t)
    signedChecksums := release.checksums
    tampered := buildArchive(t, hostFormat(), "tampered binary")
    release.archive = tampered
    release.checksums = checksumsFile(map[string]string{archiveName: sha256Hex(tampered)})
    release.signature = func(trusted ed25519.PrivateKey, _ []byte) []byte {
        return ed25519.Sign(trusted, signedChecksums)
    }
    fake := startFakeGitHub(t, archiveName, release)

    Check(testBinary)

    assertNotReplaced(t, fake, "checksums.txt.sig does not verify checksums.txt")
    assertNoArchiveRequest(t, fake)
    assertTempDirEmpty(t, tempDir)
}

// A change of one byte anywhere in checksums.txt, even one that does not
// touch this archive's entry, breaks the signature.
func TestCheckRejectsChecksumsWithAnAddedLine(t *testing.T) {
    archiveName, release := signedRelease(t)
    signedChecksums := release.checksums
    release.checksums = append(append([]byte{}, signedChecksums...), []byte(strings.Repeat("cd", 32)+"  extra.zip\n")...)
    release.signature = func(trusted ed25519.PrivateKey, _ []byte) []byte {
        return ed25519.Sign(trusted, signedChecksums)
    }
    fake := startFakeGitHub(t, archiveName, release)

    Check(testBinary)

    assertNotReplaced(t, fake, "does not verify")
    assertNoArchiveRequest(t, fake)
}

func TestCheckRejectsSignatureOfTheWrongSize(t *testing.T) {
    tests := []struct {
        label  string
        mangle func(signature []byte) []byte
        reason string
    }{
        {"truncated", func(s []byte) []byte { return s[:ed25519.SignatureSize-1] }, "checksums.txt.sig is 63 bytes; an Ed25519 signature is 64"},
        {"empty", func(s []byte) []byte { return []byte{} }, "checksums.txt.sig is 0 bytes"},
        {"one byte extra", func(s []byte) []byte { return append(s, 0) }, "checksums.txt.sig is 65 bytes"},
        {"over the size cap", func(s []byte) []byte { return bytes.Repeat(s, 20) }, "checksums.txt.sig is larger than 1024 bytes"},
    }
    for _, tc := range tests {
        t.Run(tc.label, func(t *testing.T) {
            archiveName, release := signedRelease(t)
            release.signature = func(trusted ed25519.PrivateKey, checksums []byte) []byte {
                return tc.mangle(ed25519.Sign(trusted, checksums))
            }
            fake := startFakeGitHub(t, archiveName, release)

            Check(testBinary)

            assertNotReplaced(t, fake, tc.reason)
            assertNoArchiveRequest(t, fake)
        })
    }
}

// A validly signed checksums.txt from an older release, republished under
// a newer tag, is refused: archive names carry the version, and the updater
// looks up only the name for the tag it installs. This is why the signed
// file needs no "release vX.Y.Z" header line (devsync's file names carry no
// version, so its checksums.txt has one).
func TestCheckRejectsOlderSignedChecksumsUnderNewerTag(t *testing.T) {
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, testNewVersion)
    olderName := buildAssetName(testBinary, "1.0.5")
    fake := startFakeGitHub(t, archiveName, fakeRelease{
        archive:   archive,
        checksums: checksumsFile(map[string]string{olderName: sha256Hex(archive)}),
    })

    Check(testBinary)

    assertNotReplaced(t, fake, "no entry for "+archiveName)
    assertNoArchiveRequest(t, fake)
}

// The same key signs devsync releases. A signed devsync checksums.txt has
// no entry for a client tool archive, so it cannot stand in for ours.
func TestCheckRejectsSignedChecksumsOfAnotherProduct(t *testing.T) {
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, testNewVersion)
    devsync := []byte("# devsync release v" + testNewVersion + "\n" + sha256Hex(archive) + " *devsync.exe\n")
    fake := startFakeGitHub(t, archiveName, fakeRelease{archive: archive, checksums: devsync})

    Check(testBinary)

    assertNotReplaced(t, fake, "no entry for "+archiveName)
    assertNoArchiveRequest(t, fake)
}

// The backup key is as good as the signing key: this is the release that
// replaces a lost or stolen signing key.
func TestCheckInstallsReleaseSignedByTheBackupKey(t *testing.T) {
    archiveName, release := signedRelease(t)
    release.signedByBackup = true
    fake := startFakeGitHub(t, archiveName, release)

    Check(testBinary)

    if fake.replaced == nil || string(fake.replaced.data) != testBinaryBytes {
        t.Fatalf("binary was not replaced; output:\n%s", &fake.out)
    }
}

// A signature with one changed bit, by either trusted key, is refused.
func TestCheckRejectsDamagedSignature(t *testing.T) {
    for _, byBackup := range []bool{false, true} {
        t.Run(fmt.Sprintf("backup=%v", byBackup), func(t *testing.T) {
            archiveName, release := signedRelease(t)
            fake := startFakeGitHub(t, archiveName, release)
            // Damage every byte in turn, against the real verify function.
            for i := 0; i < ed25519.SignatureSize; i++ {
                key := fake.signingKey
                if byBackup {
                    key = fake.backupKey
                }
                signature := ed25519.Sign(key, release.checksums)
                signature[i] ^= 1
                if err := verifyChecksumsSignature(release.checksums, signature); err == nil {
                    t.Fatalf("a signature with byte %d changed was accepted", i)
                }
            }
        })
    }
}

// A trusted key's signature is good only for the checksums.txt it was made
// over: the signature of another release is refused, by either key.
func TestCheckRejectsSignatureOfAnotherRelease(t *testing.T) {
    archiveName, release := signedRelease(t)
    other := []byte(strings.Repeat("cd", 32) + "  " + buildAssetName(testBinary, "1.0.5") + "\n")
    release.signature = func(trusted ed25519.PrivateKey, _ []byte) []byte {
        return ed25519.Sign(trusted, other)
    }
    fake := startFakeGitHub(t, archiveName, release)

    Check(testBinary)

    assertNotReplaced(t, fake, "does not verify")
    assertNoArchiveRequest(t, fake)
    if err := verifyChecksumsSignature(release.checksums, ed25519.Sign(fake.backupKey, other)); err == nil {
        t.Fatal("the backup key's signature of another release was accepted")
    }
}

// unusableKeyFiles are key files that must never be trusted, and must not
// stop the good key next to them.
func unusableKeyFiles(t *testing.T) map[string][]byte {
    t.Helper()
    _, good := newSigningKey(t)
    return map[string][]byte{
        "empty":       {},
        "placeholder": []byte("NOT A KEY. The backup key goes here.\n"),
        "truncated":   good[:len(good)/2],
        "changed":     bytes.Replace(good, []byte("MCow"), []byte("MCox"), 1),
    }
}

func TestCheckWithOneUnusableKeyFile(t *testing.T) {
    for label, bad := range unusableKeyFiles(t) {
        t.Run(label+", good key signs", func(t *testing.T) {
            archiveName, release := signedRelease(t)
            fake := startFakeGitHub(t, archiveName, release)
            // Bad entry first, so the loop has to go past it.
            releaseKeys = []releaseKey{{"bad.pub", bad}, releaseKeys[0]}

            Check(testBinary)

            if fake.replaced == nil {
                t.Fatalf("binary was not replaced; output:\n%s", &fake.out)
            }
        })
        t.Run(label+", another key signs", func(t *testing.T) {
            archiveName, release := signedRelease(t)
            release.signedByBackup = true
            fake := startFakeGitHub(t, archiveName, release)
            releaseKeys = []releaseKey{releaseKeys[0], {"bad.pub", bad}}

            Check(testBinary)

            assertNotReplaced(t, fake, "with any release key this version trusts (unusable: bad.pub: ")
            assertNoArchiveRequest(t, fake)
        })
    }
}

// With no usable key at all, nothing is installed.
func TestCheckRejectsWhenNoKeyIsUsable(t *testing.T) {
    for label, keys := range map[string][]releaseKey{
        "two bad files": {{"a.pub", []byte("not a key")}, {"b.pub", nil}},
        "empty set":     {},
    } {
        t.Run(label, func(t *testing.T) {
            archiveName, release := signedRelease(t)
            fake := startFakeGitHub(t, archiveName, release)
            releaseKeys = keys

            Check(testBinary)

            assertNotReplaced(t, fake, "this build has no usable release key")
            assertNoArchiveRequest(t, fake)
        })
    }
}

// --- Check against the second signature (checksums.txt.mldsa.sig) ---

// In each case the Ed25519 signature is good, so only the ML-DSA check can
// refuse the release. This is somebody who can forge Ed25519.
func TestCheckRejectsWithoutAGoodMLDSASignature(t *testing.T) {
    otherKey, _ := newMLDSAKey(t, mldsa.MLDSA87())
    smallerKey, _ := newMLDSAKey(t, mldsa.MLDSA65())
    tests := []struct {
        label  string
        change func(release *fakeRelease)
        reason string
    }{
        {"no such file", func(r *fakeRelease) { r.omitMLDSASignature = true }, "has no checksums.txt.mldsa.sig (its second signature is missing)"},
        {"unreadable", func(r *fakeRelease) { r.mldsaSignatureStatus = http.StatusNotFound }, "download checksums.txt.mldsa.sig returned 404"},
        {"another key", func(r *fakeRelease) {
            r.mldsaSignature = func(_ *mldsa.PrivateKey, checksums []byte) []byte { return signMLDSA(otherKey, checksums) }
        }, "checksums.txt.mldsa.sig does not verify checksums.txt with any release key this version trusts"},
        {"another release", func(r *fakeRelease) {
            r.mldsaSignature = func(trusted *mldsa.PrivateKey, checksums []byte) []byte {
                return signMLDSA(trusted, append([]byte("x"), checksums...))
            }
        }, "checksums.txt.mldsa.sig does not verify"},
        {"made with a context string", func(r *fakeRelease) {
            r.mldsaSignature = func(trusted *mldsa.PrivateKey, checksums []byte) []byte {
                signature, err := trusted.Sign(nil, checksums, &mldsa.Options{Context: "other"})
                if err != nil {
                    panic(err)
                }
                return signature
            }
        }, "checksums.txt.mldsa.sig does not verify"},
        {"one bit changed", func(r *fakeRelease) {
            r.mldsaSignature = func(trusted *mldsa.PrivateKey, checksums []byte) []byte {
                signature := signMLDSA(trusted, checksums)
                signature[100] ^= 1
                return signature
            }
        }, "checksums.txt.mldsa.sig does not verify"},
        {"ML-DSA-65", func(r *fakeRelease) {
            r.mldsaSignature = func(_ *mldsa.PrivateKey, checksums []byte) []byte { return signMLDSA(smallerKey, checksums) }
        }, "checksums.txt.mldsa.sig is 3309 bytes; an ML-DSA-87 signature is 4627"},
        {"empty", func(r *fakeRelease) {
            r.mldsaSignature = func(*mldsa.PrivateKey, []byte) []byte { return nil }
        }, "checksums.txt.mldsa.sig is 0 bytes"},
        {"over the size cap", func(r *fakeRelease) {
            r.mldsaSignature = func(trusted *mldsa.PrivateKey, checksums []byte) []byte {
                return bytes.Repeat(signMLDSA(trusted, checksums), 2)
            }
        }, "checksums.txt.mldsa.sig is larger than 8192 bytes"},
    }
    for _, tc := range tests {
        t.Run(tc.label, func(t *testing.T) {
            archiveName, release := signedRelease(t)
            tc.change(&release)
            fake := startFakeGitHub(t, archiveName, release)

            Check(testBinary)

            assertNotReplaced(t, fake, tc.reason)
            assertNoArchiveRequest(t, fake)
        })
    }
}

// One lost key of the two algorithms: its backup signs beside the other
// algorithm's signing key.
func TestCheckInstallsReleaseSignedByOneBackupKey(t *testing.T) {
    archiveName, release := signedRelease(t)
    fake := startFakeGitHub(t, archiveName, release)
    if err := verifyChecksumsMLDSASignature(release.checksums, signMLDSA(fake.mldsaBackupKey, release.checksums)); err != nil {
        t.Error(err)
    }
    // The fake release itself: Ed25519 by the backup, ML-DSA by the signing key.
    release.signedByBackup = true
    release.mldsaSignature = signMLDSA
    fake = startFakeGitHub(t, archiveName, release)

    Check(testBinary)

    if fake.replaced == nil {
        t.Fatalf("binary was not replaced; output:\n%s", &fake.out)
    }
}

// A damaged ML-DSA key file is never trusted and does not stop the other
// key; with no usable one nothing is installed, although Ed25519 is good.
func TestCheckWithUnusableMLDSAKeyFiles(t *testing.T) {
    bad := releaseKey{"bad.pub", []byte("NOT A KEY\n")}
    archiveName, release := signedRelease(t)

    fake := startFakeGitHub(t, archiveName, release)
    mldsaReleaseKeys = []releaseKey{bad, mldsaReleaseKeys[0]}
    Check(testBinary)
    if fake.replaced == nil {
        t.Errorf("one bad file: binary was not replaced; output:\n%s", &fake.out)
    }

    for label, keys := range map[string][]releaseKey{"only a bad file": {bad}, "no files": {}} {
        fake = startFakeGitHub(t, archiveName, release)
        mldsaReleaseKeys = keys
        Check(testBinary)
        t.Log(label)
        assertNotReplaced(t, fake, "this build has no usable release key for checksums.txt.mldsa.sig")
        assertNoArchiveRequest(t, fake)
    }
}

// scripts/sign-release.sh signs with OpenSSL, so what OpenSSL writes must be
// what this package reads. The files are from OpenSSL 4.1 and a throwaway key:
//
//    openssl genpkey -algorithm ML-DSA-87 -out throwaway.key
//    openssl pkey -in throwaway.key -pubout -out openssl-mldsa87.pub
//    openssl pkeyutl -sign -inkey throwaway.key -rawin -in openssl-checksums.txt -out openssl-checksums.txt.mldsa.sig
func TestVerifyMLDSASignatureMadeByOpenSSL(t *testing.T) {
    read := func(name string) []byte {
        data, err := os.ReadFile("testdata/" + name)
        if err != nil {
            t.Fatal(err)
        }
        return data
    }
    saved := mldsaReleaseKeys
    t.Cleanup(func() { mldsaReleaseKeys = saved })
    mldsaReleaseKeys = []releaseKey{{"openssl-mldsa87.pub", read("openssl-mldsa87.pub")}}
    checksums, signature := read("openssl-checksums.txt"), read("openssl-checksums.txt.mldsa.sig")

    if err := verifyChecksumsMLDSASignature(checksums, signature); err != nil {
        t.Error(err)
    }
    if err := verifyChecksumsMLDSASignature(append(checksums, '\n'), signature); err == nil {
        t.Error("the signature was accepted for other bytes")
    }
}

// The fingerprints of the Ed25519 keys: the raw 32-byte public key in
// base64. They are written here a second time on purpose. A key file that
// changes without a change here fails the test below.
//
// The maintainer makes the backup key and nobody else sees its private half.
// Take its fingerprint from the maintainer, not from the key file.
const (
    signingKeyFingerprint = "K3Q1/t0kGMcae7fDJEBNnjmaOVmqSilEiXLpb559dDc="
    backupKeyFingerprint  = "ewkcNYKazqLkemunSTVSHL5ESd857a2zEesBQeS+nRM="
)

// The fingerprints of the ML-DSA-87 keys: the SHA-256 of the public key in
// DER form, in base64, because the key itself has 2592 bytes. The same rules
// hold. An empty one is a key that the maintainer has not given yet.
const (
    mldsaSigningKeyFingerprint = "m70D0e8fR/2N/cqMffOv+RSdjXxGHfbZjivWhiQd/wA="
    mldsaBackupKeyFingerprint  = "PXdBzjZn5l7U/BEb8jM9Mk2o2AAkSKPC3eysvcLCtII="
)

// This is the release check: CI and release.yml run it, so nothing merges
// or ships while a key file is damaged, holds a placeholder or a test key,
// is not the key named above, or is not named here at all. It also checks
// that the README gives each file the same fingerprint.
func TestReleaseKeysAreTheRealOnes(t *testing.T) {
    want := map[string]string{
        "release-ed25519.pub":        signingKeyFingerprint,
        "release-ed25519-backup.pub": backupKeyFingerprint,
    }
    readme, err := os.ReadFile("../../../../README.md")
    if err != nil {
        t.Fatal(err)
    }
    if len(releaseKeys) != len(want) {
        t.Errorf("the trust set has %d keys, want %d", len(releaseKeys), len(want))
    }
    seen := map[string]bool{}
    for _, key := range releaseKeys {
        fingerprint, known := want[key.file]
        if !known {
            t.Errorf("%s is trusted, but this test does not name it", key.file)
            continue
        }
        if fingerprint == "" {
            t.Errorf("%s: the real key is not in yet. Put its public half in the file, and the fingerprint the maintainer gives in this test, the README and the server's /release-keys page", key.file)
            continue
        }
        raw, err := base64.StdEncoding.DecodeString(fingerprint)
        if err != nil || len(raw) != ed25519.PublicKeySize {
            t.Errorf("%s: %q is not a fingerprint (32 bytes in base64)", key.file, fingerprint)
            continue
        }
        if seen[fingerprint] {
            t.Errorf("%s: the same key twice; the backup must be another key", key.file)
        }
        seen[fingerprint] = true
        // The whole file is compared, not only the key in it, so nothing
        // else can hide in a key file.
        der, err := x509.MarshalPKIXPublicKey(ed25519.PublicKey(raw))
        if err != nil {
            t.Fatal(err)
        }
        file := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
        if !bytes.Equal(key.pem, file) {
            t.Errorf("%s does not hold the key %s; it must be exactly:\n%s", key.file, fingerprint, file)
        }
        if row := "| `" + key.file + "` | `" + fingerprint + "` |"; !bytes.Contains(readme, []byte(row)) {
            t.Errorf("README.md has no table row with %s", row)
        }
        if n := bytes.Count(readme, []byte("| `"+key.file+"` |")); n != 1 {
            t.Errorf("README.md has %d table rows for %s, want 1", n, key.file)
        }
    }
}

// The same check for the ML-DSA-87 keys.
func TestMLDSAReleaseKeysAreTheRealOnes(t *testing.T) {
    want := map[string]string{
        "release-mldsa87.pub":        mldsaSigningKeyFingerprint,
        "release-mldsa87-backup.pub": mldsaBackupKeyFingerprint,
    }
    readme, err := os.ReadFile("../../../../README.md")
    if err != nil {
        t.Fatal(err)
    }
    if len(mldsaReleaseKeys) != len(want) {
        t.Errorf("the trust set has %d keys, want %d", len(mldsaReleaseKeys), len(want))
    }
    seen := map[string]bool{}
    for _, key := range mldsaReleaseKeys {
        fingerprint, known := want[key.file]
        if !known {
            t.Errorf("%s is trusted, but this test does not name it", key.file)
            continue
        }
        if fingerprint == "" {
            t.Errorf("%s: the real key is not in yet. Put its public half in the file, and the fingerprint the maintainer gives in this test, the README and the server's /release-keys page", key.file)
            continue
        }
        if seen[fingerprint] {
            t.Errorf("%s: the same key twice; the backup must be another key", key.file)
        }
        seen[fingerprint] = true
        public, err := parseMLDSAReleasePublicKey(key.pem)
        if err != nil {
            t.Errorf("%s: %v", key.file, err)
            continue
        }
        der, err := x509.MarshalPKIXPublicKey(public)
        if err != nil {
            t.Fatal(err)
        }
        sum := sha256.Sum256(der)
        if got := base64.StdEncoding.EncodeToString(sum[:]); got != fingerprint {
            t.Errorf("%s holds the key %s, want %s", key.file, got, fingerprint)
        }
        // The whole file is compared, so nothing else can hide in it.
        if !bytes.Equal(key.pem, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})) {
            t.Errorf("%s holds more than its key", key.file)
        }
        if row := "| `" + key.file + "` | `" + fingerprint + "` |"; !bytes.Contains(readme, []byte(row)) {
            t.Errorf("README.md has no table row with %s", row)
        }
        if n := bytes.Count(readme, []byte("| `"+key.file+"` |")); n != 1 {
            t.Errorf("README.md has %d table rows for %s, want 1", n, key.file)
        }
    }
}

func TestParseMLDSAReleasePublicKeyRejectsOtherKeys(t *testing.T) {
    _, ed25519PEM := newSigningKey(t)
    _, mldsa65PEM := newMLDSAKey(t, mldsa.MLDSA65())
    for want, data := range map[string][]byte{
        "not a PEM public key":                  []byte("m70D0e8fR/2N"),
        "ed25519.PublicKey, not an ML-DSA-87":   ed25519PEM,
        "an ML-DSA-65 key, not an ML-DSA-87 key": mldsa65PEM,
    } {
        if _, err := parseMLDSAReleasePublicKey(data); err == nil || !strings.Contains(err.Error(), want) {
            t.Errorf("got %v; want an error containing %q", err, want)
        }
    }
}

func TestParseReleasePublicKeyRejectsOtherKeys(t *testing.T) {
    ecdsaKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
    if err != nil {
        t.Fatal(err)
    }
    ecdsaDER, err := x509.MarshalPKIXPublicKey(&ecdsaKey.PublicKey)
    if err != nil {
        t.Fatal(err)
    }
    _, ed25519PEM := newSigningKey(t)
    privateBlock, _ := pem.Decode(ed25519PEM)
    privateBlock.Type = "PRIVATE KEY"

    tests := []struct {
        label   string
        pem     []byte
        errText string
    }{
        {"not PEM", []byte("K3Q1/t0kGMcae7fDJEBNnjmaOVmqSilEiXLpb559dDc="), "not a PEM public key"},
        {"another block type", pem.EncodeToMemory(privateBlock), "not a PEM public key"},
        {"not a PKIX key", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("junk")}), "not a public key:"},
        {"an ECDSA key", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: ecdsaDER}), "not an Ed25519 key"},
    }
    for _, tc := range tests {
        t.Run(tc.label, func(t *testing.T) {
            _, err := parseReleasePublicKey(tc.pem)
            if err == nil || !strings.Contains(err.Error(), tc.errText) {
                t.Fatalf("got %v; want an error containing %q", err, tc.errText)
            }
        })
    }
}

// --- Check against a latest release that is not newer ---

// A "latest" release older than the running version (someone marked an old
// release latest, or published one with a low tag) is never downloaded.
func TestCheckRefusesDowngrade(t *testing.T) {
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, "0.9.0")
    fake := startFakeGitHub(t, archiveName, fakeRelease{
        archive:   archive,
        checksums: checksumsFile(map[string]string{archiveName: sha256Hex(archive)}),
        tagName:   "v0.9.0",
    })

    Check(testBinary)

    assertNotReplaced(t, fake, "latest release v0.9.0 is older than v"+testOldVersion)
    assertNoArchiveRequest(t, fake)
}

// The usual case: already on the latest version. Nothing is downloaded
// and nothing is printed.
func TestCheckSameVersionIsQuiet(t *testing.T) {
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, testOldVersion)
    fake := startFakeGitHub(t, archiveName, fakeRelease{
        archive:   archive,
        checksums: checksumsFile(map[string]string{archiveName: sha256Hex(archive)}),
        tagName:   "v" + testOldVersion,
    })

    Check(testBinary)

    if fake.replaced != nil || fake.out.Len() != 0 {
        t.Fatalf("replaced=%v, output %q; want no update and no output", fake.replaced != nil, &fake.out)
    }
    assertNoArchiveRequest(t, fake)
}

// Build metadata does not change the version's precedence, so a release
// that differs only in it is the same version: quiet, no download.
func TestCheckBuildMetadataOnlyIsQuiet(t *testing.T) {
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, "1.2.3+build.2")
    fake := startFakeGitHub(t, archiveName, fakeRelease{
        archive:   archive,
        checksums: checksumsFile(map[string]string{archiveName: sha256Hex(archive)}),
        tagName:   "v1.2.3+build.2",
    })
    Version = "1.2.3+build.1"

    Check(testBinary)

    if fake.replaced != nil || fake.out.Len() != 0 {
        t.Fatalf("replaced=%v, output %q; want no update and no output", fake.replaced != nil, &fake.out)
    }
    assertNoArchiveRequest(t, fake)
}

// A running version that is not a semantic version (a custom -X stamp)
// skips the check before asking GitHub anything.
func TestCheckSkipsWhenRunningVersionIsNotAVersion(t *testing.T) {
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, testNewVersion)
    fake := startFakeGitHub(t, archiveName, fakeRelease{
        archive:   archive,
        checksums: checksumsFile(map[string]string{archiveName: sha256Hex(archive)}),
    })
    Version = "custom"

    Check(testBinary)

    if fake.replaced != nil {
        t.Fatalf("binary was replaced; output:\n%s", &fake.out)
    }
    if !strings.Contains(fake.out.String(), "running version vcustom is not a semantic version") {
        t.Fatalf("output does not say why the check was skipped:\n%s", &fake.out)
    }
    if n := fake.latestRequests.Load(); n != 0 {
        t.Fatalf("latest release was requested %d times; want 0", n)
    }
    assertNoArchiveRequest(t, fake)
}

// A tag without the "v" prefix is not a client release tag (the tag
// rulesets cover v* only), even when the rest is a newer version.
func TestCheckRefusesTagWithoutVPrefix(t *testing.T) {
    archive := buildArchive(t, hostFormat(), testBinaryBytes)
    archiveName := buildAssetName(testBinary, testNewVersion)
    fake := startFakeGitHub(t, archiveName, fakeRelease{
        archive:   archive,
        checksums: checksumsFile(map[string]string{archiveName: sha256Hex(archive)}),
        tagName:   testNewVersion,
    })

    Check(testBinary)

    assertNotReplaced(t, fake, `latest release tag "`+testNewVersion+`" does not start with "v"`)
    assertNoArchiveRequest(t, fake)
}

// A tag that is not a semantic version cannot be ordered, so it is not
// installed.
func TestCheckRefusesTagThatIsNotAVersion(t *testing.T) {
    archiveName := buildAssetName(testBinary, "nightly")
    fake := startFakeGitHub(t, archiveName, fakeRelease{
        archive:   buildArchive(t, hostFormat(), testBinaryBytes),
        checksums: checksumsFile(nil),
        tagName:   "vnightly",
    })

    Check(testBinary)

    assertNotReplaced(t, fake, "latest release tag vnightly is not a semantic version")
    assertNoArchiveRequest(t, fake)
}

func TestCompareVersions(t *testing.T) {
    cases := []struct {
        candidate, current string
        want               int
        wantErr            bool
    }{
        {"1.1.0", "1.0.0", 1, false},
        {"1.0.0", "1.0.0", 0, false},
        {"0.9.0", "1.0.0", -1, false},
        // Numeric, not string, order.
        {"1.10.0", "1.9.0", 1, false},
        {"1.9.0", "1.10.0", -1, false},
        // A pre-release comes before its release.
        {"1.7.0", "1.7.0-rc1", 1, false},
        {"1.7.0-rc1", "1.7.0", -1, false},
        {"1.7.0-rc2", "1.7.0-rc1", 1, false},
        // Build metadata does not count.
        {"1.2.3+build.2", "1.2.3+build.1", 0, false},
        {"nightly", "1.0.0", 0, true},
        {"1.1.0", "custom", 0, true},
        {"", "1.0.0", 0, true},
    }
    for _, c := range cases {
        got, err := compareVersions(c.candidate, c.current)
        if (err != nil) != c.wantErr {
            t.Errorf("compareVersions(%q, %q) error = %v, want error %v", c.candidate, c.current, err, c.wantErr)
            continue
        }
        if got != c.want {
            t.Errorf("compareVersions(%q, %q) = %d, want %d", c.candidate, c.current, got, c.want)
        }
    }
}

func assertNoArchiveRequest(t *testing.T, fake *fakeGitHub) {
    t.Helper()
    if n := fake.archiveRequests.Load(); n != 0 {
        t.Fatalf("archive was requested %d times; want 0", n)
    }
}

// assertNotReplaced checks that Check stopped before the binary swap, said
// why, and said the current version stays.
func assertNotReplaced(t *testing.T, fake *fakeGitHub, reason string) {
    t.Helper()
    if fake.replaced != nil {
        t.Fatalf("binary was replaced (%d bytes); want no update. Output:\n%s", len(fake.replaced.data), &fake.out)
    }
    if !strings.Contains(fake.out.String(), reason) {
        t.Fatalf("output does not contain %q:\n%s", reason, &fake.out)
    }
    if !strings.Contains(fake.out.String(), "keeping v"+testOldVersion) {
        t.Fatalf("output does not say the current version stays:\n%s", &fake.out)
    }
}

// --- downloadAndReplace, both archive formats on every platform ---

// runDownload serves archive and a checksums.txt that lists its real
// digest, then calls downloadAndReplace directly with a name in the given
// format, so the zip path also runs on Linux CI and tar.gz on Windows.
func runDownload(t *testing.T, format string, archive []byte, truncate bool) (*fakeGitHub, error) {
    t.Helper()
    archiveName := testBinary + "_" + testNewVersion + "_test." + format
    fake := startFakeGitHub(t, archiveName, fakeRelease{
        archive:         archive,
        checksums:       checksumsFile(map[string]string{archiveName: sha256Hex(archive)}),
        truncateArchive: truncate,
    })
    err := downloadAndReplace(testBinary, fake.url+"/download/"+archiveName, archiveName, fake.url+"/download/"+checksumsAssetName, fake.url+"/download/"+signatureAssetName, fake.url+"/download/"+mldsaSignatureAssetName)
    return fake, err
}

func TestDownloadAndReplaceFormats(t *testing.T) {
    for _, format := range []string{"zip", "tar.gz"} {
        t.Run(format+" valid", func(t *testing.T) {
            tempDir := isolateTempDir(t)
            fake, err := runDownload(t, format, buildArchive(t, format, testBinaryBytes), false)
            if err != nil {
                t.Fatalf("unexpected error: %v", err)
            }
            if fake.replaced == nil || string(fake.replaced.data) != testBinaryBytes {
                t.Fatalf("binary not installed with the archive's contents: %+v", fake.replaced)
            }
            assertTempDirEmpty(t, tempDir)
        })

        // The checksum matches, but the archive itself is broken: the
        // update still has to fail cleanly at extraction.
        t.Run(format+" matching checksum, broken archive", func(t *testing.T) {
            tempDir := isolateTempDir(t)
            fake, err := runDownload(t, format, []byte("this is not an archive"), false)
            if err == nil || !strings.Contains(err.Error(), "extract") {
                t.Fatalf("got %v; want an extract error", err)
            }
            if fake.replaced != nil {
                t.Fatal("binary was replaced")
            }
            assertTempDirEmpty(t, tempDir)
        })

        t.Run(format+" archive without the binary", func(t *testing.T) {
            tempDir := isolateTempDir(t)
            var other []byte
            if format == "zip" {
                var buf bytes.Buffer
                zw := zip.NewWriter(&buf)
                f, _ := zw.Create("README.md")
                f.Write([]byte("readme"))
                zw.Close()
                other = buf.Bytes()
            } else {
                var buf bytes.Buffer
                gz := gzip.NewWriter(&buf)
                tw := tar.NewWriter(gz)
                tw.WriteHeader(&tar.Header{Name: "README.md", Mode: 0644, Size: 6})
                tw.Write([]byte("readme"))
                tw.Close()
                gz.Close()
                other = buf.Bytes()
            }
            fake, err := runDownload(t, format, other, false)
            if err == nil || !strings.Contains(err.Error(), "not found in archive") {
                t.Fatalf("got %v; want a not-found error", err)
            }
            if fake.replaced != nil {
                t.Fatal("binary was replaced")
            }
            assertTempDirEmpty(t, tempDir)
        })

        t.Run(format+" connection drops mid-download", func(t *testing.T) {
            tempDir := isolateTempDir(t)
            fake, err := runDownload(t, format, buildArchive(t, format, testBinaryBytes), true)
            if err == nil || !strings.Contains(err.Error(), "download") {
                t.Fatalf("got %v; want a download error", err)
            }
            if fake.replaced != nil {
                t.Fatal("binary was replaced")
            }
            assertTempDirEmpty(t, tempDir)
        })
    }
}

// --- checksums.txt parsing ---

func TestParseChecksums(t *testing.T) {
    const name = "mail-send_1.1.0_linux_amd64.tar.gz"
    digest := strings.Repeat("0f", 32)
    other := strings.Repeat("1e", 32)

    tests := []struct {
        label   string
        body    string
        want    string // expected hex digest; "" means an error is expected
        errText string
    }{
        {"plain entry", digest + "  " + name + "\n", digest, ""},
        {"uppercase hex and binary-mode marker", strings.ToUpper(digest) + " *" + name + "\n", digest, ""},
        {"windows line endings", other + "  other.zip\r\n" + digest + "  " + name + "\r\n", digest, ""},
        {"repeated identical entry", digest + "  " + name + "\n" + digest + "  " + name + "\n", digest, ""},
        {"name is only a prefix", digest + "  " + name + ".sig\n", "", "no entry"},
        {"empty file", "", "", "no entry"},
        {"short digest", "0f0f  " + name + "\n", "", "malformed entry"},
        {"not hex", strings.Repeat("zz", 32) + "  " + name + "\n", "", "malformed entry"},
        {"conflicting entries", digest + "  " + name + "\n" + other + "  " + name + "\n", "", "conflicting entries"},
    }
    for _, tc := range tests {
        t.Run(tc.label, func(t *testing.T) {
            got, err := parseChecksums([]byte(tc.body), name)
            if tc.want == "" {
                if err == nil || !strings.Contains(err.Error(), tc.errText) {
                    t.Fatalf("got %x, %v; want error containing %q", got, err, tc.errText)
                }
                return
            }
            if err != nil {
                t.Fatalf("unexpected error: %v", err)
            }
            if hex.EncodeToString(got) != tc.want {
                t.Fatalf("got %x, want %s", got, tc.want)
            }
        })
    }
}
