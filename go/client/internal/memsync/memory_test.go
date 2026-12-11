package memsync

import (
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "os"
    "path/filepath"
    "strings"
    "testing"

    "github.com/jeffdafoe/llm-memory-api/go/client/internal/api"
    "github.com/jeffdafoe/llm-memory-api/go/client/internal/config"
)

// A link in the memory folder to a file outside it is neither read and
// pushed nor written through by a pull. Plain files sync as before.
func TestMemorySyncDoesNotFollowLinks(t *testing.T) {
    projectDir, outside := t.TempDir(), t.TempDir()
    memoryDir := filepath.Join(projectDir, "memory")
    write(t, filepath.Join(memoryDir, "plain.md"), "plain text")
    secret := filepath.Join(outside, "secret.md")
    write(t, secret, "outside text")
    if err := os.Symlink(secret, filepath.Join(memoryDir, "leak.md")); err != nil {
        // Windows needs Developer Mode or an admin account for a file link.
        t.Skipf("cannot make a file link here: %v", err)
    }

    var sent []memoryFile
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        answer := any(map[string]any{})
        switch {
        case strings.HasSuffix(r.URL.Path, "/agent/login"):
            answer = map[string]any{"session_token": "t"}
        case strings.HasSuffix(r.URL.Path, "/agent/memory/sync"):
            var body memorySyncRequest
            json.NewDecoder(r.Body).Decode(&body)
            sent = body.Memory.Files
            var resp memorySyncResponse
            resp.Memory.Actions = []memoryAction{
                {Filename: "leak.md", Action: "pull", Content: "written through the link"},
                {Filename: "pulled.md", Action: "pull", Content: "pulled text"},
            }
            answer = resp
        }
        json.NewEncoder(w).Encode(answer)
    }))
    defer srv.Close()
    client, err := api.New(&config.AgentConfig{Agent: "a", Passphrase: "p", APIURL: srv.URL})
    if err != nil {
        t.Fatal(err)
    }
    if _, err := MemorySyncWithConvConfig(client, projectDir, false); err != nil {
        t.Fatal(err)
    }

    if len(sent) != 1 || sent[0].Filename != "plain.md" || sent[0].Content != "plain text" {
        t.Errorf("sent %+v", sent)
    }
    if got, _ := os.ReadFile(secret); string(got) != "outside text" {
        t.Errorf("outside file now holds %q", got)
    }
    if got, err := os.ReadFile(filepath.Join(memoryDir, "pulled.md")); err != nil || string(got) != "pulled text" {
        t.Errorf("pulled.md: %q %v", got, err)
    }
}
