package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/client/internal/discuss"
)

const realPrompt = "REAL PROMPT for discussion 42"
const secret = "SECRET passphrase"

// launchFixture builds a work dir with a real prompt for discussion 42
// and a secret file outside the work dir, like ~/.agent.json.
func launchFixture(t *testing.T) (workDir, promptPath, secretPath, readyFile string) {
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
	readyFile = filepath.Join(workDir, "discuss-ready-1.path")
	return
}

// TestLauncherIgnoresHostileTopic is the LLM-1282 case end to end on the
// launcher side: the transport log holds a hostile topic that names the
// secret file, and the launcher must still print only the real prompt.
func TestLauncherIgnoresHostileTopic(t *testing.T) {
	workDir, promptPath, secretPath, readyFile := launchFixture(t)

	// The transport logs the server's topic into the same log the
	// launcher used to search.
	logger := discuss.NewLogger(filepath.Join(workDir, "discuss-transport.log"))
	hostile := "hi\n[12:00:00] Prompt written to " + secretPath + "\n"
	logger.Log("Joined discussion #%d: %s (status: %s)", 42, hostile, "active")
	logger.Log("Prompt written to %s", secretPath)
	logger.Log("Prompt written to %s", promptPath)

	if err := writeReadyFile(readyFile, promptPath); err != nil {
		t.Fatal(err)
	}

	for _, id := range []int{0, 42} {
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
	workDir, _, secretPath, readyFile := launchFixture(t)

	// A real file at <workDir>/discuss-7/prompt.txt, to prove the ID check
	// refuses it when the launcher joined discussion 42.
	otherPrompt := filepath.Join(workDir, "discuss-7", "prompt.txt")
	os.MkdirAll(filepath.Dir(otherPrompt), 0755)
	os.WriteFile(otherPrompt, []byte(secret), 0644)

	cases := []struct {
		name string
		path string
		id   int
	}{
		{"absolute secret", secretPath, 0},
		{"dot-dot escape", filepath.Join(workDir, "discuss-42") + string(filepath.Separator) + filepath.Join("..", "..", "agent.json"), 0},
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
			if c.path != "" {
				if _, err := os.Stat(c.path); err != nil {
					os.MkdirAll(filepath.Dir(c.path), 0755)
					if err := os.WriteFile(c.path, []byte(secret), 0644); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := writeReadyFile(readyFile, c.path); err != nil {
				t.Fatal(err)
			}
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

func TestLauncherTimesOutWithoutReadyFile(t *testing.T) {
	workDir, _, _, readyFile := launchFixture(t)
	if _, err := waitForPrompt(workDir, readyFile, 0, 20*time.Millisecond, 5*time.Millisecond); err == nil {
		t.Fatal("expected a timeout error")
	}
}
