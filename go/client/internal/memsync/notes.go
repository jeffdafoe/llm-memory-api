package memsync

import (
    "errors"
    "fmt"
    "os"
    "path/filepath"
    "regexp"
    "strings"
    "time"

    "github.com/jeffdafoe/llm-memory-api/go/client/internal/api"
)

// NoteSync runs Phase 3: sync configured note slug/prefix mappings to
// local directories. Fetches mappings from the server, then for each
// mapping either syncs a single note or recursively syncs all notes
// under a prefix. Uses the same timestamp+hash comparison as Phase 1.
//
// allowedDirs is sync_dirs from .agent.json. A mapping is used only when its
// folder is inside one of them; with none, every mapping is refused.
func NoteSync(client *api.Client, allowedDirs []string) error {
    var mappingsResult syncMappingsResponse
    if err := client.Post("/agent/sync-mappings", map[string]interface{}{}, &mappingsResult); err != nil {
        // Non-fatal — don't block other sync phases
        fmt.Fprintf(os.Stderr, "Note sync error: %s\n", err)
        return nil
    }

    if len(mappingsResult.Mappings) == 0 {
        return nil
    }

    excludeSlugs := make(map[string]bool)
    for _, s := range mappingsResult.ExcludeSlugs {
        excludeSlugs[s] = true
    }

    totalPulled := 0
    totalPushed := 0
    totalUnchanged := 0
    totalDeleted := 0

    for _, mapping := range mappingsResult.Mappings {
        slugPrefix := mapping.Slug
        namespace := mapping.Namespace

        localDir, err := openSyncDir(mapping.LocalPath, allowedDirs)
        if err != nil {
            fmt.Fprintf(os.Stderr, "  NOTE SYNC REFUSED %s:%s → %q: %s\n", namespace, slugPrefix, mapping.LocalPath, err)
            continue
        }

        // Prefix mapping ends with '/' or is empty; otherwise it's a single note
        isPrefix := slugPrefix == "" || strings.HasSuffix(slugPrefix, "/")

        if !isPrefix {
            // Check if the slug's last segment is excluded
            lastSegment := lastSlugSegment(slugPrefix)
            if excludeSlugs[lastSegment] {
                localDir.Close()
                continue
            }
            result := syncSingleNote(client, namespace, slugPrefix, localDir)
            totalPulled += result.pulled
            totalPushed += result.pushed
            totalUnchanged += result.unchanged
        } else {
            result := syncNotePrefix(client, namespace, slugPrefix, localDir, excludeSlugs)
            totalPulled += result.pulled
            totalPushed += result.pushed
            totalUnchanged += result.unchanged
            totalDeleted += result.deleted
        }
        localDir.Close()
    }

    if totalPulled > 0 || totalPushed > 0 || totalDeleted > 0 {
        summary := fmt.Sprintf("Note sync: %d pulled, %d pushed, %d unchanged", totalPulled, totalPushed, totalUnchanged)
        if totalDeleted > 0 {
            summary += fmt.Sprintf(", %d deleted", totalDeleted)
        }
        fmt.Println(summary)
    }

    return nil
}

type syncResult struct {
    pulled    int
    pushed    int
    unchanged int
    deleted   int
}

