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
	if _, err := EnsurePrivateDir(dir); err != nil {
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
	if _, err := EnsurePrivateDir(link); err == nil {
		t.Fatal("symlink to a file accepted")
	}
}

func TestEnsurePrivateDirRefusesOtherWritableDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "discuss-4")
	os.Mkdir(dir, 0700)
	os.Chmod(dir, 0777) // Chmod: Mkdir's mode is cut by the umask
	if _, err := EnsurePrivateDir(dir); err == nil {
		t.Fatal("a dir writable by others was accepted")
	}
}

// A parent writable by others without the sticky bit lets them rename
// the work dir away and put their own in its place.
func TestEnsurePrivateDirRefusesReplaceableAncestor(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared")
	os.Mkdir(shared, 0700)
	os.Chmod(shared, 0777)
	_, err := EnsurePrivateDir(filepath.Join(shared, "llm", "discuss-5"))
	if err == nil || !strings.Contains(err.Error(), "sticky") {
		t.Fatalf("work dir under a replaceable parent accepted: %v", err)
	}

	// The same parent with the sticky bit (like /tmp) is fine
	os.Chmod(shared, 0777|os.ModeSticky)
	if _, err := EnsurePrivateDir(filepath.Join(shared, "llm2", "discuss-5")); err != nil {
		t.Fatalf("sticky parent refused: %v", err)
	}
}

// A symlink planted at poll.sh must not redirect the write.
func TestWritePollScriptReplacesPlantedSymlink(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "victim")
	os.WriteFile(target, []byte("original"), 0600)
	work := filepath.Join(base, "discuss-6")
	os.Mkdir(work, 0700)
	paths := InitPaths(work)
	if err := os.Symlink(target, paths.PollScript); err != nil {
		t.Skip("symlinks unavailable")
	}

	if err := paths.WritePollScript(work); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(target); string(data) != "original" {
		t.Fatalf("write followed the symlink: victim now %q", data)
	}
	info, err := os.Lstat(paths.PollScript)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0700 {
		t.Fatalf("poll.sh not a fresh 0700 file: %v %v", info.Mode(), err)
	}
}

// An alias under a parent anyone can write to (no sticky bit) could be
// re-pointed after the check. EnsurePrivateDir must hand back the real
// private dir it checked, not the alias.
func TestEnsurePrivateDirReturnsRealPathNotAlias(t *testing.T) {
	base := t.TempDir()
	private := filepath.Join(base, "private")
	os.Mkdir(private, 0700)
	shared := filepath.Join(base, "shared")
	os.Mkdir(shared, 0700)
	os.Chmod(shared, 0777)
	alias := filepath.Join(shared, "alias")
	if err := os.Symlink(private, alias); err != nil {
		t.Skip("symlinks unavailable")
	}

	got, err := EnsurePrivateDir(alias)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := filepath.EvalSymlinks(private)
	if got != want {
		t.Fatalf("got %q, want the real path %q", got, want)
	}
}
