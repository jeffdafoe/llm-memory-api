package memsync

import (
    "bufio"
    "encoding/json"
    "fmt"
    "net/http"
    "net/http/httptest"
    "os"
    "path/filepath"
    "strings"
    "testing"

    "github.com/jeffdafoe/llm-memory-api/go/client/internal/api"
    "github.com/jeffdafoe/llm-memory-api/go/client/internal/config"
)

const (
    sessionPlain   = "11111111-1111-1111-1111-111111111111"
    sessionLinkOut = "22222222-2222-2222-2222-222222222222"
    sessionLinkIn  = "33333333-3333-3333-3333-333333333333"
    sessionBig     = "44444444-4444-4444-4444-444444444444"
)

// sessionLine is one JSONL line of a Claude Code session: a user message.
func sessionLine(text string) string {
    line, _ := json.Marshal(map[string]any{
        "type":      "user",
        "timestamp": "2026-12-01T10:00:00Z",
        "message":   text,
    })
    return string(line) + "\n"
}

// syncConversations runs ConversationSync against a fake server that asks
// for every session it is offered, and returns the ids offered and the
// uploaded notes' contents.
func syncConversations(t *testing.T, projectDir string) (offered []string, uploaded []string) {
    t.Helper()
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        answer := any(map[string]any{})
        switch {
        case strings.HasSuffix(r.URL.Path, "/agent/login"):
            answer = map[string]any{"session_token": "t"}
        case strings.HasSuffix(r.URL.Path, "/agent/memory/sync"):
            var body struct {
                Conversations struct {
                    Sessions []struct {
                        ID string `json:"id"`
                    } `json:"sessions"`
                    Uploads []conversationUpload `json:"uploads"`
                } `json:"conversations"`
            }
            json.NewDecoder(r.Body).Decode(&body)
            var resp conversationConfig
            for _, s := range body.Conversations.Sessions {
                offered = append(offered, s.ID)
                resp.Missing = append(resp.Missing, s.ID)
            }
            for _, u := range body.Conversations.Uploads {
                uploaded = append(uploaded, u.Content)
                resp.Uploaded++
            }
            answer = map[string]any{"conversations": resp}
        }
        json.NewEncoder(w).Encode(answer)
    }))
    defer srv.Close()
    client, err := api.New(&config.AgentConfig{Agent: "a", Passphrase: "p", APIURL: srv.URL})
    if err != nil {
        t.Fatal(err)
    }
    if err := ConversationSync(client, projectDir, "agent", "user", 30); err != nil {
        t.Fatal(err)
    }
    return offered, uploaded
}

// A link in the project folder, to a file outside it or inside it, is not
// offered or read. A plain session file uploads as before.
func TestConversationSyncDoesNotFollowLinks(t *testing.T) {
    projectDir, outside := t.TempDir(), t.TempDir()
    write(t, filepath.Join(projectDir, sessionPlain+".jsonl"), sessionLine("plain text"))
    secret := filepath.Join(outside, "other-project.jsonl")
    write(t, secret, sessionLine("outside text"))
    if err := os.Symlink(secret, filepath.Join(projectDir, sessionLinkOut+".jsonl")); err != nil {
        // Windows needs Developer Mode or an admin account for a file link.
        t.Skipf("cannot make a file link here: %v", err)
    }
    // A link inside the folder, which os.Root alone would follow.
    write(t, filepath.Join(projectDir, "notes.txt"), sessionLine("inside text"))
    if err := os.Symlink("notes.txt", filepath.Join(projectDir, sessionLinkIn+".jsonl")); err != nil {
        t.Fatal(err)
    }

    offered, uploaded := syncConversations(t, projectDir)

    if len(offered) != 1 || offered[0] != sessionPlain {
        t.Errorf("offered %v, want only %s", offered, sessionPlain)
    }
    if len(uploaded) != 1 || !strings.Contains(uploaded[0], "plain text") {
        t.Errorf("uploaded %q", uploaded)
    }
    for _, content := range uploaded {
        if strings.Contains(content, "outside text") || strings.Contains(content, "inside text") {
            t.Errorf("read through a link: %q", content)
        }
    }
}

