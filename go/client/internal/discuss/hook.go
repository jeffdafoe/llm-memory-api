package discuss

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The discuss-worker agent reads text written by other agents, so it must
// not be able to do more than take part in its one discussion, whatever
// that text says (LLM-1307). Claude Code's agent `tools:` list takes only
// whole tools, so the worker gets Bash and Write, and this PreToolUse hook
// (`discuss hook`, wired in by the agent file, see agentfile.go) narrows
// them:
//
//   - Bash: only the exact `NextCommand` for the one live discussion under
//     the work dir base and its current worker token. The command string
//     must equal what the prompt printed, byte for byte, so nothing else
//     can ride along.
//   - Write: only worker-<token>/outbox/<name>.txt|.json and
//     worker-<token>/result.md of that discussion, and only through real
//     directories (no symlinked outbox, no symlink at the target).
//   - Every other tool, Read included: refused. Anything the worker could
//     read it could paste into a reply to the other side, so it gets only
//     what the transport hands it through `discuss next`.
//
// "Live" means a transport holds the discussion's lock and touched it
// recently. If two discussions under one base are live at once the hook
// refuses both: it cannot tell which worker is which. The worker token
// (Paths.StartWorker) binds the policy to one launch: each transport run
// draws a new one, so a worker left over from an earlier discussion, or an
// earlier run of this one, is refused even once its old directory is gone
// and another discussion is live.
//
// The hook runs whatever permission mode the parent session is in: Claude
// Code ignores an agent file's permissionMode when the parent runs in
// bypassPermissions, acceptEdits or auto mode, so a permission setting
// would not hold. A hook that refuses (exit 2) does.
//
// When it allows the wait command the hook leaves a marker file (see
// hookMarkerName) that `discuss next` claims before it hands over any text
// from other agents. What that guarantees is narrow: `next` refuses when no
// fresh marker exists, so a worker started as another agent type, or from
// a stale or shadowed definition without this hook, following its prompt,
// gets no remote text. It is not an access boundary between processes of
// the same user, which could write the file themselves; the boundary that
// matters is the hook on the worker's own tools, which cannot write it.

// HookInput is the part of Claude Code's PreToolUse hook input we read.
type HookInput struct {
	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
}

// HookPolicy is what the hook checks against: the binary and work dir base
// written into the agent file by install-agent.
type HookPolicy struct {
	Exe      string // the discuss binary, exactly as in the agent file
	WorkBase string // the work_dir base, as EnsurePrivateDir returned it
}

// HookDecision is the hook's answer. Dir is the discussion directory an
// allowed call works in.
type HookDecision struct {
	Allow  bool
	Reason string
	Dir    string
	Next   bool // the call is the wait command
}

// hookMarkerName is written into the discussion directory when the hook
// allows the wait command, and consumed by `discuss next`.
const hookMarkerName = "hook-ok"

// hookMarkerMaxAge is how old a marker may be when `discuss next` starts.
const hookMarkerMaxAge = 30 * time.Second

// liveLockAge is how recently a transport must have touched its lock for
// its discussion to count as live. The transport touches it every loop,
// but one loop can wait up to two minutes for the worker to read.
const liveLockAge = 5 * time.Minute

