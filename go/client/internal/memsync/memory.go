// Package memsync implements the three sync phases: memory file sync,
// conversation log upload, and note directory sync. Each phase
// communicates with the memory API via the api.Client.
package memsync

import (
    "crypto/md5"
    "errors"
    "fmt"
    "io/fs"
    "os"
    "path/filepath"
    "strings"
    "time"

    "github.com/jeffdafoe/llm-memory-api/go/client/internal/api"
)

// MemorySync runs Phase 1: bidirectional sync of memory/*.md files.
// Sends the local file list to the server, which returns pull/push/unchanged
// actions. Pulls overwrite local files; pushes update remote. Timestamps
// are aligned after each operation so future syncs see them as equal.
// Returns the conversation retention_days from the server response
// (used by Phase 2 to decide whether to sync conversations).
//
// pruneRemote makes the local directory authoritative for existence: a remote
// note with no local file is soft-deleted rather than pulled back down, so a
// memory consolidation that retires files propagates without a manual
// delete_note per slug. The server performs the deletion (it owns the
// namespace and slug prefix) and reports it back as a "prune" action.
func MemorySyncWithConvConfig(client *api.Client, projectDir string, pruneRemote bool) (int, error) {
    // Ensure the project directory exists. The memory folder in it is made
    // and opened by openMemoryDir below, not by path.
    if err := os.MkdirAll(projectDir, 0755); err != nil {
        return 0, fmt.Errorf("create project dir: %w", err)
    }

    // Marked before the scan, not after: the server treats a remote note
    // updated later than this as a concurrent session's creation and pulls it
    // instead of pruning. Taking the mark first keeps that window conservative.
    // We send the server how long ago this was rather than when it was — the
    // elapsed time is the gap between two readings of one clock (monotonic, so
    // it also survives a wall-clock adjustment mid-run), which lets the server
    // place the cutoff on its own clock instead of trusting ours.
    scanStart := time.Now()

    // All reads and writes go through an os.Root for the memory folder. A
    // Root refuses a name that leads out of the folder, so a link or junction
    // in it (for example memory/x.md pointing at ~/.ssh/id_rsa) is never read
    // and pushed, and a pull never writes through one. openMemoryDir also
    // refuses a memory folder that is itself a link or junction.
    root, err := openMemoryDir(projectDir)
    if err != nil {
        return 0, fmt.Errorf("open memory dir: %w", err)
    }
    defer root.Close()

    // Scan local .md files
    opened, err := root.Open(".")
    if err != nil {
        return 0, fmt.Errorf("read memory dir: %w", err)
    }
    entries, err := opened.ReadDir(-1)
    opened.Close()
    if err != nil {
        return 0, fmt.Errorf("read memory dir: %w", err)
    }

    var localFiles []memoryFile
    for _, entry := range entries {
        // Only regular files: a link, also one inside the folder, could
        // lead to a file that is not a note.
        if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".md") {
            continue
        }
        info, err := entry.Info()
        if err != nil {
            continue
        }
        content, err := root.ReadFile(entry.Name())
        if err != nil {
            continue
        }
        localFiles = append(localFiles, memoryFile{
            Filename: entry.Name(),
            Content:  string(content),
            Mtime:    info.ModTime().UTC().Format(time.RFC3339Nano),
        })
    }

    // Call sync endpoint
    var result memorySyncResponse
    memory := memoryPayload{Files: localFiles}
    if pruneRemote {
        scanAgeMs := time.Since(scanStart).Milliseconds()
        memory.Prune = true
        memory.ScanAgeMs = &scanAgeMs
    }
    err = client.Post("/agent/memory/sync", memorySyncRequest{
        Memory:        memory,
        Conversations: map[string]interface{}{},
    }, &result)
    if err != nil {
        return 0, fmt.Errorf("memory sync request: %w", err)
    }

    // Process actions
    pulled := 0
    pushed := 0
    unchanged := 0
    skipped := 0
    pruned := 0

    for _, action := range result.Memory.Actions {
        // Prune is settled server-side and touches nothing locally, so it is
        // handled before the filename guard — that guard exists to stop a
        // server-supplied name from steering a local write, and there is no
        // write here. Checking it first would report an already-completed
        // deletion as "skipped" for any slug the server derives to a non-.md
        // filename.
        if action.Action == "prune" {
            fmt.Printf("  PRUNE (remote deleted) %s\n", action.Filename)
            pruned++
            continue
        }

        if !isSafeFilename(action.Filename) || !strings.HasSuffix(action.Filename, ".md") {
            fmt.Fprintf(os.Stderr, "  SKIP unsafe filename from server: %s\n", action.Filename)
            skipped++
            continue
        }

        switch action.Action {
        case "pull":
            if err := root.WriteFile(action.Filename, []byte(action.Content), 0644); err != nil {
                fmt.Fprintf(os.Stderr, "  PULL ERROR %s: %s\n", action.Filename, err)
                continue
            }
            if action.RemoteUpdatedAt != "" {
                setMtimeIn(root, action.Filename, action.RemoteUpdatedAt)
            }
            fmt.Printf("  PULL %s\n", action.Filename)
            pulled++

        case "push":
            if action.RemoteUpdatedAt != "" {
                setMtimeIn(root, action.Filename, action.RemoteUpdatedAt)
            }
            fmt.Printf("  PUSH %s\n", action.Filename)
            pushed++

        default:
            unchanged++
        }
    }

    summary := fmt.Sprintf("Memory sync complete: %d pulled, %d pushed, %d unchanged", pulled, pushed, unchanged)
    if pruned > 0 {
        summary += fmt.Sprintf(", %d pruned", pruned)
    }
    if skipped > 0 {
        summary += fmt.Sprintf(", %d skipped (unsafe filenames)", skipped)
    }
    fmt.Println(summary)

    // Return conversation retention config for Phase 2
    retentionDays := 0
    if result.Conversations != nil {
        retentionDays = result.Conversations.RetentionDays
    }

    return retentionDays, nil
}

