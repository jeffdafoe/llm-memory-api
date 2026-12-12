package memsync

import (
    "bufio"
    "bytes"
    "encoding/json"
    "fmt"
    "io"
    "os"
    "regexp"
    "strings"
    "time"

    "github.com/jeffdafoe/llm-memory-api/go/client/internal/api"
)

var uuidRegex = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Caps on what conversation sync reads and holds. A session file larger
// than maxSessionFileBytes is skipped (the largest real sessions are around
// 100 MB). A single line longer than maxSessionLineBytes is dropped, with a
// note on stderr: in practice a huge tool result. maxUploadBytes is the
// server's JSON body limit (5 MiB, httpapi.MaxBodyBytes): a session whose
// note would not fit in one upload is refused, both while it is read (so the
// kept messages stay bounded) and, exactly, before it is sent. Variables so
// tests can lower them.
var (
    maxSessionFileBytes int64 = 1 << 30
    maxSessionLineBytes       = 64 << 20
    maxUploadBytes            = 5 << 20
)

// testHookBeforeSessionOpen runs between the check of a session's name and
// its open, so a test can swap the entry in that window.
var testHookBeforeSessionOpen = func(name string) {}

// ConversationSync runs Phase 2: upload Claude Code session logs.
// Scans the project directory for .jsonl files, diffs against the server,
// preprocesses missing sessions into markdown, and uploads them one at a time
// to avoid exceeding nginx body size limits.
func ConversationSync(client *api.Client, projectDir string, agentName string, userName string, retentionDays int) error {
    cutoff := time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour)

    // All reads go through an os.Root for the project folder, as memory sync
    // does (memory.go). A Root refuses a name that leads out of the folder,
    // so a link or junction there (for example <uuid>.jsonl pointing at
    // another project's session or a secret) is never read and uploaded.
    root, err := os.OpenRoot(projectDir)
    if err != nil {
        return fmt.Errorf("open project dir: %w", err)
    }
    defer root.Close()

    // Scan for JSONL session files
    dir, err := root.Open(".")
    if err != nil {
        return fmt.Errorf("read project dir: %w", err)
    }
    entries, err := dir.ReadDir(-1)
    dir.Close()
    if err != nil {
        return fmt.Errorf("read project dir: %w", err)
    }

    // Session info sent to server for diff comparison
    type sessionInfo struct {
        ID       string `json:"id"`
        FileSize int64  `json:"file_size"`
    }

    var candidates []sessionInfo
    // Map lowercase ID to actual filename for case-insensitive matching later
    fileMap := make(map[string]string)

    for _, entry := range entries {
        // Only regular files: a link, also one inside the folder, a FIFO or
        // a device is not a session Claude Code wrote here.
        if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".jsonl") {
            continue
        }
        // Skip subagent sessions
        if strings.HasPrefix(entry.Name(), "agent-") {
            continue
        }

        sessionID := strings.TrimSuffix(entry.Name(), ".jsonl")
        if !uuidRegex.MatchString(strings.ToLower(sessionID)) {
            continue
        }

        info, err := entry.Info()
        if err != nil {
            continue
        }

        // Skip files outside retention window
        if info.ModTime().Before(cutoff) {
            continue
        }

        // Not offered to the server at all, so it is not asked for again on
        // every sync.
        if info.Size() > maxSessionFileBytes {
            fmt.Fprintf(os.Stderr, "  CONV SKIP too large (%d bytes, at most %d): %s\n", info.Size(), maxSessionFileBytes, entry.Name())
            continue
        }

        lowerID := strings.ToLower(sessionID)
        candidates = append(candidates, sessionInfo{ID: lowerID, FileSize: info.Size()})
        fileMap[lowerID] = entry.Name()
    }

    if len(candidates) == 0 {
        fmt.Println("Conversations: no new sessions")
        return nil
    }

    // Ask server which sessions are missing or stale (file grew since last upload)
    var diffResult struct {
        Conversations *conversationConfig `json:"conversations"`
    }
    err = client.Post("/agent/memory/sync", map[string]interface{}{
        "conversations": map[string]interface{}{
            "sessions": candidates,
        },
    }, &diffResult)
    if err != nil {
        return fmt.Errorf("conversation diff request: %w", err)
    }

    if diffResult.Conversations == nil {
        fmt.Println("Conversations: all up to date")
        return nil
    }
    missing := diffResult.Conversations.Missing
    stale := diffResult.Conversations.Stale
    if len(missing) == 0 && len(stale) == 0 {
        fmt.Println("Conversations: all up to date")
        return nil
    }

    // Merge missing + stale into a single upload list
    toUpload := make([]string, 0, len(missing)+len(stale))
    toUpload = append(toUpload, missing...)
    toUpload = append(toUpload, stale...)

    // Preprocess and upload sessions one at a time
    uploaded := 0
    updated := 0
    convErrors := 0
    serverErrors := 0

    staleSet := make(map[string]bool, len(stale))
    for _, id := range stale {
        staleSet[strings.ToLower(id)] = true
    }

    for _, sessionID := range toUpload {
        // Find the local file
        filename, ok := fileMap[strings.ToLower(sessionID)]
        if !ok {
            fmt.Fprintf(os.Stderr, "  CONV SKIP missing file: %s.jsonl\n", sessionID)
            convErrors++
            continue
        }

        messages, fileSize, err := preprocessSession(root, filename, agentName, userName)
        if err != nil {
            fmt.Fprintf(os.Stderr, "  CONV ERROR %s: %s\n", sessionID, err)
            convErrors++
            continue
        }

        content := formatConversation(sessionID, projectDir, messages)
        if content == "" {
            // Empty session — skip silently
            continue
        }

        // Derive date from first message
        dateStr := "unknown"
        if len(messages) > 0 && !messages[0].Timestamp.IsZero() {
            dateStr = messages[0].Timestamp.Format("2006-01-02")
        }

        // Upload
        upload := conversationUpload{
            SessionID: sessionID,
            Date:      dateStr,
            Content:   content,
            Metadata: conversationMetadata{
                SessionID:    sessionID,
                SessionDate:  dateStr,
                Project:      projectDir,
                Agent:        agentName,
                User:         userName,
                MessageCount: len(messages),
                FileSize:     fileSize,
                Source:       "claude-code-jsonl",
            },
        }

        body := map[string]interface{}{
            "conversations": map[string]interface{}{
                "uploads": []conversationUpload{upload},
            },
        }
        // The exact size, as client.Post encodes it: the budget kept while
        // reading counts only the message lines, not the header and metadata.
        if encoded, err := json.Marshal(body); err != nil || len(encoded) > maxUploadBytes {
            fmt.Fprintf(os.Stderr, "  CONV ERROR %s: the upload would be over %d bytes, the server's limit\n", sessionID, maxUploadBytes)
            convErrors++
            continue
        }

        var uploadResult struct {
            Conversations *conversationConfig `json:"conversations"`
        }
        err = client.Post("/agent/memory/sync", body, &uploadResult)
        if err != nil {
            fmt.Fprintf(os.Stderr, "  CONV UPLOAD ERROR %s: %s\n", sessionID, err)
            convErrors++
            continue
        }

        if uploadResult.Conversations != nil && len(uploadResult.Conversations.UploadErrors) > 0 {
            for _, ue := range uploadResult.Conversations.UploadErrors {
                fmt.Fprintf(os.Stderr, "  CONV SERVER ERROR %s: %s\n", ue.SessionID, ue.Error)
            }
            serverErrors += len(uploadResult.Conversations.UploadErrors)
        } else {
            count := 0
            if uploadResult.Conversations != nil {
                count = uploadResult.Conversations.Uploaded
            }
            isStale := staleSet[strings.ToLower(sessionID)]
            if isStale {
                updated += count
                fmt.Printf("  CONV UPDATE conversations/%s-%s\n", dateStr, sessionID)
            } else {
                uploaded += count
                fmt.Printf("  CONV conversations/%s-%s\n", dateStr, sessionID)
            }
        }
    }

    summary := fmt.Sprintf("Conversations: %d uploaded", uploaded)
    if updated > 0 {
        summary += fmt.Sprintf(", %d updated", updated)
    }
    if convErrors > 0 {
        summary += fmt.Sprintf(", %d errors", convErrors)
    }
    if serverErrors > 0 {
        summary += fmt.Sprintf(", %d server errors", serverErrors)
    }
    fmt.Println(summary)

    return nil
}

