package discuss

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// WorkerAgentName is the Claude Code subagent type the parent agent starts
// for a discussion (discuss-protocol: subagent_type "discuss-worker").
const WorkerAgentName = "discuss-worker"

// agentFileVersion changes whenever the agent file's text changes, so the
// launcher can tell an outdated install from a current one.
const agentFileVersion = 1

// AgentDir is where Claude Code reads user-level agent files:
// $CLAUDE_CONFIG_DIR/agents when that is set, else ~/.claude/agents.
//
// User level on purpose: Claude Code ignores the hooks of agents that come
// from a plugin, and a project-level agent's hooks need the folder's trust
// dialog accepted first.
func AgentDir() (string, error) {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "agents"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find home directory: %w", err)
	}
	return filepath.Join(home, ".claude", "agents"), nil
}

// AgentFileContent is the discuss-worker agent definition for this
// discuss binary (exe) and work_dir base. The tool list drops every MCP
// tool, WebFetch, Edit and the rest; the PreToolUse hook (hook.go) narrows
// Bash, Write and Read to what the protocol needs. The hook runs this same
// binary, so it needs no shell utilities and works on every platform.
func AgentFileContent(exe, workBase string) string {
	hookCmd := shellQuote(filepath.ToSlash(exe)) + " hook --work-dir " + shellQuote(filepath.ToSlash(workBase))
	// strconv.Quote gives a JSON-style double-quoted string, which YAML
	// reads as the same text
	return fmt.Sprintf(`---
name: %s
description: Runs one side of an llm-memory realtime discussion. Start it only with the prompt printed by "discuss create" or "discuss join".
tools: Bash, Read, Write
hooks:
  PreToolUse:
    - matcher: "*"
      hooks:
        - type: command
          command: %s
---
<!-- discuss-worker v%d. Written by "discuss install-agent"; run it again to update. Do not edit: the launcher checks this file. -->

You take part in one multi-agent discussion on behalf of the user. Your task
prompt explains the protocol. You can run one shell command, the "discuss next"
command given in the prompt; write reply, vote and result files in your
discussion directory; and read files in the project. Anything else is blocked.
`, WorkerAgentName, strconv.Quote(hookCmd), agentFileVersion)
}

// AgentFilePath is the discuss-worker agent file's path.
func AgentFilePath() (string, error) {
	dir, err := AgentDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, WorkerAgentName+".md"), nil
}

// InstallAgentFile writes the discuss-worker agent file for exe and
// workBase and returns its path.
func InstallAgentFile(exe, workBase string) (string, error) {
	path, err := AgentFilePath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	// WritePrivateFile replaces whatever is there, a symlink included,
	// instead of writing through it
	if err := WritePrivateFile(path, []byte(AgentFileContent(exe, workBase)), 0644); err != nil {
		return "", fmt.Errorf("write %s: %w", path, err)
	}
	return path, nil
}

// CheckAgentFile reports whether the installed discuss-worker agent file
// is exactly the one InstallAgentFile would write now. The launcher refuses
// to start a discussion otherwise: without the file the parent agent has
// no discuss-worker type to start, and an outdated file may point its hook
// at another binary or work dir.
func CheckAgentFile(exe, workBase, configPath string) error {
	path, err := AgentFilePath()
	if err != nil {
		return err
	}
	fix := "discuss install-agent"
	if configPath != "" {
		fix += " --config " + configPath
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the %s agent is not installed (%s). Run: %s", WorkerAgentName, path, fix)
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	want := AgentFileContent(exe, workBase)
	// Windows paths compare without case: the same binary can be started
	// as C:\dev\bin\discuss.exe or c:\dev\bin\discuss.exe
	same := string(data) == want || (runtime.GOOS == "windows" && strings.EqualFold(string(data), want))
	if !same {
		return fmt.Errorf("the %s agent file %s is outdated or was changed. Run: %s", WorkerAgentName, path, fix)
	}
	return nil
}