// --- Types for the /agent/memory/sync endpoint ---

type memoryFile struct {
    Filename string `json:"filename"`
    Content  string `json:"content"`
    Mtime    string `json:"mtime"`
}

type memoryPayload struct {
    Files []memoryFile `json:"files"`
    // Omitted entirely unless --prune-remote is set, so an older server that
    // doesn't know the field sees exactly the request it saw before.
    Prune bool `json:"prune,omitempty"`
    // Milliseconds between the local directory scan and this request. A
    // pointer, not a plain int64: a scan fast enough to round to 0 ms is the
    // ordinary case, and omitempty on a value type would drop exactly that
    // field and fail the server's prune validation. Nil omits it entirely,
    // which is what an unflagged run needs.
    ScanAgeMs *int64 `json:"scan_age_ms,omitempty"`
}

type memorySyncRequest struct {
    Memory        memoryPayload          `json:"memory"`
    Conversations map[string]interface{} `json:"conversations"`
}

type memoryAction struct {
    Filename        string `json:"filename"`
    Action          string `json:"action"`
    Content         string `json:"content,omitempty"`
    RemoteUpdatedAt string `json:"remote_updated_at,omitempty"`
}

type memorySyncResponse struct {
    Memory struct {
        Actions []memoryAction `json:"actions"`
    } `json:"memory"`
    Conversations *conversationConfig `json:"conversations,omitempty"`
}

type conversationConfig struct {
    RetentionDays int      `json:"retention_days,omitempty"`
    Missing       []string `json:"missing,omitempty"`
    Stale         []string `json:"stale,omitempty"`
    Uploaded      int      `json:"uploaded,omitempty"`
    UploadErrors  []struct {
        SessionID string `json:"session_id"`
        Error     string `json:"error"`
    } `json:"upload_errors,omitempty"`
}

// --- Helpers ---

// openMemoryDir opens the memory folder of the project directory, creating it
// when it is missing. The folder is opened through a Root for the project
// directory, not by path, and must be a real directory: a link or junction
// named memory (for example one pointing at ~/.ssh) is refused, so sync
// never reads or writes the .md files of the folder it leads to.
func openMemoryDir(projectDir string) (*os.Root, error) {
    project, err := os.OpenRoot(projectDir)
    if err != nil {
        return nil, err
    }
    defer project.Close()

    if err := project.Mkdir("memory", 0755); err != nil && !errors.Is(err, fs.ErrExist) {
        return nil, err
    }
    // Lstat does not follow a link. Type() keeps every type bit, so a symlink
    // (ModeSymlink) and a Windows junction (ModeDir with ModeIrregular) both
    // differ from a plain ModeDir.
    checked, err := project.Lstat("memory")
    if err != nil {
        return nil, err
    }
    if checked.Mode().Type() != fs.ModeDir {
        return nil, errors.New(filepath.Join(projectDir, "memory") + " is not a plain directory (a link or junction is refused)")
    }

    root, err := project.OpenRoot("memory")
    if err != nil {
        return nil, err
    }
    // The name could be swapped for a link between the Lstat and the open.
    // SameFile compares file identity, so this refuses whatever the open
    // reached if it is not the directory that was checked.
    opened, err := root.Stat(".")
    if err != nil || !os.SameFile(checked, opened) {
        root.Close()
        return nil, errors.New(filepath.Join(projectDir, "memory") + " changed while it was opened")
    }
    return root, nil
}

// isSafeFilename rejects filenames that could escape the local directory.
// Must be a flat basename: no slashes, no traversal, no leading dots.
func isSafeFilename(name string) bool {
    if name == "" {
        return false
    }
    if strings.Contains(name, "/") || strings.Contains(name, "\\") {
        return false
    }
    if name == "." || name == ".." {
        return false
    }
    if strings.HasPrefix(name, ".") {
        return false
    }
    return true
}

// setMtimeIn parses an ISO timestamp and sets the modification time of a
// file in an opened folder.
func setMtimeIn(root *os.Root, name string, timestamp string) {
    if t, ok := parseMtime(timestamp); ok {
        _ = root.Chtimes(name, t, t)
    }
}

func parseMtime(timestamp string) (time.Time, bool) {
    t, err := time.Parse(time.RFC3339Nano, timestamp)
    if err != nil {
        // Try alternate formats the server might return
        t, err = time.Parse("2006-01-02T15:04:05.000Z", timestamp)
    }
    return t, err == nil
}

// MD5Hash returns the hex MD5 digest of a string, matching Postgres MD5(content).
func MD5Hash(s string) string {
    h := md5.Sum([]byte(s))
    return fmt.Sprintf("%x", h)
}
