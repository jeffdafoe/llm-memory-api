// Command release-archive checks a client release archive and copies the
// tool's binary out of it, for scripts/sign-release.sh, which then compares
// the binary with its own build of the tagged commit.
//
//	release-archive <archive> <tool> <source dir> <output file>
//
// <archive> is a .zip or .tar.gz as goreleaser writes them (.goreleaser.yml,
// archives): three regular files at the top level, the binary (<tool> or
// <tool>.exe), README.md and LICENSE. The signature covers the whole
// archive, so every member is checked, not only the binary:
//   - every member is a regular file (no directory, link or device) whose
//     name has no "/" or "\", so the self-update's filepath.Base lookup
//     (go/client/internal/selfupdate, extractFromZip and extractFromTarGz)
//     sees each name as it is, on any OS;
//   - no name appears twice;
//   - exactly one member is the binary: the one the self-update installs;
//   - README.md and LICENSE, when present, are byte-identical to those
//     files in <source dir>, the tagged commit's checkout;
//   - nothing else is in the archive.
//
// Any other archive is refused (exit status 1), and nothing is written.
// It uses only the standard library.
package main

import (
    "archive/tar"
    "archive/zip"
    "bytes"
    "compress/gzip"
    "errors"
    "fmt"
    "io"
    "os"
    "path/filepath"
    "strings"
)

// sourceFiles are the members goreleaser copies from the repository root.
var sourceFiles = []string{"README.md", "LICENSE"}

func main() {
    if len(os.Args) != 5 {
        fmt.Fprintln(os.Stderr, "usage: release-archive <archive> <tool> <source dir> <output file>")
        os.Exit(2)
    }
    archivePath, tool, sourceDir, outPath := os.Args[1], os.Args[2], os.Args[3], os.Args[4]
    binary, err := checkArchive(archivePath, tool, sourceDir)
    if err != nil {
        fmt.Fprintf(os.Stderr, "%s: %v\n", filepath.Base(archivePath), err)
        os.Exit(1)
    }
    if err := os.WriteFile(outPath, binary, 0o644); err != nil {
        fmt.Fprintln(os.Stderr, err)
        os.Exit(1)
    }
}

// member is one archive entry: its name, whether it is a regular file,
// and its contents (read only for regular files).
type member struct {
    name    string
    regular bool
    data    []byte
}

// checkArchive applies the rules above and returns the binary's bytes.
func checkArchive(archivePath, tool, sourceDir string) ([]byte, error) {
    var members []member
    var err error
    switch {
    case strings.HasSuffix(archivePath, ".zip"):
        members, err = readZip(archivePath)
    case strings.HasSuffix(archivePath, ".tar.gz"):
        members, err = readTarGz(archivePath)
    default:
        return nil, errors.New("not a .zip or .tar.gz")
    }
    if err != nil {
        return nil, err
    }
    return checkMembers(members, tool, sourceDir)
}

func checkMembers(members []member, tool, sourceDir string) ([]byte, error) {
    // Build each source file's path from its fixed name, so no member name
    // ever reaches a file system call: a member only looks its path up. The
    // name checks below already rule out a path, but CodeQL's go/zipslip
    // query does not count an equality test as a sanitizer.
    sourcePaths := map[string]string{}
    for _, name := range sourceFiles {
        sourcePaths[name] = filepath.Join(sourceDir, name)
    }

    seen := map[string]bool{}
    var binary []byte
    binaries := 0
    for _, m := range members {
        if m.name == "" || m.name == "." || m.name == ".." || strings.ContainsAny(m.name, `/\`) {
            return nil, fmt.Errorf("member %q is not a plain top-level file name", m.name)
        }
        if !m.regular {
            return nil, fmt.Errorf("member %q is not a regular file", m.name)
        }
        if seen[m.name] {
            return nil, fmt.Errorf("member %q appears more than once", m.name)
        }
        seen[m.name] = true

        sourcePath, isSourceFile := sourcePaths[m.name]
        switch {
        case m.name == tool || m.name == tool+".exe":
            binaries++
            binary = m.data
        case isSourceFile:
            want, err := os.ReadFile(sourcePath)
            if err != nil {
                return nil, fmt.Errorf("member %s: %w", m.name, err)
            }
            if !bytes.Equal(m.data, want) {
                return nil, fmt.Errorf("member %s differs from %s at the tagged commit", m.name, m.name)
            }
        default:
            return nil, fmt.Errorf("member %q is not %s, %s.exe, %s", m.name, tool, tool, strings.Join(sourceFiles, " or "))
        }
    }
    if binaries != 1 {
        return nil, fmt.Errorf("has %d members named %s or %s.exe; want exactly 1", binaries, tool, tool)
    }
    return binary, nil
}

func readZip(path string) ([]member, error) {
    zr, err := zip.OpenReader(path)
    if err != nil {
        return nil, err
    }
    defer zr.Close()
    var members []member
    for _, f := range zr.File {
        // Mode() reads the Unix or MS-DOS attributes the archiver stored;
        // a directory or symlink entry is not Regular.
        m := member{name: f.Name, regular: f.Mode().IsRegular()}
        if m.regular {
            rc, err := f.Open()
            if err != nil {
                return nil, err
            }
            m.data, err = io.ReadAll(rc)
            rc.Close()
            if err != nil {
                return nil, err
            }
        }
        members = append(members, m)
    }
    return members, nil
}

func readTarGz(path string) ([]member, error) {
    file, err := os.Open(path)
    if err != nil {
        return nil, err
    }
    defer file.Close()
    gz, err := gzip.NewReader(file)
    if err != nil {
        return nil, err
    }
    tr := tar.NewReader(gz)
    var members []member
    for {
        header, err := tr.Next()
        if err == io.EOF {
            break
        }
        if err != nil {
            return nil, err
        }
        m := member{name: header.Name, regular: header.Typeflag == tar.TypeReg}
        if m.regular {
            if m.data, err = io.ReadAll(tr); err != nil {
                return nil, err
            }
        }
        members = append(members, m)
    }
    return members, nil
}