// syncSingleNote syncs one remote note to one local file.
func syncSingleNote(client *api.Client, namespace string, slug string, localDir *os.Root) syncResult {
    var result syncResult

    // Derive filename from the slug's last segment
    baseName := noteFileName(lastSlugSegment(slug))
    filePath, pathErr := safeName(baseName)
    if pathErr != nil {
        fmt.Fprintf(os.Stderr, "  SKIP unsafe path from slug %s: %s\n", slug, pathErr)
        return result
    }

    // Try to read the remote note
    var remoteNote *noteDocument
    var readResp noteDocument
    err := client.Post("/documents/read", map[string]string{
        "namespace": namespace,
        "slug":      slug,
    }, &readResp)
    if err != nil {
        if !api.IsNotFound(err) {
            fmt.Fprintf(os.Stderr, "  NOTE SYNC ERROR reading %s: %s\n", slug, err)
            return result
        }
        // 404 = doesn't exist remotely
    } else {
        remoteNote = &readResp
    }

    _, localErr := localDir.Stat(filePath)
    localExists := localErr == nil

    if remoteNote != nil && !localExists {
        // Pull: remote exists, local doesn't
        if err := localDir.WriteFile(filePath, []byte(remoteNote.Content), 0644); err != nil {
            fmt.Fprintf(os.Stderr, "  NOTE SYNC ERROR writing %s: %s\n", shown(localDir, filePath), err)
            return result
        }
        if remoteNote.UpdatedAt != "" {
            setMtimeIn(localDir, filePath, remoteNote.UpdatedAt)
        }
        fmt.Printf("  PULL %s → %s\n", slug, shown(localDir, filePath))
        result.pulled++
    } else if remoteNote == nil && localExists {
        // Push: local exists, remote doesn't
        content, err := localDir.ReadFile(filePath)
        if err != nil {
            return result
        }
        title := extractSyncTitle(string(content), baseName)
        var doc noteDocument
        // upsert:true — sync clients overwrite by design. Without this, the
        // server returns 409 DUPLICATE_SLUG if a row appeared at this slug
        // between the read above and this push (race) or for any other reason.
        err = client.Post("/documents/save", map[string]interface{}{
            "namespace": namespace,
            "slug":      slug,
            "title":     title,
            "content":   string(content),
            "upsert":    true,
        }, &doc)
        if err != nil {
            fmt.Fprintf(os.Stderr, "  NOTE SYNC ERROR saving %s: %s\n", slug, err)
            return result
        }
        if doc.UpdatedAt != "" {
            setMtimeIn(localDir, filePath, doc.UpdatedAt)
        }
        fmt.Printf("  PUSH %s ← %s\n", slug, shown(localDir, filePath))
        result.pushed++
    } else if remoteNote != nil && localExists {
        // Both exist — compare timestamps, then hashes
        info, err := localDir.Stat(filePath)
        if err != nil {
            return result
        }
        remoteTime := parseTimestamp(remoteNote.UpdatedAt)
        localTime := info.ModTime()

        // If remote timestamp is present but unparseable, skip — don't risk
        // a wrong push/pull decision based on a zero-value time.
        if remoteNote.UpdatedAt != "" && remoteTime.IsZero() {
            fmt.Fprintf(os.Stderr, "  SKIP %s: unparseable remote timestamp %q\n", slug, remoteNote.UpdatedAt)
            return result
        }

        if remoteTime.Equal(localTime) {
            result.unchanged++
        } else {
            localContent, err := localDir.ReadFile(filePath)
            if err != nil {
                return result
            }
            localHash := MD5Hash(string(localContent))
            remoteHash := MD5Hash(remoteNote.Content)

            if localHash == remoteHash {
                // Content identical — realign mtime
                setMtimeIn(localDir, filePath, remoteNote.UpdatedAt)
                result.unchanged++
            } else if remoteTime.After(localTime) {
                if err := localDir.WriteFile(filePath, []byte(remoteNote.Content), 0644); err != nil {
                    return result
                }
                setMtimeIn(localDir, filePath, remoteNote.UpdatedAt)
                fmt.Printf("  PULL %s → %s\n", slug, shown(localDir, filePath))
                result.pulled++
            } else {
                title := extractSyncTitle(string(localContent), baseName)
                var doc noteDocument
                // upsert:true — local copy wins when local is newer than remote.
                err = client.Post("/documents/save", map[string]interface{}{
                    "namespace": namespace,
                    "slug":      slug,
                    "title":     title,
                    "content":   string(localContent),
                    "upsert":    true,
                }, &doc)
                if err != nil {
                    fmt.Fprintf(os.Stderr, "  NOTE SYNC ERROR saving %s: %s\n", slug, err)
                    return result
                }
                if doc.UpdatedAt != "" {
                    setMtimeIn(localDir, filePath, doc.UpdatedAt)
                }
                fmt.Printf("  PUSH %s ← %s\n", slug, shown(localDir, filePath))
                result.pushed++
            }
        }
    }

    return result
}