// A session file over the size cap is not offered, and a line over the line
// cap is dropped while the rest of its session uploads.
func TestConversationSyncCapsWhatItReads(t *testing.T) {
    oldFile, oldLine := maxSessionFileBytes, maxSessionLineBytes
    maxSessionFileBytes, maxSessionLineBytes = 64<<10, 4<<10
    defer func() { maxSessionFileBytes, maxSessionLineBytes = oldFile, oldLine }()

    projectDir := t.TempDir()
    // The long line is longer than bufio's 4 KiB buffer too, so readLine
    // takes it in several pieces.
    write(t, filepath.Join(projectDir, sessionPlain+".jsonl"),
        sessionLine("before")+sessionLine("LONG"+strings.Repeat("x", 8<<10))+sessionLine("after"))
    write(t, filepath.Join(projectDir, sessionBig+".jsonl"),
        strings.Repeat(sessionLine(strings.Repeat("y", 1000)), 80))

    offered, uploaded := syncConversations(t, projectDir)

    if len(offered) != 1 || offered[0] != sessionPlain {
        t.Errorf("offered %v, want only %s", offered, sessionPlain)
    }
    if len(uploaded) != 1 {
        t.Fatalf("uploaded %d notes, want 1", len(uploaded))
    }
    if !strings.Contains(uploaded[0], "before") || !strings.Contains(uploaded[0], "after") {
        t.Errorf("lost the short lines: %q", uploaded[0])
    }
    if strings.Contains(uploaded[0], "LONG") {
        t.Errorf("kept the line over the cap")
    }
}

// readLine returns each line whole up to the cap, drops a longer one, and
// goes on with the next line.
func TestReadLine(t *testing.T) {
    long := strings.Repeat("z", 10000)
    input := "short\n" + long + "\n" + strings.Repeat("w", 100) + "\nlast"
    r := bufio.NewReaderSize(strings.NewReader(input), 16)
    type result struct {
        line    string
        tooLong bool
        err     error
    }
    var got []result
    for {
        line, tooLong, err := readLine(r, 100+1)
        got = append(got, result{string(line), tooLong, err})
        if err != nil {
            break
        }
    }
    want := []result{
        {"short\n", false, nil},
        {"", true, nil},
        {strings.Repeat("w", 100) + "\n", false, nil},
        {"last", false, fmt.Errorf("EOF")},
    }
    if len(got) != len(want) {
        t.Fatalf("got %d lines, want %d: %+v", len(got), len(want), got)
    }
    for i := range want {
        if got[i].line != want[i].line || got[i].tooLong != want[i].tooLong ||
            fmt.Sprint(got[i].err) != fmt.Sprint(want[i].err) {
            t.Errorf("line %d: got %+v, want %+v", i, got[i], want[i])
        }
    }
}

// A name that was a regular file at the scan but is a link when it is opened
// (here: a link to another session in the same folder, which os.Root alone
// would follow) is refused, not read.
func TestPreprocessSessionRefusesSwappedEntry(t *testing.T) {
    dir := t.TempDir()
    write(t, filepath.Join(dir, "other.jsonl"), sessionLine("inside text"))
    if err := os.Symlink("other.jsonl", filepath.Join(dir, sessionLinkIn+".jsonl")); err != nil {
        t.Skipf("cannot make a file link here: %v", err)
    }
    root, err := os.OpenRoot(dir)
    if err != nil {
        t.Fatal(err)
    }
    defer root.Close()

    messages, _, err := preprocessSession(root, sessionLinkIn+".jsonl", "agent", "user")
    if err == nil {
        t.Errorf("read through the link: %+v", messages)
    }
    // The file the link leads to reads as before.
    if messages, _, err := preprocessSession(root, "other.jsonl", "agent", "user"); err != nil || len(messages) != 1 {
        t.Errorf("other.jsonl: %+v %v", messages, err)
    }
}

