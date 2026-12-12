package discuss

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// The discuss-worker agent reads text written by other agents, so it must
// not be able to do more than take part in the discussion, whatever that
// text says (LLM-1307). Claude Code's agent `tools:` list takes only whole
// tools, so the worker gets Bash, Read and Write, and this PreToolUse hook
// (`discuss hook`, wired in by the agent file, see agentfile.go) narrows
// them:
//
//   - Bash: only `<discuss> next <work-dir>/discuss-<id>`, exactly as the
//     prompt prints it. No other command, no pipes, no second command.
//   - Write: only <work-dir>/discuss-<id>/outbox/<name>.txt|.json and
//     <work-dir>/discuss-<id>/result.md.
//   - Read: files under the project the agent runs in, or under a
//     discussion directory, except secrets (.agent.json, .env, keys, ...).
//     Anything the worker reads it could paste into a message to the other
//     side, so the agent's passphrase and other secrets are refused.
//   - Every other tool: refused.
//
// The hook runs whatever permission mode the parent session is in: Claude
// Code ignores an agent file's permissionMode when the parent runs in
// bypassPermissions, acceptEdits or auto mode, so a permission setting
// would not hold. A hook that refuses (exit 2) does.

// HookInput is the part of Claude Code's PreToolUse hook input we read.
type HookInput struct {
	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
	Cwd       string          `json:"cwd"`
}

// HookPolicy is what the hook checks against.
type HookPolicy struct {
	Exe      string // the discuss binary's absolute path
	WorkBase string // the work_dir base, as EnsurePrivateDir returned it
	Home     string // the user's home directory (never a readable root)
}

// HookDecision is the hook's answer. Allow without Explicit means "no
// objection": Claude Code's own permission rules still apply.
type HookDecision struct {
	Allow    bool
	Explicit bool // answer "allow" so the call runs without a prompt
	Reason   string
}