// --- JSONL preprocessing ---

type message struct {
    Timestamp time.Time
    Speaker   string
    Text      string
}

// jsonlEntry represents one line of a Claude Code .jsonl session file.
type jsonlEntry struct {
    Type      string          `json:"type"`
    Timestamp string          `json:"timestamp"`
    Message   json.RawMessage `json:"message"`
}

// userMessage can be a string or an object with role/content.
type assistantMessage struct {
    Content json.RawMessage `json:"content"`
}

type contentBlock struct {
    Type string `json:"type"`
    Text string `json:"text"`
}

// preprocessSession reads the Claude Code JSONL file name in root and
// extracts user and assistant text messages, skipping tool calls and system
// entries. It also returns the file size it read up to, for the upload's
// metadata (the server compares it to find sessions that grew).
func preprocessSession(root *os.Root, name string, agentName string, userName string) ([]message, int64, error) {
    // The scan listed only regular files, but the name could have been
    // replaced since, by a link or a FIFO. A Root keeps the open inside the
    // folder but follows a link that stays in it, and opening a FIFO blocks.
    // So: the name itself (not what it leads to) must be a regular file,
    // the open does not block (sessionOpenFlags), and the file opened must
    // be the one that was checked.
    checked, err := root.Lstat(name)
    if err != nil {
        return nil, 0, err
    }
    if !checked.Mode().IsRegular() {
        return nil, 0, fmt.Errorf("not a regular file")
    }
    testHookBeforeSessionOpen(name)
    f, err := root.OpenFile(name, sessionOpenFlags, 0)
    if err != nil {
        return nil, 0, err
    }
    defer f.Close()
    info, err := f.Stat()
    if err != nil {
        return nil, 0, err
    }
    // SameFile compares file identity, so this refuses reading any file
    // other than the one checked. A link put in place in the window that
    // leads back to that same file would pass, and reads the same bytes.
    if !info.Mode().IsRegular() || !os.SameFile(checked, info) {
        return nil, 0, fmt.Errorf("replaced while it was being opened")
    }
    if info.Size() > maxSessionFileBytes {
        return nil, 0, fmt.Errorf("too large (%d bytes, at most %d)", info.Size(), maxSessionFileBytes)
    }

    var messages []message
    encodedBytes := 0
    droppedLines := 0
    // Each kept message is budgeted at what its line costs in the upload:
    // the line formatConversation writes, JSON-escaped, plus the separator.
    // A session over the server's limit could not be uploaded, so it is
    // refused here rather than held in memory.
    keep := func(speaker string, ts time.Time, text string) error {
        if text == "" {
            return nil
        }
        msg := message{Timestamp: ts, Speaker: speaker, Text: text}
        encodedBytes += encodedLen(formatMessageLine(msg)) + len(`\n`)
        if encodedBytes > maxUploadBytes {
            return fmt.Errorf("conversation over %d bytes once encoded, more than one upload can hold", maxUploadBytes)
        }
        messages = append(messages, msg)
        return nil
    }
    // Read no further than the size at open. A session still being written
    // keeps growing; its later lines go up on the next sync, as a stale
    // session, since the size sent here is this one.
    reader := bufio.NewReader(io.LimitReader(f, info.Size()))

    for {
        // A line over the cap comes back empty and is skipped, and counted.
        line, tooLong, err := readLine(reader, maxSessionLineBytes)
        if tooLong {
            droppedLines++
        }
        if len(line) > 0 {
            // Trim trailing newline/carriage return
            line = bytes.TrimRight(line, "\r\n")

            if len(line) > 0 {
                var entry jsonlEntry
                if jsonErr := json.Unmarshal(line, &entry); jsonErr == nil {
                    ts := parseTimestamp(entry.Timestamp)

                    var keepErr error
                    switch entry.Type {
                    case "user":
                        keepErr = keep(userName, ts, extractUserText(entry.Message))
                    case "assistant":
                        keepErr = keep(agentName, ts, extractAssistantText(entry.Message))
                    }
                    // Skip progress, system, queue-operation entries
                    if keepErr != nil {
                        return nil, 0, keepErr
                    }
                }
                // Skip malformed JSON lines silently
            }
        }
        if err != nil {
            if err == io.EOF {
                break
            }
            return nil, 0, err
        }
    }

    if droppedLines > 0 {
        fmt.Fprintf(os.Stderr, "  CONV NOTE %s: dropped %d line(s) over %d bytes\n", name, droppedLines, maxSessionLineBytes)
    }
    return messages, info.Size(), nil
}