// A session that would not fit in one upload is refused and not posted, and
// the session under the limit still uploads. Three ways over: long text;
// many short messages whose text is small but whose encoded lines are not
// (caught while reading); and a message that fits but whose upload, with the
// header and metadata, does not (caught by the exact check before sending).
func TestConversationSyncRefusesOversizedUploads(t *testing.T) {
    old := maxUploadBytes
    maxUploadBytes = 2000
    defer func() { maxUploadBytes = old }()

    const (
        sessionLongText = sessionBig
        sessionMany     = "55555555-5555-5555-5555-555555555555"
        sessionEnvelope = "66666666-6666-6666-6666-666666666666"
    )
    projectDir := t.TempDir()
    write(t, filepath.Join(projectDir, sessionPlain+".jsonl"), sessionLine("short"))
    write(t, filepath.Join(projectDir, sessionLongText+".jsonl"),
        sessionLine(strings.Repeat("a", 1200))+sessionLine(strings.Repeat("b", 1200)))
    // 300 bytes of text, about 6 KB of lines.
    write(t, filepath.Join(projectDir, sessionMany+".jsonl"), strings.Repeat(sessionLine("x"), 300))
    write(t, filepath.Join(projectDir, sessionEnvelope+".jsonl"), sessionLine(strings.Repeat("e", 1900)))

    offered, uploaded := syncConversations(t, projectDir)

    if len(offered) != 4 {
        t.Errorf("offered %v, want all four", offered)
    }
    if len(uploaded) != 1 || !strings.Contains(uploaded[0], "short") {
        t.Errorf("uploaded %d note(s), want only the short session", len(uploaded))
    }
}

// The name is a regular file when it is checked, and is swapped for a link
// to another file in the folder before the open: the open follows the link
// (os.Root does, inside the folder) and SameFile refuses what it opened.
func TestPreprocessSessionRefusesEntrySwappedBeforeOpen(t *testing.T) {
    dir := t.TempDir()
    name := sessionPlain + ".jsonl"
    write(t, filepath.Join(dir, name), sessionLine("checked text"))
    write(t, filepath.Join(dir, "other.jsonl"), sessionLine("other text"))
    probe := filepath.Join(dir, "probe")
    if err := os.Symlink("other.jsonl", probe); err != nil {
        t.Skipf("cannot make a file link here: %v", err)
    }
    os.Remove(probe)
    root, err := os.OpenRoot(dir)
    if err != nil {
        t.Fatal(err)
    }
    defer root.Close()

    defer func() { testHookBeforeSessionOpen = func(string) {} }()
    testHookBeforeSessionOpen = func(string) {
        if err := os.Remove(filepath.Join(dir, name)); err != nil {
            t.Fatal(err)
        }
        if err := os.Symlink("other.jsonl", filepath.Join(dir, name)); err != nil {
            t.Fatal(err)
        }
    }

    messages, _, err := preprocessSession(root, name, "agent", "user")
    if err == nil {
        t.Errorf("read the swapped-in file: %+v", messages)
    }
}

// The budget kept while reading counts the encoded lines, not the raw text:
// many short messages are refused before they are all held.
func TestPreprocessSessionBudgetsEncodedLines(t *testing.T) {
    old := maxUploadBytes
    maxUploadBytes = 2000
    defer func() { maxUploadBytes = old }()

    dir := t.TempDir()
    write(t, filepath.Join(dir, "many.jsonl"), strings.Repeat(sessionLine("x"), 300))
    root, err := os.OpenRoot(dir)
    if err != nil {
        t.Fatal(err)
    }
    defer root.Close()
    if messages, _, err := preprocessSession(root, "many.jsonl", "agent", "user"); err == nil {
        t.Errorf("kept %d messages over the budget", len(messages))
    }
}
