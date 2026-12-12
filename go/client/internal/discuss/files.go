package discuss

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Paths holds all file/directory paths derived from the working directory.
type Paths struct {
	Dir             string // the discuss-<id> working directory
	Inbox           string
	Outbox          string
	LogFile         string
	StateFile       string
	DoneFile        string
	TranscriptFile  string
	IdleTimeoutFile string
	PromptFile      string
	SubagentLog     string // written by `discuss next` for diagnostics
	WaitStart       string // when the worker's current wait began; see Next
	LockDir         string
	LockInfoFile    string
	ResultFile      string
	// WorkerTokenFile holds this run's worker token, and WorkerDir is the
	// worker-<token> directory holding the outbox and result.md the worker
	// writes (see StartWorker). Empty until StartWorker runs.
	WorkerTokenFile string
	WorkerDir       string
}

// InitPaths creates a Paths struct from the working directory.
func InitPaths(workDir string) *Paths {
	lockDir := filepath.Join(workDir, ".lock")
	return &Paths{
		Dir:             workDir,
		WorkerTokenFile: filepath.Join(workDir, "worker-token"),
		Inbox:           filepath.Join(workDir, "inbox"),
		Outbox:          filepath.Join(workDir, "outbox"),
		LogFile:         filepath.Join(workDir, "conversation.log"),
		StateFile:       filepath.Join(workDir, "state.json"),
		DoneFile:        filepath.Join(workDir, "done"),
		TranscriptFile:  filepath.Join(workDir, "transcript.md"),
		IdleTimeoutFile: filepath.Join(workDir, "idle-timeout"),
		PromptFile:      filepath.Join(workDir, "prompt.txt"),
		SubagentLog:     filepath.Join(workDir, "subagent.log"),
		WaitStart:       filepath.Join(workDir, "wait-start"),
		LockDir:         lockDir,
		LockInfoFile:    filepath.Join(lockDir, "info.json"),
		ResultFile:      filepath.Join(workDir, "result.md"),
	}
}

// EnsureDirectories creates the inbox and outbox directories.
func (p *Paths) EnsureDirectories() error {
	if err := os.MkdirAll(p.Inbox, 0700); err != nil {
		return fmt.Errorf("create inbox: %w", err)
	}
	if err := os.MkdirAll(p.Outbox, 0700); err != nil {
		return fmt.Errorf("create outbox: %w", err)
	}
	return nil
}

// CleanWorkDir removes stale files from a previous run. Does NOT touch
// state.json, .lock, or transcript.md — those have their own lifecycle.
func (p *Paths) CleanWorkDir() {
	// Clear inbox and outbox contents
	for _, dir := range []string{p.Inbox, p.Outbox} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}

	// Remove stale control/log files
	staleFiles := []string{"done", "idle-timeout", "subagent.log", "conversation.log", "wait-start",
		"worker-token", hookMarkerName,
		// left by clients before LLM-1307
		"poll.sh", "proxy-headers"}
	workDir := filepath.Dir(p.LogFile)
	for _, name := range staleFiles {
		os.Remove(filepath.Join(workDir, name))
	}
}

// workerTokenRe matches a worker token: 24 hex digits.
var workerTokenRe = regexp.MustCompile(`^[0-9a-f]{24}$`)

// StartWorker gives this run of the transport a new random worker token.
// It removes the worker directories of earlier runs, creates
// worker-<token>/outbox, points Outbox and ResultFile there, and writes the
// token to worker-token for the hook and `discuss next`.
//
// The token binds a worker to one launch (LLM-1307): the prompt's wait
// command and write paths carry it, and the hook allows only the live
// discussion's current token. A worker left over from an earlier
// discussion, or an earlier run of this one, knows only its old token and
// is refused everything.
func (p *Paths) StartWorker() (string, error) {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate worker token: %w", err)
	}
	token := hex.EncodeToString(raw)

	if entries, err := os.ReadDir(p.Dir); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "worker-") && e.Name() != "worker-token" {
				os.RemoveAll(filepath.Join(p.Dir, e.Name()))
			}
		}
	}
	workerDir := filepath.Join(p.Dir, "worker-"+token)
	if err := os.Mkdir(workerDir, 0700); err != nil {
		return "", fmt.Errorf("create %s: %w", workerDir, err)
	}
	if err := os.Mkdir(filepath.Join(workerDir, "outbox"), 0700); err != nil {
		return "", fmt.Errorf("create outbox: %w", err)
	}
	if err := WritePrivateFile(p.WorkerTokenFile, []byte(token), 0600); err != nil {
		return "", fmt.Errorf("write worker token: %w", err)
	}
	p.WorkerDir = workerDir
	p.Outbox = filepath.Join(workerDir, "outbox")
	p.ResultFile = filepath.Join(workerDir, "result.md")
	return token, nil
}