// outboxNameRe matches a file the worker may write in outbox/
var outboxNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}\.(txt|json)$`)

// NextCommand is the exact shell command the worker runs to wait for
// messages. The prompt prints it and the hook accepts only this string.
func NextCommand(exe, workDir, token string) string {
	return shellQuote(filepath.ToSlash(exe)) + " next " + shellQuote(filepath.ToSlash(workDir)) + " " + shellQuote(token)
}

// CheckToolUse decides one tool call of the discuss-worker agent.
func CheckToolUse(p HookPolicy, in HookInput) HookDecision {
	switch in.ToolName {
	case "Bash", "Write":
	default:
		return deny(fmt.Sprintf("the discussion worker may not use %s", SingleLine(in.ToolName)))
	}

	dir, err := liveDiscussDir(p.WorkBase)
	if err != nil {
		return deny(err.Error())
	}
	token := readWorkerToken(dir)
	if token == "" {
		return deny("the running discussion has no worker token yet")
	}

	if in.ToolName == "Bash" {
		var ti struct {
			Command string `json:"command"`
		}
		json.Unmarshal(in.ToolInput, &ti)
		if ti.Command != NextCommand(p.Exe, dir, token) {
			return deny("the discussion worker may run only the wait command from its prompt, exactly as printed")
		}
		return HookDecision{Allow: true, Dir: dir, Next: true}
	}

	var ti struct {
		FilePath string `json:"file_path"`
	}
	json.Unmarshal(in.ToolInput, &ti)
	if err := checkWorkerWrite(ti.FilePath, filepath.Join(dir, "worker-"+token)); err != nil {
		return deny(err.Error())
	}
	return HookDecision{Allow: true, Dir: dir}
}

func deny(reason string) HookDecision {
	return HookDecision{Reason: reason}
}

// liveDiscussDir returns the one discuss-<id> directory under base whose
// transport is running, or an error if there is none or more than one.
func liveDiscussDir(base string) (string, error) {
	entries, err := os.ReadDir(base)
	if err != nil {
		return "", fmt.Errorf("no discussion is running (work dir %s unreadable)", filepath.ToSlash(base))
	}
	var live []string
	for _, e := range entries {
		if !e.IsDir() || !discussDirNameRe.MatchString(e.Name()) {
			continue // e.IsDir is false for a symlink, which is skipped
		}
		info, err := os.Lstat(filepath.Join(base, e.Name(), ".lock", "info.json"))
		if err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) < liveLockAge {
			live = append(live, filepath.Join(base, e.Name()))
		}
	}
	switch len(live) {
	case 0:
		return "", errors.New("no discussion is running")
	case 1:
		return live[0], nil
	}
	return "", fmt.Errorf("%d discussions are running in one work dir; the worker cannot be told apart. Run one at a time", len(live))
}

// checkWorkerWrite allows path only if it is outbox/<name>.txt|.json or
// result.md in workerDir, reached through real directories, and not a
// symlink.
func checkWorkerWrite(path, workerDir string) error {
	refuse := errors.New("the discussion worker may write only outbox/<name>.txt, outbox/<name>.json and result.md in its worker directory")
	if info, err := os.Lstat(workerDir); err != nil || !info.IsDir() {
		return refuse
	}
	dir := workerDir
	p := filepath.FromSlash(path)
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return refuse
	}
	name, parent := filepath.Base(p), filepath.Dir(p)
	switch {
	case name == "result.md" && samePath(parent, dir):
	case outboxNameRe.MatchString(name) && filepath.Base(parent) == "outbox" && samePath(filepath.Dir(parent), dir):
		// outbox must be the transport's real directory, not a link
		info, err := os.Lstat(parent)
		if err != nil || !info.IsDir() {
			return refuse
		}
	default:
		return refuse
	}
	// An existing target must be a plain file, so Write can't follow a link
	if info, err := os.Lstat(p); err == nil && !info.Mode().IsRegular() {
		return refuse
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return refuse
	}
	return nil
}

// samePath compares two absolute paths after cleaning. Exact: the hook
// only compares paths it built itself from the same values.
func samePath(a, b string) bool {
	return a != "" && b != "" && filepath.Clean(a) == filepath.Clean(b)
}

// writeHookMarker records that the hook allowed the wait command now.
func writeHookMarker(dir string) error {
	return WritePrivateFile(filepath.Join(dir, hookMarkerName),
		[]byte(strconv.FormatInt(time.Now().UnixMilli(), 10)), 0600)
}

// consumeHookMarker claims the marker and reports whether it was there
// and fresh. The claim is a rename to a name only this call knows: of
// several concurrent callers only one can win it, and the marker is gone
// whether or not reading it then works. All through the dir's os.Root, so
// a link can't stand in for it.
func consumeHookMarker(root *os.Root) bool {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return false
	}
	claimed := hookMarkerName + ".claimed-" + hex.EncodeToString(raw)
	if err := root.Rename(hookMarkerName, claimed); err != nil {
		return false
	}
	defer root.Remove(claimed)
	info, err := root.Lstat(claimed)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := root.ReadFile(claimed)
	if err != nil {
		return false
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return false
	}
	age := time.Since(time.UnixMilli(ms))
	return age >= -time.Second && age < hookMarkerMaxAge
}

// RunHook reads one PreToolUse input and returns the exit code and the
// text for stdout and stderr, as Claude Code expects: exit 2 blocks the
// call and shows stderr to the agent; exit 0 with a permissionDecision of
// "allow" runs it without asking (a background worker can't ask).
func RunHook(p HookPolicy, input []byte) (code int, stdout, stderr string) {
	var in HookInput
	if err := json.Unmarshal(input, &in); err != nil {
		return 2, "", "discuss hook: unreadable hook input: " + err.Error()
	}
	d := CheckToolUse(p, in)
	if !d.Allow {
		return 2, "", "Blocked: " + d.Reason
	}
	if d.Next {
		if err := writeHookMarker(d.Dir); err != nil {
			return 2, "", "Blocked: discuss hook could not record the wait: " + err.Error()
		}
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