var (
	// nextCmdRe matches `'<exe>' next '<dir>'`, the form NextCommand builds
	nextCmdRe = regexp.MustCompile(`^'([^']+)' next '([^']+)'$`)
	// outboxNameRe matches a file the worker may write in outbox/
	outboxNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}\.(txt|json)$`)
)

// NextCommand is the exact shell command the worker runs to wait for
// messages. The prompt prints it and the hook accepts only this form.
func NextCommand(exe, workDir string) string {
	return shellQuote(filepath.ToSlash(exe)) + " next " + shellQuote(filepath.ToSlash(workDir))
}

// CheckToolUse decides one tool call of the discuss-worker agent.
func CheckToolUse(p HookPolicy, in HookInput) HookDecision {
	switch in.ToolName {
	case "Bash":
		var ti struct {
			Command string `json:"command"`
		}
		json.Unmarshal(in.ToolInput, &ti)
		m := nextCmdRe.FindStringSubmatch(strings.TrimSpace(ti.Command))
		if m == nil || !samePath(m[1], p.Exe) || !isDiscussDir(m[2], p.WorkBase) {
			return deny("the discussion worker may run only the `discuss next` command from its prompt")
		}
		return HookDecision{Allow: true, Explicit: true}

	case "Write":
		var ti struct {
			FilePath string `json:"file_path"`
		}
		json.Unmarshal(in.ToolInput, &ti)
		if !writableByWorker(ti.FilePath, p.WorkBase) {
			return deny("the discussion worker may write only outbox/<name>.txt, outbox/<name>.json and result.md in its discussion directory")
		}
		return HookDecision{Allow: true, Explicit: true}

	case "Read":
		var ti struct {
			FilePath string `json:"file_path"`
		}
		json.Unmarshal(in.ToolInput, &ti)
		if reason := readRefusal(ti.FilePath, in.Cwd, p); reason != "" {
			return deny(reason)
		}
		return HookDecision{Allow: true}
	}
	return deny(fmt.Sprintf("the discussion worker may not use %s", SingleLine(in.ToolName)))
}

func deny(reason string) HookDecision {
	return HookDecision{Reason: reason}
}

// samePath compares two absolute paths after cleaning; case-insensitively
// on Windows, where the file system is.
func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = filepath.Clean(filepath.FromSlash(a)), filepath.Clean(filepath.FromSlash(b))
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// isDiscussDir reports whether dir is <base>/discuss-<id>, given in clean
// form (no "..", no doubled separators).
func isDiscussDir(dir, base string) bool {
	d := filepath.FromSlash(dir)
	if !filepath.IsAbs(d) || filepath.Clean(d) != d {
		return false
	}
	return discussDirNameRe.MatchString(filepath.Base(d)) && samePath(filepath.Dir(d), base)
}

// writableByWorker reports whether path is one of the files the worker
// writes: outbox/<name>.txt|.json or result.md in a discussion directory.
func writableByWorker(path, base string) bool {
	p := filepath.FromSlash(path)
	if !filepath.IsAbs(p) {
		return false
	}
	p = filepath.Clean(p)
	name, parent := filepath.Base(p), filepath.Dir(p)
	if name == "result.md" {
		return isDiscussDir(parent, base)
	}
	return outboxNameRe.MatchString(name) && filepath.Base(parent) == "outbox" &&
		isDiscussDir(filepath.Dir(parent), base)
}

// secretNames are path parts the worker may never read, compared without
// case. A directory name here covers everything below it.
var secretNames = map[string]bool{
	".agent.json": true, ".ssh": true, ".aws": true, ".gnupg": true, ".claude": true,
	".git": true, ".git-credentials": true, ".netrc": true, ".npmrc": true, ".pypirc": true,
	".docker": true, ".kube": true, ".release-signing": true, "credentials": true,
	"credentials.json": true, "secrets": true,
}

// secretPrefixes and secretSuffixes catch key files and .env variants.
var (
	secretPrefixes = []string{".env", "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519"}
	secretSuffixes = []string{".pem", ".key", ".p12", ".pfx", ".kdbx"}
)

// readRefusal returns why the worker may not read path, or "" if it may.
func readRefusal(path, cwd string, p HookPolicy) string {
	f := filepath.FromSlash(path)
	if !filepath.IsAbs(f) {
		return "the discussion worker must give Read an absolute path"
	}
	f = filepath.Clean(f)
	// Follow links, so a link in the project can't point at a secret
	if real, err := filepath.EvalSymlinks(f); err == nil {
		f = real
	}

	for _, part := range strings.Split(filepath.ToSlash(f), "/") {
		lower := strings.ToLower(part)
		if secretNames[lower] {
			return "the discussion worker may not read credentials or configuration files"
		}
		for _, pre := range secretPrefixes {
			if strings.HasPrefix(lower, pre) {
				return "the discussion worker may not read credentials or configuration files"
			}
		}
		for _, suf := range secretSuffixes {
			if strings.HasSuffix(lower, suf) {
				return "the discussion worker may not read credentials or configuration files"
			}
		}
	}

	// Inside a discussion directory (prompt, inbox, transcript)
	for dir := f; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if isDiscussDir(dir, p.WorkBase) {
			return ""
		}
	}
	// Inside the project, unless the "project" is the whole home directory
	// or a drive root, which would open everything
	if root := projectRoot(cwd, p.Home); root != "" && within(f, root) {
		return ""
	}
	return "the discussion worker may read only files in the project or its discussion directory"
}

// projectRoot is cwd if it is a usable root for reads: absolute, and not
// the home directory, one of its parents, or a file system root.
func projectRoot(cwd, home string) string {
	c := filepath.FromSlash(cwd)
	if c == "" || !filepath.IsAbs(c) {
		return ""
	}
	c = filepath.Clean(c)
	if real, err := filepath.EvalSymlinks(c); err == nil {
		c = real
	}
	if c == filepath.Dir(c) {
		return "" // a root such as / or C:\
	}
	if home != "" && within(filepath.Clean(home), c) {
		return "" // the home directory itself, or above it
	}
	return c
}

// within reports whether path is root or below it.
func within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" && !strings.EqualFold(filepath.VolumeName(root), filepath.VolumeName(path)) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// RunHook reads one PreToolUse input from stdin-like data and returns the
// exit code and the text for stdout and stderr, as Claude Code expects:
// exit 2 blocks the call and shows stderr to the agent; exit 0 with a
// permissionDecision of "allow" runs it without asking; exit 0 with no
// output leaves the decision to the normal permission rules.
func RunHook(p HookPolicy, input []byte) (code int, stdout, stderr string) {
	var in HookInput
	if err := json.Unmarshal(input, &in); err != nil {
		return 2, "", "discuss hook: unreadable hook input: " + err.Error()
	}
	d := CheckToolUse(p, in)
	if !d.Allow {
		return 2, "", "Blocked: " + d.Reason
	}
	if !d.Explicit {
		return 0, "", ""
	}
	out, _ := json.Marshal(map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":            "PreToolUse",
			"permissionDecision":       "allow",
			"permissionDecisionReason": "discussion worker protocol",
		},
	})
	return 0, string(out), ""
}

// HomeDir is os.UserHomeDir, or "" if it is unknown.
func HomeDir() string {
	h, _ := os.UserHomeDir()
	return h
}