// readLine returns the next line from r, newline included, like
// ReadBytes('\n'), but holds no more than max bytes of it: a longer line is
// read to its end and dropped, with tooLong true and line nil.
func readLine(r *bufio.Reader, max int) (line []byte, tooLong bool, err error) {
    for {
        chunk, err := r.ReadSlice('\n')
        if !tooLong {
            if len(line)+len(chunk) > max {
                tooLong = true
                line = nil
            } else {
                line = append(line, chunk...)
            }
        }
        // ErrBufferFull: the line goes on past the reader's buffer.
        if err != bufio.ErrBufferFull {
            return line, tooLong, err
        }
    }
}

// extractUserText pulls text content from a user message.
// The message field can be a string, or an object with a content field
// that is itself a string or an array of content blocks.
func extractUserText(raw json.RawMessage) string {
    if len(raw) == 0 {
        return ""
    }

    // Try as a plain string first
    var s string
    if err := json.Unmarshal(raw, &s); err == nil {
        return strings.TrimSpace(s)
    }

    // Try as an object with content
    var msg struct {
        Content json.RawMessage `json:"content"`
    }
    if err := json.Unmarshal(raw, &msg); err != nil || len(msg.Content) == 0 {
        return ""
    }

    // Content can be a string
    if err := json.Unmarshal(msg.Content, &s); err == nil {
        return strings.TrimSpace(s)
    }

    // Content can be an array of blocks — filter to text only
    var blocks []contentBlock
    if err := json.Unmarshal(msg.Content, &blocks); err != nil {
        return ""
    }

    var parts []string
    for _, b := range blocks {
        if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
            parts = append(parts, b.Text)
        }
    }
    return strings.TrimSpace(strings.Join(parts, "\n"))
}

