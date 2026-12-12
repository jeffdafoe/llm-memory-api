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

// A symlink planted at prompt.txt must not redirect the write.
func TestWritePrivateFileReplacesPlantedSymlink(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "victim")
	os.WriteFile(target, []byte("original"), 0600)
	work := filepath.Join(base, "discuss-6")
	os.Mkdir(work, 0700)
	paths := InitPaths(work)
	if err := os.Symlink(target, paths.PromptFile); err != nil {
		t.Skip("symlinks unavailable")
	}

	if err := WritePrivateFile(paths.PromptFile, []byte("prompt"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(target); string(data) != "original" {
		t.Fatalf("write followed the symlink: victim now %q", data)
	}
	info, err := os.Lstat(paths.PromptFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Fatalf("prompt.txt not a fresh 0600 file: %v %v", info.Mode(), err)
	}
}

// An alias in a directory only we can change is fine, and the real path
// it points to is what comes back.
func TestEnsurePrivateDirResolvesTrustedAlias(t *testing.T) {
	base := t.TempDir()
	private := filepath.Join(base, "private")
	os.Mkdir(private, 0700)
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(private, alias); err != nil {
		t.Skip("symlinks unavailable")
	}
	got, err := EnsurePrivateDir(alias)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(private); got != want {
		t.Fatalf("got %q, want the real path %q", got, want)
	}
}

// An alias in a directory others can write to (no sticky bit) could have
// been planted or swapped before the check to point at another of our
// directories. It must be refused, with the target left untouched.
func TestEnsurePrivateDirRefusesReplaceableAlias(t *testing.T) {
	base := t.TempDir()
	victim := filepath.Join(base, "victim")
	os.Mkdir(victim, 0700)
	os.Chmod(victim, 0750)
	shared := filepath.Join(base, "shared")
	os.Mkdir(shared, 0700)
	os.Chmod(shared, 0777)
	alias := filepath.Join(shared, "alias")
	if err := os.Symlink(victim, alias); err != nil {
		t.Skip("symlinks unavailable")
	}

	if _, err := EnsurePrivateDir(filepath.Join(alias, "discuss-7")); err == nil {
		t.Fatal("alias under a replaceable parent accepted")
	}
	assertUntouched(t, victim)
}

// discuss-N must be a directory the transport made, not a symlink to some
// other private directory of ours.
func TestEnsurePrivateSubdirRefusesSymlink(t *testing.T) {
	base := t.TempDir()
	victim := filepath.Join(base, "victim")
	os.Mkdir(victim, 0700)
	os.Chmod(victim, 0750)
	work, _ := EnsurePrivateDir(filepath.Join(base, "work"))
	if err := os.Symlink(victim, filepath.Join(work, "discuss-8")); err != nil {
		t.Skip("symlinks unavailable")
	}

	if _, err := EnsurePrivateSubdir(work, "discuss-8"); err == nil {
		t.Fatal("discuss-N symlink accepted")
	}
	assertUntouched(t, victim)

	// A plain child dir is fine
	if _, err := EnsurePrivateSubdir(work, "discuss-9"); err != nil {
		t.Fatal(err)
	}
}

// assertUntouched checks a 0750 empty test dir kept its mode and stayed empty.
func assertUntouched(t *testing.T, dir string) {
	t.Helper()
	info, _ := os.Stat(dir)
	if info.Mode().Perm() != 0750 {
		t.Errorf("%s was chmodded to %v", dir, info.Mode().Perm())
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("%s got entries: %v", dir, entries)
	}
}
