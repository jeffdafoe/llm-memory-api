package memsync

import (
    "encoding/json"
    "fmt"
    "net/http"
    "net/http/httptest"
    "os"
    "os/exec"
    "path/filepath"
    "runtime"
    "strings"
    "sync/atomic"
    "testing"

    "github.com/jeffdafoe/llm-memory-api/go/client/internal/api"
    "github.com/jeffdafoe/llm-memory-api/go/client/internal/config"
)

// A link in the memory folder, to a file outside it or inside it, is not read
// and pushed, and a pull does not write through a link out of the folder.
// Plain files sync as before.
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
    // A link inside the folder, which os.Root alone would follow.
    write(t, filepath.Join(memoryDir, "notes.txt"), "not a note")
    if err := os.Symlink("notes.txt", filepath.Join(memoryDir, "inner.md")); err != nil {
        t.Fatal(err)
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

// memorySyncServer answers login and memory sync. Each sync call is counted
// (atomically: the handler runs on the server's goroutine), and the answer
// asks for a pull of pulled.md. Login is not counted: api.New logs in before
// a sync starts.
func memorySyncServer(t *testing.T, syncs *atomic.Int32) *api.Client {
    t.Helper()
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        answer := any(map[string]any{})
        switch {
        case strings.HasSuffix(r.URL.Path, "/agent/login"):
            answer = map[string]any{"session_token": "t"}
        case strings.HasSuffix(r.URL.Path, "/agent/memory/sync"):
            syncs.Add(1)
            var resp memorySyncResponse
            resp.Memory.Actions = []memoryAction{{Filename: "pulled.md", Action: "pull", Content: "pulled text"}}
            answer = resp
        }
        json.NewEncoder(w).Encode(answer)
    }))
    t.Cleanup(srv.Close)
    client, err := api.New(&config.AgentConfig{Agent: "a", Passphrase: "p", APIURL: srv.URL})
    if err != nil {
        t.Fatal(err)
    }
    return client
}

// A memory folder that is itself a link or junction is refused before
// anything is read or sent: the folder it leads to keeps its files as they
// were, and no pull is written there. A relative symlink to a folder inside
// the project is a case that the Root for the project folder alone would
// allow, so it tests the explicit check.
func TestMemorySyncRefusesLinkedMemoryFolder(t *testing.T) {
    type linkKind struct {
        name string
        make func(target, name string) error
    }
    kinds := []linkKind{{"symlink", os.Symlink}}
    if runtime.GOOS == "windows" {
        kinds = append(kinds, linkKind{"junction", func(target, name string) error {
            out, err := exec.Command("cmd", "/c", "mklink", "/J", name, target).CombinedOutput()
            if err != nil {
                return fmt.Errorf("%w: %s", err, out)
            }
            return nil
        }})
    }
    for _, kind := range kinds {
        for _, where := range []string{"outside", "inside"} {
            t.Run(kind.name+"/"+where, func(t *testing.T) {
                projectDir := t.TempDir()
                target := filepath.Join(projectDir, "other")
                if where == "outside" {
                    target = t.TempDir()
                }
                write(t, filepath.Join(target, "secret.md"), "target text")
                // A Root refuses an absolute link target even inside the
                // folder, so the symlink inside the project is relative: the
                // form that the Root would follow. A junction target is
                // always absolute.
                linkTarget := target
                if where == "inside" && kind.name == "symlink" {
                    linkTarget = "other"
                }
                if err := kind.make(linkTarget, filepath.Join(projectDir, "memory")); err != nil {
                    // Windows needs Developer Mode or an admin account for
                    // a symlink; the junction case covers Windows then. A
                    // junction needs no rights, so its failure is a fault.
                    if kind.name == "symlink" {
                        t.Skipf("cannot make a symlink here: %v", err)
                    }
                    t.Fatalf("cannot make a %s: %v", kind.name, err)
                }

                var syncs atomic.Int32
                client := memorySyncServer(t, &syncs)
                // The SameFile check after the open would also refuse a link
                // that is in place before the sync, as it reaches a folder
                // other than the link itself. The text shows that the type
                // check refused it first.
                _, err := MemorySyncWithConvConfig(client, projectDir, false)
                if err == nil || !strings.Contains(err.Error(), "not a plain directory") {
                    t.Fatalf("want a refusal of the link, got %v", err)
                }
                if n := syncs.Load(); n != 0 {
                    t.Errorf("%d sync requests were sent", n)
                }
                if _, err := os.Stat(filepath.Join(target, "pulled.md")); err == nil {
                    t.Error("pulled.md was written in the linked folder")
                }
            })
        }
    }
}

// A missing memory folder is made, and a pull lands in it.
func TestMemorySyncCreatesMemoryFolder(t *testing.T) {
    projectDir := filepath.Join(t.TempDir(), "project")
    var syncs atomic.Int32
    client := memorySyncServer(t, &syncs)
    if _, err := MemorySyncWithConvConfig(client, projectDir, false); err != nil {
        t.Fatal(err)
    }
    if got, err := os.ReadFile(filepath.Join(projectDir, "memory", "pulled.md")); err != nil || string(got) != "pulled text" {
        t.Errorf("pulled.md: %q %v", got, err)
    }
}
