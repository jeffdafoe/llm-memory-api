package memsync

import (
    "encoding/json"
    "net/http"
    "net/http/httptest"
    "os"
    "os/exec"
    "path/filepath"
    "runtime"
    "strings"
    "testing"

    "github.com/jeffdafoe/llm-memory-api/go/client/internal/api"
    "github.com/jeffdafoe/llm-memory-api/go/client/internal/config"
)

func TestOpenSyncDir(t *testing.T) {
    base := t.TempDir()
    allowed := filepath.Join(base, "allowed")
    if err := os.Mkdir(allowed, 0755); err != nil {
        t.Fatal(err)
    }
    sep := string(filepath.Separator)
    cases := []struct {
        name    string
        path    string
        allowed []string
        want    string // the folder opened; "" is refused
    }{
        {"the allowed folder itself", allowed, []string{allowed}, allowed},
        {"a new folder inside it", allowed + sep + "a" + sep + "b", []string{allowed}, allowed + sep + "a" + sep + "b"},
        {"in the second allowed folder", allowed + sep + "c", []string{filepath.Join(base, "none"), allowed}, allowed + sep + "c"},
        {"dot segments that stay inside", allowed + sep + "x" + sep + ".." + sep + "d", []string{allowed}, allowed + sep + "d"},
        {"nothing allowed", allowed, nil, ""},
        {"a relative allowed folder", allowed, []string{"."}, ""},
        {"an empty allowed folder", allowed, []string{""}, ""},
        {"a relative path", "a", []string{allowed}, ""},
        {"no path", "", []string{allowed}, ""},
        {"the parent", base, []string{allowed}, ""},
        {"a sibling with the same start", allowed + "-2", []string{allowed}, ""},
        {"dot segments that lead out", allowed + sep + ".." + sep + "other", []string{allowed}, ""},
        {"a name Windows reads as another", allowed + sep + "a. ", []string{allowed}, ""},
        {"dots and a space", allowed + sep + ".. " + sep + "other", []string{allowed}, ""},
    }
    if runtime.GOOS == "windows" {
        for name, path := range map[string]string{
            "no drive":            `\Windows`,
            "drive-relative":      filepath.VolumeName(allowed) + `x`,
            "device path":         `\\?\` + allowed + `\..\other`,
            "device path, dot":    `\\.\` + allowed,
            "network share":       `\\localhost\c$\x`,
            "alternate stream":    allowed + `\x:y`,
            "reserved name":       allowed + `\NUL`,
            "forward slashes out": filepath.ToSlash(allowed) + `/../other`,
        } {
            cases = append(cases, struct {
                name    string
                path    string
                allowed []string
                want    string
            }{name, path, []string{allowed}, ""})
        }
    }
    for _, c := range cases {
        root, err := openSyncDir(c.path, c.allowed)
        if c.want == "" {
            if err == nil {
                root.Close()
                t.Errorf("%s: %q was opened as %q", c.name, c.path, root.Name())
            }
            continue
        }
        if err != nil {
            t.Errorf("%s: %v", c.name, err)
            continue
        }
        root.Close()
        if info, err := os.Stat(c.want); err != nil || !info.IsDir() {
            t.Errorf("%s: %q is not a folder: %v", c.name, c.want, err)
        }
    }
    for _, name := range []string{"other", "allowed-2"} {
        if _, err := os.Stat(filepath.Join(base, name)); err == nil {
            t.Errorf("%q was created", name)
        }
    }
}

// link makes a link to a folder: a symbolic link, or a junction on a Windows
// account that may not make one.
func link(t *testing.T, target, name string) {
    t.Helper()
    if os.Symlink(target, name) == nil {
        return
    }
    if runtime.GOOS == "windows" {
        if out, err := exec.Command("cmd", "/c", "mklink", "/J", name, target).CombinedOutput(); err != nil {
            t.Fatalf("mklink: %v %s", err, out)
        }
        return
    }
    t.Fatal("no link")
}

// fakeServer answers the sync calls with the mappings and notes it is given
// and records what is saved.
type fakeServer struct {
    mappings []syncMapping
    notes    map[string]string // slug to content
    saved    map[string]string
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
    var body map[string]any
    json.NewDecoder(r.Body).Decode(&body)
    slug, _ := body["slug"].(string)
    answer := any(map[string]any{})
    switch {
    case strings.HasSuffix(r.URL.Path, "/agent/login"):
        answer = map[string]any{"session_token": "t"}
    case strings.HasSuffix(r.URL.Path, "/agent/sync-mappings"):
        answer = syncMappingsResponse{Mappings: f.mappings}
    case strings.HasSuffix(r.URL.Path, "/documents/list"):
        list := []noteListEntry{}
        for s := range f.notes {
            list = append(list, noteListEntry{Slug: s, UpdatedAt: "2026-01-02T03:04:05.000Z"})
        }
        answer = map[string]any{"notes": list}
    case strings.HasSuffix(r.URL.Path, "/documents/read"):
        answer = noteDocument{Slug: slug, Content: f.notes[slug], UpdatedAt: "2026-01-02T03:04:05.000Z"}
    case strings.HasSuffix(r.URL.Path, "/documents/save"):
        f.saved[slug], _ = body["content"].(string)
        answer = noteDocument{Slug: slug}
    }
    json.NewEncoder(w).Encode(answer)
}

func runSync(t *testing.T, f *fakeServer, allowed []string) {
    t.Helper()
    f.saved = map[string]string{}
    srv := httptest.NewServer(f)
    defer srv.Close()
    client, err := api.New(&config.AgentConfig{Agent: "a", Passphrase: "p", APIURL: srv.URL})
    if err != nil {
        t.Fatal(err)
    }
    if err := NoteSync(client, allowed); err != nil {
        t.Fatal(err)
    }
}

func write(t *testing.T, path, content string) {
    t.Helper()
    if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
        t.Fatal(err)
    }
    if err := os.WriteFile(path, []byte(content), 0644); err != nil {
        t.Fatal(err)
    }
}

// A mapping in an allowed folder pulls and pushes. Through a link out of the
// folder nothing is read or written, and no hidden file is written.
func TestNoteSyncStaysInTheFolder(t *testing.T) {
    allowed, outside := t.TempDir(), t.TempDir()
    dir := filepath.Join(allowed, "notes")
    write(t, filepath.Join(dir, "local.md"), "local text")
    write(t, filepath.Join(outside, "secret.md"), "outside text")
    link(t, outside, filepath.Join(dir, "out"))
    f := &fakeServer{
        mappings: []syncMapping{{LocalPath: dir, Slug: "n/", Namespace: "a"}},
        notes: map[string]string{
            "n/remote":      "remote text",
            "n/sub/deep":    "deep text",
            "n/out/new":     "written outside",
            "n/.git/config": "hidden",
            "n/../up":       "up",
        },
    }
    runSync(t, f, []string{allowed})

    for name, want := range map[string]string{"remote.md": "remote text", "sub/deep.md": "deep text"} {
        if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
            t.Errorf("%s: %q %v", name, got, err)
        }
    }
    if len(f.saved) != 1 || f.saved["n/local"] != "local text" {
        t.Errorf("saved %v", f.saved)
    }
    for _, path := range []string{
        filepath.Join(outside, "new.md"), filepath.Join(dir, ".git"), filepath.Join(allowed, "up.md"),
    } {
        if _, err := os.Stat(path); err == nil {
            t.Errorf("%s was written", path)
        }
    }
}

// Only .md files are pushed from a mapped folder; other files are never read.
// A slug with a dot in it is pulled to a .md file, which the next run reads
// back as the same note instead of pulling it again.
func TestNoteSyncOnlyMarkdown(t *testing.T) {
    allowed := t.TempDir()
    dir := filepath.Join(allowed, "notes")
    write(t, filepath.Join(dir, "note.md"), "note text")
    write(t, filepath.Join(dir, "id_rsa"), "key")
    write(t, filepath.Join(dir, "sub", "config.json"), "{}")
    write(t, filepath.Join(dir, "sub", "deep.md"), "deep text")
    // A link named .md, to a file in the same folder that is not a note.
    if err := os.Symlink("id_rsa", filepath.Join(dir, "key.md")); err != nil {
        t.Logf("no file link here (%v): the link case is not checked", err)
    }
    f := &fakeServer{
        mappings: []syncMapping{
            {LocalPath: dir, Slug: "n/", Namespace: "a"},
            {LocalPath: filepath.Join(allowed, "single"), Slug: "x/settings.json", Namespace: "a"},
        },
        notes: map[string]string{
            "n/v1.2":          "dotted text",
            "x/settings.json": "single text",
        },
    }
    runSync(t, f, []string{allowed})

    if len(f.saved) != 2 || f.saved["n/note"] != "note text" || f.saved["n/sub/deep"] != "deep text" {
        t.Errorf("saved %v", f.saved)
    }
    for name, want := range map[string]string{
        filepath.Join(dir, "v1.2.md"):                     "dotted text",
        filepath.Join(allowed, "single", "settings.json.md"): "single text",
    } {
        if got, err := os.ReadFile(name); err != nil || string(got) != want {
            t.Errorf("%s: %q %v", name, got, err)
        }
    }
    for _, name := range []string{filepath.Join(dir, "v1.2"), filepath.Join(allowed, "single", "settings.json")} {
        if _, err := os.Stat(name); err == nil {
            t.Errorf("%s was written", name)
        }
    }

    // The next run reads the pulled files back as the same notes: the
    // edited dotted note is pushed under its own slug, the unchanged single
    // note is not pushed, and no other slug appears. (The fake server does
    // not keep what is saved, so note.md and deep.md are pushed again.)
    // runSync clears the saved log first.
    write(t, filepath.Join(dir, "v1.2.md"), "edited text")
    runSync(t, f, []string{allowed})
    if f.saved["n/v1.2"] != "edited text" {
        t.Errorf("second run saved %v, want n/v1.2 edited", f.saved)
    }
    for slug := range f.saved {
        if slug != "n/v1.2" && slug != "n/note" && slug != "n/sub/deep" {
            t.Errorf("second run saved slug %q", slug)
        }
    }
}

// A mapping whose folder is reached through a link out of the allowed folder
// is refused, and so is every mapping when nothing is allowed.
func TestNoteSyncRefusesAMapping(t *testing.T) {
    allowed, outside := t.TempDir(), t.TempDir()
    link(t, outside, filepath.Join(allowed, "out"))
    write(t, filepath.Join(outside, "secret.md"), "outside text")
    for _, c := range []struct {
        path    string
        allowed []string
    }{
        {filepath.Join(allowed, "out"), []string{allowed}},
        {filepath.Join(allowed, "out", "sub"), []string{allowed}},
        {outside, []string{allowed}},
        {outside, nil},
    } {
        f := &fakeServer{
            mappings: []syncMapping{{LocalPath: c.path, Slug: "", Namespace: "a"}},
            notes:    map[string]string{"new": "text"},
        }
        runSync(t, f, c.allowed)
        if len(f.saved) != 0 {
            t.Errorf("%s: saved %v", c.path, f.saved)
        }
        entries, err := os.ReadDir(outside)
        if err != nil || len(entries) != 1 {
            t.Errorf("%s: outside holds %v %v", c.path, entries, err)
        }
    }
}
