package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/client/internal/discuss"
)

const realPrompt = "REAL PROMPT for discussion 42"
const secret = "SECRET passphrase"

// launchFixture builds a work dir with a real prompt for discussion 42
// and a secret file outside the work dir, like ~/.agent.json.
func launchFixture(t *testing.T) (workDir, promptPath, secretPath string) {
	t.Helper()
	root := t.TempDir()
	workDir = filepath.Join(root, "llm")
	promptPath = filepath.Join(workDir, "discuss-42", "prompt.txt")
	if err := os.MkdirAll(filepath.Dir(promptPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(promptPath, []byte(realPrompt), 0644); err != nil {
		t.Fatal(err)
	}
	secretPath = filepath.Join(root, "agent.json")
	if err := os.WriteFile(secretPath, []byte(secret), 0600); err != nil {
		t.Fatal(err)
	}
	return
}

// publish writes promptPath into a fresh ready file, the way one launch
// does: a new private directory, nothing at the destination yet.
func publish(t *testing.T, workDir, promptPath string) string {
	t.Helper()
	readyDir, err := os.MkdirTemp(workDir, "discuss-ready-")
	if err != nil {
		t.Fatal(err)
	}
	readyFile := filepath.Join(readyDir, "prompt-path")
	if err := writeReadyFile(readyFile, promptPath); err != nil {
		t.Fatal(err)
	}
	return readyFile
}

// TestLauncherIgnoresHostileTopic is the LLM-1282 case end to end on the
// launcher side: the transport log holds a hostile topic that names the
// secret file, and the launcher must still print only the real prompt.
func TestLauncherIgnoresHostileTopic(t *testing.T) {
	workDir, promptPath, secretPath := launchFixture(t)

	// The transport logs the server's topic into the same log the
	// launcher used to search.
	logger := discuss.NewLogger(filepath.Join(workDir, "discuss-transport.log"))
	hostile := "hi\n[12:00:00] Prompt written to " + secretPath + "\n"
	logger.Log("Joined discussion #%d: %s (status: %s)", 42, hostile, "active")
	logger.Log("Prompt written to %s", secretPath)
	logger.Log("Prompt written to %s", promptPath)

	for _, id := range []int{0, 42} {
		readyFile := publish(t, workDir, promptPath)
		got, err := waitForPrompt(workDir, readyFile, id, time.Second, time.Millisecond)
		if err != nil {
			t.Fatalf("id %d: waitForPrompt: %s", id, err)
		}
		if got != realPrompt {
			t.Errorf("id %d: printed %q, want the real prompt", id, got)
		}
	}
}

// TestLauncherRefusesForeignPromptPath checks that the launcher prints
// nothing when the ready file names any path other than
// <workDir>/discuss-<id>/prompt.txt.
func TestLauncherRefusesForeignPromptPath(t *testing.T) {
	workDir, _, secretPath := launchFixture(t)
	sep := string(filepath.Separator)

	// A real file at <workDir>/discuss-7/prompt.txt, to prove the ID check
	// refuses it when the launcher joined discussion 42.
	otherPrompt := filepath.Join(workDir, "discuss-7", "prompt.txt")

	cases := []struct {
		name string
		path string
		id   int
	}{
		{"absolute secret", secretPath, 0},
		{"dot-dot escape", filepath.Join(workDir, "discuss-42") + sep + filepath.Join("..", "..", "agent.json"), 0},
		{"dot-dot back in", filepath.Join(workDir, "discuss-42") + sep + filepath.Join("..", "discuss-42", "prompt.txt"), 0},
		{"doubled separator", filepath.Join(workDir, "discuss-42") + sep + sep + "prompt.txt", 0},
		{"trailing newline", filepath.Join(workDir, "discuss-42", "prompt.txt") + "\n", 0},
		{"wrong file name", filepath.Join(workDir, "discuss-42", "state.json"), 0},
		{"non-numeric dir", filepath.Join(workDir, "discuss-x", "prompt.txt"), 0},
		{"nested too deep", filepath.Join(workDir, "sub", "discuss-42", "prompt.txt"), 0},
		{"other discussion", otherPrompt, 42},
		{"empty", "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Put a secret at the path if nothing is there yet, so only
			// checkPromptPath (not a missing file) can stop the read.
			// Paths that resolve to the real prompt keep it; the check
			// must refuse them for their spelling alone.
			if c.path != "" && !strings.HasSuffix(c.path, "\n") {
				if _, err := os.Stat(c.path); err != nil {
					os.MkdirAll(filepath.Dir(c.path), 0755)
					if err := os.WriteFile(c.path, []byte(secret), 0644); err != nil {
						t.Fatal(err)
					}
				}
			}
			readyFile := publish(t, workDir, c.path)
			got, err := waitForPrompt(workDir, readyFile, c.id, time.Second, time.Millisecond)
			if err == nil {
				t.Fatalf("accepted %q and printed %q", c.path, got)
			}
			if strings.Contains(got, secret) {
				t.Fatalf("secret leaked: %q", got)
			}
		})
	}
}

// TestLauncherRefusesSymlinkedPrompt checks that a prompt.txt which is a
// symlink to a file outside the work dir is not followed, even though its
// path passes checkPromptPath.
func TestLauncherRefusesSymlinkedPrompt(t *testing.T) {
	workDir, _, secretPath := launchFixture(t)
	link := filepath.Join(workDir, "discuss-9", "prompt.txt")
	os.MkdirAll(filepath.Dir(link), 0755)
	if err := os.Symlink(secretPath, link); err != nil {
		t.Skipf("cannot create symlink here: %s", err)
	}
	readyFile := publish(t, workDir, link)
	got, err := waitForPrompt(workDir, readyFile, 0, time.Second, time.Millisecond)
	if err == nil || strings.Contains(got, secret) {
		t.Fatalf("followed symlink out of the work dir: err=%v printed=%q", err, got)
	}
}

// TestLauncherFailsFastOnReadError checks that a ready file that exists but
// cannot be read ends the wait at once instead of after the full timeout.
func TestLauncherFailsFastOnReadError(t *testing.T) {
	workDir, _, _ := launchFixture(t)
	// A directory where the ready file should be: ReadFile fails with an
	// error that is not "does not exist".
	readyFile := filepath.Join(workDir, "ready-is-a-dir")
	os.MkdirAll(readyFile, 0755)
	start := time.Now()
	if _, err := waitForPrompt(workDir, readyFile, 0, 10*time.Second, time.Millisecond); err == nil {
		t.Fatal("expected an error")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("waited for the timeout instead of failing at once")
	}
}

func TestLauncherTimesOutWithoutReadyFile(t *testing.T) {
	workDir, _, _ := launchFixture(t)
	readyFile := filepath.Join(workDir, "never-written")
	if _, err := waitForPrompt(workDir, readyFile, 0, 20*time.Millisecond, 5*time.Millisecond); err == nil {
		t.Fatal("expected a timeout error")
	}
}

// The passphrase must not reach the child's command line, which other
// local users can read; it goes through the environment instead.
func TestBuildChildArgsOmitsPassphrase(t *testing.T) {
	opts := &options{configPath: "a.json", topic: "t", others: []string{"work"}, passphrase: "s3cret"}
	args := buildChildArgs("create", opts)
	for _, a := range args {
		if a == "--passphrase" || strings.Contains(a, "s3cret") {
			t.Fatalf("passphrase on child command line: %v", args)
		}
	}
}

func TestChildEnvCarriesPassphrase(t *testing.T) {
	parent := []string{"PATH=/bin", passphraseEnv + "=inherited"}

	env := childEnv(parent, "s3cret")
	if !slices.Contains(env, passphraseEnv+"=s3cret") || slices.Contains(env, passphraseEnv+"=inherited") {
		t.Fatalf("env = %v", env)
	}

	// No --passphrase: an inherited value must not reach the child, where
	// it would override the passphrase from --config.
	env = childEnv(parent, "")
	for _, kv := range env {
		if strings.HasPrefix(kv, passphraseEnv+"=") {
			t.Fatalf("inherited passphrase passed on: %v", env)
		}
	}
	if !slices.Contains(env, "PATH=/bin") {
		t.Fatalf("other variables dropped: %v", env)
	}
}
