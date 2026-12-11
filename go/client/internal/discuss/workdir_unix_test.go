//go:build unix

package discuss

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsurePrivateDirNarrowsMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "discuss-1")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(dir)
	if info.Mode().Perm() != 0700 {
		t.Fatalf("mode %v, want 0700", info.Mode().Perm())
	}
}

// A test can't chown a dir to another user without root, so check the
// owner comparison directly with a uid that isn't ours.
func TestCheckOwnerRefusesOtherUser(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkOwner(dir, info, os.Getuid()); err != nil {
		t.Fatalf("own dir refused: %v", err)
	}
	err = checkOwner(dir, info, os.Getuid()+1)
	if err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("dir of another uid accepted: %v", err)
	}
}

func TestEnsurePrivateDirRefusesSymlinkToFile(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "f")
	os.WriteFile(file, nil, 0600)
	link := filepath.Join(base, "discuss-2")
	if err := os.Symlink(file, link); err != nil {
		t.Skip("symlinks unavailable")
	}
	if err := EnsurePrivateDir(link); err == nil {
		t.Fatal("symlink to a file accepted")
	}
}