// syncNotePrefix syncs all notes under a slug prefix to files in a local directory.
func syncNotePrefix(client *api.Client, namespace string, prefix string, localDir *os.Root, excludeSlugs map[string]bool) syncResult {
    var result syncResult

    // List remote notes under the prefix, including soft-deleted
    var listResp struct {
        Notes []noteListEntry `json:"notes"`
    }
    err := client.Post("/documents/list", map[string]interface{}{
        "namespace":       namespace,
        "prefix":          prefix,
        "limit":           500,
        "include_deleted": true,
    }, &listResp)
    if err != nil {
        fmt.Fprintf(os.Stderr, "  NOTE SYNC ERROR listing %s: %s\n", prefix, err)
        return result
    }

    // Build remote map: relative path → note metadata
    remoteByRelPath := make(map[string]*noteListEntry)
    deletedRelPaths := make(map[string]bool)

    for i, note := range listResp.Notes {
        if !strings.HasPrefix(note.Slug, prefix) {
            continue
        }
        lastSeg := lastSlugSegment(note.Slug)
        if excludeSlugs[lastSeg] {
            continue
        }
        relPath := noteFileName(note.Slug[len(prefix):])
        if note.DeletedAt != "" {
            deletedRelPaths[relPath] = true
        } else {
            remoteByRelPath[relPath] = &listResp.Notes[i]
        }
    }

    // Scan local directory recursively
    localByRelPath := make(map[string]*localFile)
    scanDir(localDir, ".", "", localByRelPath, excludeSlugs)

    // Merge all known relative paths
    allRelPaths := make(map[string]bool)
    for k := range remoteByRelPath {
        allRelPaths[k] = true
    }
    for k := range localByRelPath {
        allRelPaths[k] = true
    }

    for relPath := range allRelPaths {
        remote := remoteByRelPath[relPath]
        local := localByRelPath[relPath]

        // Derive slug from relative path
        slugSuffix := relPath
        if strings.HasSuffix(slugSuffix, ".md") {
            slugSuffix = slugSuffix[:len(slugSuffix)-3]
        }
        slug := prefix + slugSuffix
        localPath := ""
        if local != nil {
            localPath = local.name
        } else {
            var pathErr error
            localPath, pathErr = safeName(relPath)
            if pathErr != nil {
                fmt.Fprintf(os.Stderr, "  SKIP unsafe path from slug %s: %s\n", slug, pathErr)
                continue
            }
        }

        if remote != nil && local == nil {
            // Pull: exists remotely but not locally
            var fullNote noteDocument
            err := client.Post("/documents/read", map[string]string{
                "namespace": namespace,
                "slug":      remote.Slug,
            }, &fullNote)
            if err != nil {
                fmt.Fprintf(os.Stderr, "  NOTE SYNC ERROR reading %s: %s\n", remote.Slug, err)
                continue
            }
            if err := localDir.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
                fmt.Fprintf(os.Stderr, "  NOTE SYNC ERROR writing %s: %s\n", shown(localDir, localPath), err)
                continue
            }
            if err := localDir.WriteFile(localPath, []byte(fullNote.Content), 0644); err != nil {
                fmt.Fprintf(os.Stderr, "  NOTE SYNC ERROR writing %s: %s\n", shown(localDir, localPath), err)
                continue
            }
            if fullNote.UpdatedAt != "" {
                setMtimeIn(localDir, localPath, fullNote.UpdatedAt)
            }
            fmt.Printf("  PULL %s → %s\n", slug, shown(localDir, localPath))
            result.pulled++

        } else if remote == nil && local != nil {
            if deletedRelPaths[relPath] {
                // Deleted remotely — propagate
                _ = localDir.Remove(local.name)
                fmt.Printf("  DELETE (remote deleted) %s\n", shown(localDir, local.name))
                result.deleted++
            } else {
                // Push: local exists, remote never existed
                title := extractSyncTitle(local.content, relPath)
                var doc noteDocument
                // upsert:true — sync clients overwrite by design (covers race
                // where another writer created the slug between list and push).
                err := client.Post("/documents/save", map[string]interface{}{
                    "namespace": namespace,
                    "slug":      slug,
                    "title":     title,
                    "content":   local.content,
                    "upsert":    true,
                }, &doc)
                if err != nil {
                    fmt.Fprintf(os.Stderr, "  NOTE SYNC ERROR saving %s: %s\n", slug, err)
                    continue
                }
                if doc.UpdatedAt != "" {
                    setMtimeIn(localDir, local.name, doc.UpdatedAt)
                }
                fmt.Printf("  PUSH %s ← %s\n", slug, shown(localDir, local.name))
                result.pushed++
            }

        } else if remote != nil && local != nil {
            // Both exist — compare timestamps, then hashes
            remoteTime := parseTimestamp(remote.UpdatedAt)
            localTime := local.mtime

            // If remote timestamp is present but unparseable, skip
            if remote.UpdatedAt != "" && remoteTime.IsZero() {
                fmt.Fprintf(os.Stderr, "  SKIP %s: unparseable remote timestamp %q\n", slug, remote.UpdatedAt)
                continue
            }

            if remoteTime.Equal(localTime) {
                result.unchanged++
            } else {
                localHash := MD5Hash(local.content)
                remoteHash := remote.ContentHash

                if remoteHash != "" && localHash == remoteHash {
                    // Content identical — realign mtime
                    setMtimeIn(localDir, local.name, remote.UpdatedAt)
                    result.unchanged++
                } else if remoteTime.After(localTime) {
                    var fullNote noteDocument
                    err := client.Post("/documents/read", map[string]string{
                        "namespace": namespace,
                        "slug":      remote.Slug,
                    }, &fullNote)
                    if err != nil {
                        fmt.Fprintf(os.Stderr, "  NOTE SYNC ERROR reading %s: %s\n", remote.Slug, err)
                        continue
                    }
                    if err := localDir.WriteFile(local.name, []byte(fullNote.Content), 0644); err != nil {
                        continue
                    }
                    if fullNote.UpdatedAt != "" {
                        setMtimeIn(localDir, local.name, fullNote.UpdatedAt)
                    }
                    fmt.Printf("  PULL %s → %s\n", slug, shown(localDir, local.name))
                    result.pulled++
                } else {
                    title := extractSyncTitle(local.content, relPath)
                    var doc noteDocument
                    // upsert:true — local copy wins when local is newer than remote.
                    err := client.Post("/documents/save", map[string]interface{}{
                        "namespace": namespace,
                        "slug":      slug,
                        "title":     title,
                        "content":   local.content,
                        "upsert":    true,
                    }, &doc)
                    if err != nil {
                        fmt.Fprintf(os.Stderr, "  NOTE SYNC ERROR saving %s: %s\n", slug, err)
                        continue
                    }
                    if doc.UpdatedAt != "" {
                        setMtimeIn(localDir, local.name, doc.UpdatedAt)
                    }
                    fmt.Printf("  PUSH %s ← %s\n", slug, shown(localDir, local.name))
                    result.pushed++
                }
            }
        }
    }

    return result
}