// readWorkerToken returns the worker token in dir, or "" if there is no
// valid one. It reads only a plain file.
func readWorkerToken(dir string) string {
	path := filepath.Join(dir, "worker-token")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil || !workerTokenRe.Match(data) {
		return ""
	}
	return string(data)
}

// IsDone returns true if the done file exists.
func (p *Paths) IsDone() bool {
	_, err := os.Stat(p.DoneFile)
	return err == nil
}

// IsIdleTimeout returns true if the idle-timeout file exists.
func (p *Paths) IsIdleTimeout() bool {
	_, err := os.Stat(p.IdleTimeoutFile)
	return err == nil
}

// WriteDone creates the done file with the given reason.
func (p *Paths) WriteDone(reason string) error {
	return os.WriteFile(p.DoneFile, []byte(reason), 0600)
}

// WriteInboxFile writes a message file to the inbox directory. It writes a
// temporary name without the .txt suffix and renames it, so `discuss next`,
// which reads only *.txt, never sees a half-written file.
func (p *Paths) WriteInboxFile(filename, content string) error {
	tmp := filepath.Join(p.Inbox, filename+".tmp")
	if err := os.WriteFile(tmp, []byte(content), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(p.Inbox, filename))
}

// ReadInboxFiles returns the list of .txt files in the inbox directory.
func (p *Paths) ReadInboxFiles() []string {
	entries, err := os.ReadDir(p.Inbox)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".txt") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	return files
}

// InboxFileExists returns true if a specific inbox file exists.
func (p *Paths) InboxFileExists(filename string) bool {
	_, err := os.Stat(filepath.Join(p.Inbox, filename))
	return err == nil
}

// outboxSettle is how long an outbox file must stay unchanged before the
// transport takes it (a variable so tests can shorten it).
var outboxSettle = time.Second

// OutboxItem is one file the worker wrote to outbox/: a chat message
// (*.txt) or an action (*.json, see actions.go).
type OutboxItem struct {
	Name    string // file name, e.g. "003.json"
	Content string
	Action  bool // true for *.json
}

// NextOutboxItem reads and removes the first outbox file, messages and
// actions together in name order, so a reply written as 004.txt goes out
// before a vote written as 005.json. Empty messages are dropped. ok is
// false when the outbox holds nothing to send.
//
// The worker has no way to write a file and rename it into place, so a
// file it is still writing could be read half-done (or empty, and dropped).
// A file is therefore taken only once it has not changed for outboxSettle;
// a younger one, and every file after it, waits for the next cycle so the
// order holds.
func (p *Paths) NextOutboxItem() (item OutboxItem, ok bool) {
	entries, err := os.ReadDir(p.Outbox)
	if err != nil {
		return OutboxItem{}, false
	}

	var files []string
	for _, e := range entries {
		if e.Type().IsRegular() && (strings.HasSuffix(e.Name(), ".txt") || strings.HasSuffix(e.Name(), ".json")) {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)

	for _, f := range files {
		path := filepath.Join(p.Outbox, f)
		if info, err := os.Lstat(path); err != nil || time.Since(info.ModTime()) < outboxSettle {
			return OutboxItem{}, false
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		os.Remove(path)
		content := string(data)
		if strings.TrimSpace(content) == "" {
			continue
		}
		return OutboxItem{Name: f, Content: content, Action: strings.HasSuffix(f, ".json")}, true
	}

	return OutboxItem{}, false
}

// CheckOutbox returns the next chat message in the outbox and drops any
// action files before it. It is used while shutting down, when only a
// final message still matters.
func (p *Paths) CheckOutbox() (string, bool) {
	for {
		item, ok := p.NextOutboxItem()
		if !ok {
			return "", false
		}
		if !item.Action {
			return item.Content, true
		}
	}
}

// --- State file ---

// TransportState is the JSON structure persisted to state.json.
type TransportState struct {
	Status          string          `json:"status"`
	PID             int             `json:"pid"`
	Heartbeat       string          `json:"heartbeat"`
	TurnCount       int             `json:"turnCount"`
	LastDeliveredID int             `json:"lastDeliveredId"`
	SeenIDs         []int           `json:"seenIds"`
	Ready           bool            `json:"ready"`
	StartedAt       string          `json:"startedAt"`
	Convergence     ConvergenceInfo `json:"convergence"`
}

// ConvergenceInfo is the convergence section of the state file.
type ConvergenceInfo struct {
	State                  string `json:"state"`
	RoundTrips             int    `json:"roundTrips"`
	MaxRounds              int    `json:"maxRounds"`
	ExchangesSinceLastVote int    `json:"exchangesSinceLastVote"`
	RejectedConcludes      int    `json:"rejectedConcludes"`
}

// WriteState atomically writes the state file.
func (p *Paths) WriteState(state *TransportState) {
	state.Heartbeat = time.Now().UTC().Format(time.RFC3339)
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return
	}
	tmp := p.StateFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return
	}
	os.Rename(tmp, p.StateFile)
}