// extractAssistantText pulls text content from an assistant message,
// filtering out tool_use blocks.
func extractAssistantText(raw json.RawMessage) string {
    if len(raw) == 0 {
        return ""
    }

    var msg assistantMessage
    if err := json.Unmarshal(raw, &msg); err != nil || len(msg.Content) == 0 {
        return ""
    }

    var blocks []contentBlock
    if err := json.Unmarshal(msg.Content, &blocks); err != nil {
        return ""
    }

    var parts []string
    for _, b := range blocks {
        if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
            parts = append(parts, strings.TrimSpace(b.Text))
        }
    }
    return strings.Join(parts, "\n")
}

// formatConversation builds a markdown note from preprocessed messages.
func formatConversation(sessionID string, projectDir string, messages []message) string {
    if len(messages) == 0 {
        return ""
    }

    // Derive date from first message
    dateStr := "unknown"
    if !messages[0].Timestamp.IsZero() {
        dateStr = messages[0].Timestamp.Format("2006-01-02")
    }

    var b strings.Builder
    fmt.Fprintf(&b, "Session: %s (%s)\n", dateStr, sessionID)
    fmt.Fprintf(&b, "Project: %s\n", projectDir)
    b.WriteString("\n---\n\n")

    for i, msg := range messages {
        if i > 0 {
            b.WriteString("\n")
        }
        b.WriteString(formatMessageLine(msg))
    }

    return b.String()
}

// formatMessageLine is one message's line in the conversation note.
func formatMessageLine(msg message) string {
    timeStr := ""
    if !msg.Timestamp.IsZero() {
        timeStr = msg.Timestamp.Format("15:04")
    }
    return fmt.Sprintf("[%s %s] %s\n", timeStr, msg.Speaker, msg.Text)
}

// encodedLen is how many bytes s takes inside a JSON string as json.Marshal
// writes it: escapes counted, the quotes not.
func encodedLen(s string) int {
    b, _ := json.Marshal(s)
    return len(b) - 2
}

// parseTimestamp tries to parse an ISO 8601 timestamp string.
func parseTimestamp(s string) time.Time {
    if s == "" {
        return time.Time{}
    }
    // Try common formats
    formats := []string{
        time.RFC3339Nano,
        time.RFC3339,
        "2006-01-02T15:04:05.000Z",
        "2006-01-02T15:04:05Z",
    }
    for _, f := range formats {
        if t, err := time.Parse(f, s); err == nil {
            return t
        }
    }
    return time.Time{}
}

// --- Types for conversation upload ---

type conversationMetadata struct {
    SessionID    string `json:"session_id"`
    SessionDate  string `json:"session_date"`
    Project      string `json:"project"`
    Agent        string `json:"agent"`
    User         string `json:"user"`
    MessageCount int    `json:"message_count"`
    FileSize     int64  `json:"file_size"`
    Source       string `json:"source"`
}

type conversationUpload struct {
    SessionID string               `json:"session_id"`
    Date      string               `json:"date"`
    Content   string               `json:"content"`
    Metadata  conversationMetadata `json:"metadata"`
}