// --- Local directory scanning ---

type localFile struct {
    name    string // in the mapping's folder
    content string
    mtime   time.Time
}

// scanDir collects the .md files under dir. Only notes are synced: any other
// file in a mapped folder (a key, a .env, a build output) is never read, so a
// mapping set on the server cannot push it up as a note. A link is skipped
// too, also one named .md, as it could lead to any other file in the folder.
func scanDir(root *os.Root, dir string, relBase string, result map[string]*localFile, excludeSlugs map[string]bool) {
    opened, err := root.Open(dir)
    if err != nil {
        return
    }
    entries, err := opened.ReadDir(-1)
    opened.Close()
    if err != nil {
        return
    }
    for _, entry := range entries {
        if strings.HasPrefix(entry.Name(), ".") {
            continue
        }
        // Skip files whose base name (minus extension) matches an excluded slug
        baseName := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
        if excludeSlugs[baseName] {
            continue
        }

        name := filepath.Join(dir, entry.Name())
        relPath := entry.Name()
        if relBase != "" {
            relPath = relBase + "/" + entry.Name()
        }

        if entry.IsDir() {
            scanDir(root, name, relPath, result, excludeSlugs)
        } else if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".md") {
            info, err := entry.Info()
            if err != nil {
                continue
            }
            content, err := root.ReadFile(name)
            if err != nil {
                continue
            }
            result[relPath] = &localFile{
                name:    name,
                content: string(content),
                mtime:   info.ModTime(),
            }
        }
    }
}

// --- Types ---

type syncMappingsResponse struct {
    Mappings     []syncMapping `json:"mappings"`
    ExcludeSlugs []string      `json:"exclude_slugs"`
}