// ReadState reads the state file. Returns nil if it doesn't exist or
// can't be parsed.
func (p *Paths) ReadState() *TransportState {
	data, err := os.ReadFile(p.StateFile)
	if err != nil {
		return nil
	}
	var state TransportState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil
	}
	return &state
}

// --- Lock file ---

// lockInfo is the JSON written inside the lock directory.
type lockInfo struct {
	PID     int   `json:"pid"`
	Started int64 `json:"started"`
}

const lockStaleMs = 30000

// AcquireLock prevents two transport instances from running for the
// same discussion. Uses a PID lockfile inside a lock directory.
func (p *Paths) AcquireLock() error {
	err := os.Mkdir(p.LockDir, 0700)
	if err == nil {
		// Successfully created — write lock info
		return p.writeLockInfo()
	}

	if !os.IsExist(err) {
		return fmt.Errorf("create lock dir: %w", err)
	}

	// Lock dir exists — check if stale via mtime
	info, statErr := os.Stat(p.LockInfoFile)
	if statErr == nil {
		age := time.Since(info.ModTime())
		if age.Milliseconds() < lockStaleMs {
			// Lock is fresh — read PID for error message
			data, _ := os.ReadFile(p.LockInfoFile)
			var li lockInfo
			json.Unmarshal(data, &li)
			return fmt.Errorf("another transport (PID %d) is already running", li.PID)
		}
	}

	// Stale lock — clean up and recreate
	os.Remove(p.LockInfoFile)
	os.Remove(p.LockDir)
	if err := os.Mkdir(p.LockDir, 0700); err != nil {
		return fmt.Errorf("recreate lock dir: %w", err)
	}
	return p.writeLockInfo()
}

func (p *Paths) writeLockInfo() error {
	li := lockInfo{PID: os.Getpid(), Started: time.Now().UnixMilli()}
	data, _ := json.Marshal(li)
	return os.WriteFile(p.LockInfoFile, data, 0600)
}

// TouchLock updates the mtime on the lock info file so it doesn't
// appear stale to other instances.
func (p *Paths) TouchLock() {
	now := time.Now()
	os.Chtimes(p.LockInfoFile, now, now)
}

// ReleaseLock removes the lock directory.
func (p *Paths) ReleaseLock() {
	os.Remove(p.LockInfoFile)
	os.Remove(p.LockDir)
}

// --- Transcript ---

// InitTranscript creates the transcript file with a header.
func (p *Paths) InitTranscript(agent string, others []string) {
	header := fmt.Sprintf("# Discussion: %s <-> %s\n\nStarted: %s\n\n---\n\n",
		agent,
		strings.Join(others, ", "),
		time.Now().UTC().Format("2006-01-02 15:04:05"),
	)
	os.WriteFile(p.TranscriptFile, []byte(header), 0600)
}

// AppendTranscript adds a timestamped speaker entry to the transcript.
func (p *Paths) AppendTranscript(speaker, message string) {
	ts := time.Now().Format("15:04:05")
	entry := fmt.Sprintf("**%s** (%s):\n%s\n\n", speaker, ts, message)
	f, err := os.OpenFile(p.TranscriptFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	f.WriteString(entry)
}

// --- Stale PID cleanup ---

// KillStalePID reads a previous state.json and kills the process if
// it's still alive.
func (p *Paths) KillStalePID() {
	prev := p.ReadState()
	if prev == nil || prev.PID == 0 || prev.PID == os.Getpid() {
		return
	}
	proc, err := os.FindProcess(prev.PID)
	if err != nil {
		return
	}
	// Check if alive (signal 0 doesn't kill, just checks)
	if err := proc.Signal(nil); err != nil {
		return // Not running
	}
	proc.Kill()
}

// --- Helpers ---

// MessageSize returns the size of a message in KB.
func MessageSize(msg string) string {
	kb := float64(len(msg)) / 1024.0
	return fmt.Sprintf("%.1f", kb)
}

// ParseInboxID extracts the numeric message ID from an inbox filename
// like "42.txt". Returns -1 if the filename doesn't match.
func ParseInboxID(filename string) int {
	name := strings.TrimSuffix(filename, ".txt")
	id, err := strconv.Atoi(name)
	if err != nil {
		return -1
	}
	return id
}
