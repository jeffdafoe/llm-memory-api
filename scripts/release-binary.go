//go:build ignore

// release-binary.go copies the tool's binary out of a release archive, for
// scripts/sign-release.sh, which compares it with a local build.
//
//	go run scripts/release-binary.go <archive> <tool> <output file>
//
// <archive> is a .zip or .tar.gz. The entry taken is the one the self-update
// installs: base name <tool> or <tool>.exe (go/client/internal/selfupdate,
// extractFromZip and extractFromTarGz). The self-update takes the first
// such entry, so an archive with more than one is refused here: the binary
// compared must be the binary installed. The base name is taken after both
// "/" and "\", the stricter of the Unix and Windows readings.
//
// The "ignore" build constraint keeps this file out of every package; `go
// run` with the file name still builds it. It uses only the standard library.
package main

import (
    "archive/tar"
    "archive/zip"
    "compress/gzip"
    "fmt"
    "io"
    "os"
    "strings"
)

func main() {
    if len(os.Args) != 4 {
        fmt.Fprintln(os.Stderr, "usage: go run release-binary.go <archive> <tool> <output file>")
        os.Exit(2)
    }
    archivePath, tool, outPath := os.Args[1], os.Args[2], os.Args[3]
    data, err := extract(archivePath, tool)
    if err != nil {
        fmt.Fprintf(os.Stderr, "%s: %v\n", archivePath, err)
        os.Exit(1)
    }
    if err := os.WriteFile(outPath, data, 0o644); err != nil {
        fmt.Fprintln(os.Stderr, err)
        os.Exit(1)
    }
}

// isBinary reports whether an archive entry name is the tool's binary.
func isBinary(name, tool string) bool {
    if i := strings.LastIndexAny(name, `/\`); i >= 0 {
        name = name[i+1:]
    }
    return name == tool || name == tool+".exe"
}

func extract(archivePath, tool string) ([]byte, error) {
    var found [][]byte
    switch {
    case strings.HasSuffix(archivePath, ".zip"):
        zr, err := zip.OpenReader(archivePath)
        if err != nil {
            return nil, err
        }
        defer zr.Close()
        for _, f := range zr.File {
            if !isBinary(f.Name, tool) {
                continue
            }
            rc, err := f.Open()
            if err != nil {
                return nil, err
            }
            data, err := io.ReadAll(rc)
            rc.Close()
            if err != nil {
                return nil, err
            }
            found = append(found, data)
        }
    case strings.HasSuffix(archivePath, ".tar.gz"):
        file, err := os.Open(archivePath)
        if err != nil {
            return nil, err
        }
        defer file.Close()
        gz, err := gzip.NewReader(file)
        if err != nil {
            return nil, err
        }
        tr := tar.NewReader(gz)
        for {
            header, err := tr.Next()
            if err == io.EOF {
                break
            }
            if err != nil {
                return nil, err
            }
            if !isBinary(header.Name, tool) {
                continue
            }
            data, err := io.ReadAll(tr)
            if err != nil {
                return nil, err
            }
            found = append(found, data)
        }
    default:
        return nil, fmt.Errorf("not a .zip or .tar.gz")
    }
    if len(found) != 1 {
        return nil, fmt.Errorf("has %d entries named %s or %s.exe; want exactly 1", len(found), tool, tool)
    }
    return found[0], nil
}