type syncMapping struct {
    LocalPath string `json:"local_path"`
    Slug      string `json:"slug"`
    Namespace string `json:"namespace"`
}

type noteDocument struct {
    Slug      string `json:"slug"`
    Content   string `json:"content"`
    UpdatedAt string `json:"updated_at"`
}

type noteListEntry struct {
    Slug        string `json:"slug"`
    UpdatedAt   string `json:"updated_at"`
    ContentHash string `json:"content_hash"`
    DeletedAt   string `json:"deleted_at"`
}

// --- Helpers ---

var frontmatterNameRegex = regexp.MustCompile(`(?s)^---\s*\n.*?name:\s*(.+)\n.*?---`)
var headingRegex = regexp.MustCompile(`(?m)^#\s+(.+)`)

func extractSyncTitle(content string, filename string) string {
    if content != "" {
        if m := frontmatterNameRegex.FindStringSubmatch(content); len(m) > 1 {
            return strings.TrimSpace(m[1])
        }
        if m := headingRegex.FindStringSubmatch(content); len(m) > 1 {
            return strings.TrimSpace(m[1])
        }
    }
    // Fall back to filename without extension and path
    base := filepath.Base(filename)
    base = strings.TrimSuffix(base, ".md")
    base = strings.ReplaceAll(base, "_", " ")
    base = strings.ReplaceAll(base, "-", " ")
    return base
}

// noteFileName is the local file name for a slug, or for the part of it
// under a prefix mapping. It is always the slug plus ".md", also when the
// slug has a dot in it: then every synced file is a .md file, which scanDir
// reads back, and taking off the ".md" gives the slug again.
func noteFileName(slugPart string) string {
    return slugPart + ".md"
}

func lastSlugSegment(slug string) string {
    idx := strings.LastIndex(slug, "/")
    if idx >= 0 {
        return slug[idx+1:]
    }
    return slug
}

// openSyncDir opens the folder of a server mapping, creating it when it is
// missing. The folder must be inside one of the allowed folders, which exist
// already. The path is compared as text first, and then opened through
// os.Root: a Root refuses any name that leads out of its folder, through a
// link or junction too, also when the link is made later. The caller does
// all its reads and writes through the Root it gets.
func openSyncDir(localPath string, allowedDirs []string) (*os.Root, error) {
    if !filepath.IsAbs(localPath) {
        return nil, errors.New("not an absolute path")
    }
    for _, dir := range allowedDirs {
        if !filepath.IsAbs(dir) {
            continue
        }
        rel, err := filepath.Rel(dir, localPath)
        if err != nil || !isPlainLocal(rel) {
            continue
        }
        return openIn(dir, rel)
    }
    return nil, errors.New("not inside a folder listed in sync_dirs in .agent.json")
}

func openIn(dir string, rel string) (*os.Root, error) {
    root, err := os.OpenRoot(dir)
    if err != nil || rel == "." {
        return root, err
    }
    defer root.Close()
    if err := root.MkdirAll(rel, 0755); err != nil {
        return nil, err
    }
    return root.OpenRoot(rel)
}

// isPlainLocal reports whether a relative path stays in its folder and means
// the same on every system. Windows drops dots and spaces at the end of a
// name, so a name that ends in one is refused ("." itself is the folder).
func isPlainLocal(rel string) bool {
    if !filepath.IsLocal(rel) {
        return false
    }
    for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
        if part != "." && strings.TrimRight(part, ". ") != part {
            return false
        }
    }
    return true
}

// safeName turns a name derived from a slug into a file name in the
// mapping's folder. A hidden file or folder (.git) is refused, as scanDir
// skips them.
func safeName(relPath string) (string, error) {
    name := filepath.FromSlash(relPath)
    if !isPlainLocal(name) {
        return "", fmt.Errorf("%q is not a plain file name in the folder", relPath)
    }
    name = filepath.Clean(name)
    for _, part := range strings.Split(filepath.ToSlash(name), "/") {
        if strings.HasPrefix(part, ".") {
            return "", fmt.Errorf("%q is hidden", relPath)
        }
    }
    return name, nil
}

// shown is the full path of a name in the folder, for messages.
func shown(root *os.Root, name string) string {
    return filepath.Join(root.Name(), name)
}
