package discuss

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultWorkDirBaseIsPerUser(t *testing.T) {
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Skip("no user cache dir here")
	}
	if got, want := DefaultWorkDirBase(), filepath.Join(cache, "llm-memory"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestSetWorkDirUsesConfiguredBase(t *testing.T) {
	cfg := DefaultConfig()
	cfg.WorkDirBase = "/somewhere"
	cfg.SetWorkDir(12)
	if want := filepath.Join("/somewhere", "discuss-12"); cfg.WorkDir != want {
		t.Fatalf("got %q, want %q", cfg.WorkDir, want)
	}
}

func TestEnsurePrivateDirCreatesNested(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "discuss-3")
	if _, err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("dir not created: %v", err)
	}
}

func TestEnsurePrivateDirRefusesFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsurePrivateDir(file); err == nil {
		t.Fatal("a plain file was accepted as a work dir")
	}
}
