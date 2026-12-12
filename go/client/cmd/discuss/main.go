// discuss — Discussion transport binary for the memory API.
//
// Combines the functionality of discuss.js (transport) and
// discuss-launch.js (launcher) into a single binary. In normal mode
// (the default), it spawns itself as a background transport process,
// polls for the prompt file, and outputs its contents to stdout.
// In --transport mode, it runs the transport directly (used when
// the binary re-spawns itself).
//
// Usage:
//
//	discuss create --config .agent.json --topic "..." --other <agent> [--optional <agent>]
//	discuss join --config .agent.json [discussion-id]
//	discuss create --transport --config .agent.json --topic "..." --other <agent>
//	discuss install-agent --config .agent.json
//	discuss next <work-dir>/discuss-<id> <token> (run by the discuss-worker agent)
//	discuss hook --work-dir <work-dir>          (the discuss-worker agent's hook)
//
// The --config flag points to .agent.json which provides agent name,
// passphrase, api_url, and work_dir.
package main

import (
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/client/internal/discuss"
	"github.com/jeffdafoe/llm-memory-api/go/client/internal/selfupdate"
)

// Embed the discussion prompt template into the binary so it doesn't
// need to exist on disk at runtime. The source file lives at
// templates/discussion-prompt.tpl in the repo root — this copy in
// cmd/discuss/ must be kept in sync.
//
//go:embed discussion-prompt.tpl
var embeddedTemplate string

// passphraseEnv carries a --passphrase value from the launcher to the
// transport child it spawns. An environment variable is used instead of
// the child's command line because any local user can read another
// process's command line (ps, /proc/PID/cmdline); its environment is
// readable only by the same user. The child reads it only in --transport
// mode, so a shell that happens to export it doesn't override --config.
const passphraseEnv = "LLM_MEMORY_DISCUSS_PASSPHRASE"

func main() {
	// Check for --version flag before anything else
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Printf("discuss v%s\n", selfupdate.Version)
		os.Exit(0)
	}

	// The worker's wait command and its hook run many times per discussion
	// and must answer fast: no self-update check, no config, no network.
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "next":
			runNext(os.Args[2:])
		case "hook":
			runHook(os.Args[2:])
		}
	}

	// Self-update check
	selfupdate.Check("discuss")

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	command := os.Args[1]
	if command != "create" && command != "join" && command != "install-agent" {
		printUsage()
		os.Exit(1)
	}

	// Parse flags from os.Args[2:]
	args := os.Args[2:]
	opts := parseArgs(args, command)
	if opts.transportMode && opts.passphrase == "" {
		opts.passphrase = os.Getenv(passphraseEnv)
	}
	os.Unsetenv(passphraseEnv)

	// Load config from .agent.json
	cfg := discuss.DefaultConfig()
	cfg.Initiator = (command == "create")

	// Apply CLI overrides before loading config file
	if opts.agent != "" {
		cfg.Agent = opts.agent
	}
	if opts.passphrase != "" {
		cfg.Passphrase = opts.passphrase
	}
	if opts.apiURL != "" {
		cfg.APIURL = opts.apiURL
	}
	if opts.workDir != "" {
		cfg.WorkDirBase = opts.workDir
	}

	if opts.configPath != "" {
		if err := cfg.LoadAgentConfig(opts.configPath); err != nil {
			fmt.Fprintf(os.Stderr, "%s\n", err)
			os.Exit(1)
		}
	}

	if command == "install-agent" {
		runInstallAgent(cfg)
	}

	// Apply remaining options
	cfg.Topic = opts.topic
	cfg.Others = opts.others
	cfg.OptionalParticipants = opts.optional
	cfg.Context = opts.context
	cfg.ContextFile = opts.contextFile
	if opts.mode != "" {
		cfg.Mode = opts.mode
	}
	if opts.maxMessages > 0 {
		cfg.MaxMessages = opts.maxMessages
	}
	if opts.timeoutMinutes > 0 {
		cfg.TimeoutMinutes = opts.timeoutMinutes
	}
	if opts.joinTimeout > 0 {
		cfg.JoinTimeout = opts.joinTimeout
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		os.Exit(1)
	}

	if opts.transportMode {
		// Direct transport mode — run the full discussion lifecycle
		runTransport(cfg, command, opts.discussionID, opts.readyFile)
	} else {
		// Launcher mode — spawn transport as background process, poll for prompt
		runLauncher(cfg, command, opts)
	}
}

// runTransport is the main entry point when running in --transport mode.
// It handles the full discussion lifecycle: login, create/join, wait,
// transport loop, cleanup.
//
// readyFile is set when a launcher started this transport. Once the prompt
// is written, its path goes into readyFile so the launcher can find it.
func runTransport(cfg *discuss.Config, command string, discussionID int, readyFile string) {
	logger := discuss.NewLogger("") // will be set after workDir is known

	// Health check
	healthURL := strings.TrimSuffix(cfg.APIURL, "/v1") + "/health"
	healthURL = strings.TrimSuffix(healthURL, "/") + "/health"
	// Normalize: if APIURL ends with /v1, strip it and add /health
	if strings.HasSuffix(cfg.APIURL, "/v1") {
		healthURL = cfg.APIURL[:len(cfg.APIURL)-3] + "/health"
	} else if strings.HasSuffix(cfg.APIURL, "/v1/") {
		healthURL = cfg.APIURL[:len(cfg.APIURL)-4] + "/health"
	} else {
		healthURL = cfg.APIURL + "/health"
	}

	client := discuss.NewAPIClient(cfg.APIURL, cfg.Agent, cfg.Passphrase, logger)
	if err := client.Get(healthURL); err != nil {
		fmt.Fprintf(os.Stderr, "API at %s is unreachable: %s\n", cfg.APIURL, err)
		os.Exit(1)
	}

	if err := client.Login(); err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		os.Exit(1)
	}

	// Fetch server config for discussion defaults
	discuss.ApplyServerConfig(client, cfg, logger)

	// Setup based on command
	if command == "create" {
		if len(cfg.Others) == 0 {
			fmt.Fprintf(os.Stderr, "create requires at least one --other participant\n")
			os.Exit(1)
		}
		if cfg.Topic == "" {
			fmt.Fprintf(os.Stderr, "create requires --topic\n")
			os.Exit(1)
		}
		var err error
		discussionID, err = discuss.SetupCreate(client, cfg, logger)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Create failed: %s\n", err)
			client.Logout()
			os.Exit(1)
		}
	} else {
		// Join mode
		if discussionID == 0 {
			var err error
			discussionID, err = discuss.AutoDiscoverDiscussion(client, cfg, logger)
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s\n", err)
				client.Logout()
				os.Exit(1)
			}
		}
		var err error
		discussionID, err = discuss.SetupJoin(client, cfg, logger, discussionID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Join failed: %s\n", err)
			client.Logout()
			os.Exit(1)
		}
	}

	// Set workDir now that we have the discussion ID
	cfg.SetWorkDir(discussionID)

	// Check the base dir and discuss-N before writing anything into them:
	// both must be ours (see EnsurePrivateDir), or another user could swap
	// prompt.txt or plant inbox files the worker reads. On Unix, EnsurePrivateDir returns
	// the real (symlink-free) path it checked and only that path is used
	// from here on, and discuss-N must be a plain directory, not a link.
	// (Windows: the path is only made absolute; see workdir_other.go.)
	base, err := discuss.EnsurePrivateDir(filepath.Dir(cfg.WorkDir))
	if err == nil {
		cfg.WorkDir, err = discuss.EnsurePrivateSubdir(base, filepath.Base(cfg.WorkDir))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Work dir: %s\n", err)
		client.Logout()
		os.Exit(1)
	}
	paths := discuss.InitPaths(cfg.WorkDir)
	logger.SetLogFile(paths.LogFile)

	dataTag, err := discuss.NewDataTag()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		client.Logout()
		os.Exit(1)
	}
	cfg.DataTag = dataTag
	if err := paths.EnsureDirectories(); err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		client.Logout()
		os.Exit(1)
	}

	paths.CleanWorkDir()
	paths.KillStalePID()
	if err := paths.AcquireLock(); err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		client.Logout()
		os.Exit(1)
	}
	// A new worker token for this run: the prompt's wait command and write
	// paths carry it, and the agent hook allows only the current one
	workerToken, err := paths.StartWorker()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		paths.ReleaseLock()
		client.Logout()
		os.Exit(1)
	}

	// Wait for all participants
	if err := discuss.WaitForReady(client, discussionID, cfg, logger); err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		paths.ReleaseLock()
		client.Logout()
		os.Exit(1)
	}

	// Signal activity
	client.Post("/agent/activity/start", map[string]interface{}{"agent": cfg.Agent}, nil)

	paths.InitTranscript(cfg.Agent, cfg.OtherAgents())

	// Convergence detection
	others := cfg.OtherAgents()
	convergence := discuss.NewConvergence(
		append([]string{cfg.Agent}, others...),
		cfg.MaxRounds, logger, paths,
	)
	convergence.DataTag = cfg.DataTag

	// Generate prompt. Stop if the write fails: prompt.txt may still hold
	// an earlier run's prompt, and the launcher must never be told to print
	// that one. The worker's only shell command is `discuss next` on this
	// binary and work dir, which the agent hook checks against the same
	// values (NextCommand).
	exe, err := os.Executable()
	if err != nil {
		logger.Log("Find discuss binary: %s", err)
		paths.ReleaseLock()
		client.Logout()
		os.Exit(1)
	}
	nextCmd := discuss.NextCommand(exe, cfg.WorkDir, workerToken)
	if _, err := discuss.GeneratePrompt(cfg, paths, discussionID, nextCmd, logger, embeddedTemplate); err != nil {
		logger.Log("Generate prompt: %s", err)
		paths.ReleaseLock()
		client.Logout()
		os.Exit(1)
	}
	if readyFile != "" {
		if err := writeReadyFile(readyFile, paths.PromptFile); err != nil {
			logger.Log("Could not write ready file %s: %s", readyFile, err)
		}
	}

	// Log summary
	logger.Log("Discussion #%d ready", discussionID)
	logger.Log("Mode: %s, Agent: %s, Others: %s",
		command, cfg.Agent, strings.Join(others, ", "))
	logger.Log("Prompt: %s", paths.PromptFile)

	// Handle clean shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		logger.Log("Shutting down...")
		paths.ReleaseLock()
		client.Logout()
		os.Exit(0)
	}()

	// Create and run transport
	transport := discuss.NewTransport(client, cfg, paths, logger,
		convergence, discussionID)
	transport.RestoreState()
	transport.Run()

	// Save transcript and result
	transport.SaveTranscript()
	transport.SaveResult()

	// Clean exit
	paths.ReleaseLock()
	client.Logout()

	if transport.IsTerminated() {
		os.Exit(2)
	}
	os.Exit(0)
}

// runLauncher spawns the transport as a background process, polls for
// the prompt file, and outputs its contents to stdout.
func runLauncher(cfg *discuss.Config, command string, opts *options) {
	workDir := cfg.WorkDirBase
	if workDir == "" {
		workDir = discuss.DefaultWorkDirBase()
	}
	// Use the checked path from here on (see runTransport)
	workDir, err := discuss.EnsurePrivateDir(workDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Work dir: %s\n", err)
		os.Exit(1)
	}

	// The parent agent starts the worker as the discuss-worker agent, whose
	// hook limits it to the protocol (LLM-1307). Stop before creating or
	// joining anything if that agent is missing or outdated.
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Find discuss binary: %s\n", err)
		os.Exit(1)
	}
	if err := discuss.CheckAgentFile(exe, workDir, opts.configPath); err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		os.Exit(1)
	}

	// Clean up stale context temp files
	entries, _ := os.ReadDir(workDir)
	for _, e := range entries {
		matched, _ := regexp.MatchString(`^discuss-context-\d+\.md$`, e.Name())
		if matched {
			os.Remove(filepath.Join(workDir, e.Name()))
		}
	}

	// If --context-file is provided, copy to a unique temp file
	childArgs := buildChildArgs(command, opts)
	if opts.contextFile != "" {
		uniquePath := filepath.Join(workDir, fmt.Sprintf("discuss-context-%d.md", time.Now().UnixMilli()))
		data, err := os.ReadFile(opts.contextFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "WARNING: Could not copy context file: %s\n", err)
		} else {
			os.WriteFile(uniquePath, data, 0600)
			// Replace context-file in child args
			for i, a := range childArgs {
				if a == "--context-file" && i+1 < len(childArgs) {
					childArgs[i+1] = uniquePath
					break
				}
			}
			fmt.Fprintf(os.Stderr, "Context copied to %s\n", uniquePath)
		}
	}

	logFile := filepath.Join(workDir, "discuss-transport.log")
	os.Remove(logFile) // clear old log

	// The transport tells us where it wrote the prompt through a file in a
	// directory made for this launch only. MkdirTemp picks a name no other
	// launcher has, so two launchers in the same work dir never read each
	// other's file. We remove the directory when we stop waiting, so a
	// transport that finishes after that fails to write instead of leaving
	// a file behind.
	readyDir, err := os.MkdirTemp(workDir, "discuss-ready-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Create ready dir: %s\n", err)
		os.Exit(1)
	}
	readyFile := filepath.Join(readyDir, "prompt-path")

	// Spawn self as background transport process
	transportArgs := append(childArgs, "--transport", "--ready-file", readyFile)

	logFd, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		os.RemoveAll(readyDir)
		fmt.Fprintf(os.Stderr, "Open log file: %s\n", err)
		os.Exit(1)
	}

	cmd := exec.Command(exe, transportArgs...)
	cmd.Env = childEnv(os.Environ(), opts.passphrase)
	cmd.Stdout = logFd
	cmd.Stderr = logFd
	// On Windows, we can't use SysProcAttr for detaching the same way,
	// but the process will outlive us since we exit after reading the prompt.
	if err := cmd.Start(); err != nil {
		logFd.Close()
		os.RemoveAll(readyDir)
		fmt.Fprintf(os.Stderr, "Start transport: %s\n", err)
		os.Exit(1)
	}
	logFd.Close()

	fmt.Fprintf(os.Stderr, "Transport PID: %d\n", cmd.Process.Pid)

	// Release the child so it's not killed when we exit
	cmd.Process.Release()

	// Wait for the transport to name its prompt file, then print it.
	// os.Exit skips deferred calls, so remove the ready dir by hand.
	timeout := 600 * time.Second
	prompt, err := waitForPrompt(workDir, readyFile, opts.discussionID, timeout, 2*time.Second)
	os.RemoveAll(readyDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR: %s\n", err)
		data, _ := os.ReadFile(logFile)
		if len(data) > 0 {
			fmt.Fprintf(os.Stderr, "--- Transport log ---\n%s\n", string(data))
		}
		os.Exit(1)
	}
	fmt.Print(prompt)
	os.Exit(0)
}

// waitForPrompt polls readyFile until the transport writes the prompt path
// into it, checks that path, and returns the prompt file's contents.
//
// The launcher used to find the prompt by searching the transport log for
// "Prompt written to <path>". That log also holds text from the server
// (the discussion topic, participant names, error bodies), so a hostile
// topic could name any local file and the launcher printed it into the
// agent's context (LLM-1282). The ready file is written only by the
// transport, and holds only the path, so no server text reaches it.
// checkPromptPath is a second guard in case that ever changes.
func waitForPrompt(workDir, readyFile string, discussionID int, timeout, interval time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(interval)

		data, err := os.ReadFile(readyFile)
		if errors.Is(err, fs.ErrNotExist) {
			// Not written yet.
			continue
		}
		if err != nil {
			return "", fmt.Errorf("read ready file: %w", err)
		}

		discussDir, err := checkPromptPath(workDir, string(data), discussionID)
		if err != nil {
			return "", err
		}

		// Read through an os.Root opened on the work dir, with a path we
		// build ourselves from the checked directory name. os.Root refuses
		// any path, symlink included, that leads outside workDir, so even
		// a link placed under the work dir cannot redirect the read.
		root, err := os.OpenRoot(workDir)
		if err != nil {
			return "", fmt.Errorf("open work dir: %w", err)
		}
		prompt, err := root.ReadFile(filepath.Join(discussDir, "prompt.txt"))
		root.Close()
		if err != nil {
			return "", fmt.Errorf("read prompt in %s: %w", discussDir, err)
		}
		return string(prompt), nil
	}
	return "", fmt.Errorf("prompt.txt not found after %s", timeout)
}

// discussDirRe matches the per-discussion directory name that
// Config.SetWorkDir builds: "discuss-<id>".
var discussDirRe = regexp.MustCompile(`^discuss-[0-9]+$`)

// checkPromptPath accepts only <workDir>/discuss-<id>/prompt.txt, the
// path the transport builds with Config.SetWorkDir and InitPaths, and
// returns the "discuss-<id>" directory name. When the discussion ID is
// known (join with an explicit ID), the ID must match too.
//
// The path must already be in clean form (filepath.Clean leaves it as is),
// so "..", doubled separators and the like are refused, not repaired. The
// compare is on strings: it works because the launcher and the transport
// build workDir from the same config value.
func checkPromptPath(workDir, promptPath string, discussionID int) (string, error) {
	discussDir := filepath.Dir(promptPath)
	name := filepath.Base(discussDir)
	ok := promptPath != "" &&
		filepath.Clean(promptPath) == promptPath &&
		filepath.Base(promptPath) == "prompt.txt" &&
		filepath.Dir(discussDir) == filepath.Clean(workDir) &&
		discussDirRe.MatchString(name)
	if ok && discussionID > 0 {
		ok = name == fmt.Sprintf("discuss-%d", discussionID)
	}
	if !ok {
		return "", fmt.Errorf("refusing prompt path %q: not %s", promptPath,
			filepath.Join(workDir, "discuss-<id>", "prompt.txt"))
	}
	return name, nil
}

// writeReadyFile writes the prompt path into readyFile for the launcher.
// It writes a temporary file and renames it, so the launcher sees either
// no file or the whole path (rename replaces the name in one step on the
// file systems we run on; Go does not promise this on every platform).
func writeReadyFile(readyFile, promptPath string) error {
	tmp := readyFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(promptPath), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, readyFile)
}

// --- Argument parsing ---

type options struct {
	configPath     string
	topic          string
	others         []string
	optional       []string
	context        string
	contextFile    string
	mode           string
	workDir        string
	maxMessages    int
	timeoutMinutes int
	joinTimeout    int
	agent          string
	passphrase     string
	apiURL         string
	discussionID   int
	transportMode  bool
	readyFile      string // set by the launcher for the transport child
}

func parseArgs(args []string, command string) *options {
	opts := &options{}

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--config":
			if i+1 < len(args) {
				opts.configPath = args[i+1]
				i++
			}
		case "--topic":
			if i+1 < len(args) {
				opts.topic = args[i+1]
				i++
			}
		case "--other":
			if i+1 < len(args) {
				opts.others = append(opts.others, args[i+1])
				i++
			}
		case "--optional":
			if i+1 < len(args) {
				opts.optional = append(opts.optional, args[i+1])
				i++
			}
		case "--context":
			if i+1 < len(args) {
				opts.context = args[i+1]
				i++
			}
		case "--context-file":
			if i+1 < len(args) {
				opts.contextFile = args[i+1]
				i++
			}
		case "--mode":
			if i+1 < len(args) {
				opts.mode = args[i+1]
				i++
			}
		case "--work-dir":
			if i+1 < len(args) {
				opts.workDir = args[i+1]
				i++
			}
		case "--max-messages":
			if i+1 < len(args) {
				opts.maxMessages, _ = strconv.Atoi(args[i+1])
				i++
			}
		case "--timeout":
			if i+1 < len(args) {
				opts.timeoutMinutes, _ = strconv.Atoi(args[i+1])
				i++
			}
		case "--join-timeout":
			if i+1 < len(args) {
				opts.joinTimeout, _ = strconv.Atoi(args[i+1])
				i++
			}
		case "--agent":
			if i+1 < len(args) {
				opts.agent = args[i+1]
				i++
			}
		case "--passphrase":
			if i+1 < len(args) {
				opts.passphrase = args[i+1]
				i++
			}
		case "--api-url":
			if i+1 < len(args) {
				opts.apiURL = args[i+1]
				i++
			}
		case "--transport":
			opts.transportMode = true
		case "--ready-file":
			if i+1 < len(args) {
				opts.readyFile = args[i+1]
				i++
			}
		default:
			// Bare numeric argument for join command = discussion ID
			if command == "join" && opts.discussionID == 0 {
				if id, err := strconv.Atoi(args[i]); err == nil {
					opts.discussionID = id
				}
			}
		}
	}

	return opts
}

// buildChildArgs reconstructs the CLI arguments for the child transport
// process, preserving all flags from the original invocation except
// --passphrase, which goes through childEnv instead.
func buildChildArgs(command string, opts *options) []string {
	args := []string{command}
	if opts.configPath != "" {
		args = append(args, "--config", opts.configPath)
	}
	if opts.topic != "" {
		args = append(args, "--topic", opts.topic)
	}
	for _, o := range opts.others {
		args = append(args, "--other", o)
	}
	for _, o := range opts.optional {
		args = append(args, "--optional", o)
	}
	if opts.context != "" {
		args = append(args, "--context", opts.context)
	}
	if opts.contextFile != "" {
		args = append(args, "--context-file", opts.contextFile)
	}
	if opts.mode != "" {
		args = append(args, "--mode", opts.mode)
	}
	if opts.workDir != "" {
		args = append(args, "--work-dir", opts.workDir)
	}
	if opts.maxMessages > 0 {
		args = append(args, "--max-messages", strconv.Itoa(opts.maxMessages))
	}
	if opts.timeoutMinutes > 0 {
		args = append(args, "--timeout", strconv.Itoa(opts.timeoutMinutes))
	}
	if opts.joinTimeout > 0 {
		args = append(args, "--join-timeout", strconv.Itoa(opts.joinTimeout))
	}
	if opts.agent != "" {
		args = append(args, "--agent", opts.agent)
	}
	if opts.apiURL != "" {
		args = append(args, "--api-url", opts.apiURL)
	}
	if opts.discussionID > 0 {
		args = append(args, strconv.Itoa(opts.discussionID))
	}
	return args
}

// childEnv returns the environment for the transport child: the parent's
// environment without any inherited passphraseEnv, plus passphraseEnv set
// to the --passphrase value when one was given.
func childEnv(parent []string, passphrase string) []string {
	env := make([]string, 0, len(parent)+1)
	for _, kv := range parent {
		if !strings.HasPrefix(kv, passphraseEnv+"=") {
			env = append(env, kv)
		}
	}
	if passphrase != "" {
		env = append(env, passphraseEnv+"="+passphrase)
	}
	return env
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `Usage: discuss create --config .agent.json --topic "..." --other <agent>
       discuss join --config .agent.json [discussion-id]
       discuss install-agent --config .agent.json

create and join spawn a discussion transport as a background process, wait
for the prompt file, and output its contents to stdout. join accepts only
discussions started by an agent of your own account, or by one listed in
.agent.json's "discuss_allow" ("*" for anyone).

install-agent writes the discuss-worker agent file for Claude Code
(~/.claude/agents/discuss-worker.md). create and join refuse to start until
it is installed, and after an update asks for it to be written again.

Options:
  --config <path>       Path to .agent.json
  --topic <text>        Discussion topic (required for create)
  --other <agent>       Required participant (repeatable)
  --optional <agent>    Optional participant (repeatable)
  --context <text>      Discussion context
  --context-file <path> Read context from file
  --mode <mode>         Discussion mode: realtime or async (default: realtime)
  --work-dir <path>     Working directory base
  --max-messages <n>    Max messages before timeout (default: 200)
  --timeout <minutes>   Max duration in minutes (default: 120)
  --join-timeout <sec>  Seconds to wait for invitation (default: 300)
  --agent <name>        Override agent name from config
  --passphrase <text>   Override passphrase from config (visible to other
                        local users in the process list; prefer --config)
  --api-url <url>       Override API URL from config
`)
}

// runInstallAgent writes the discuss-worker agent file for this binary and
// the configured work dir base, then exits.
func runInstallAgent(cfg *discuss.Config) {
	base := cfg.WorkDirBase
	if base == "" {
		base = discuss.DefaultWorkDirBase()
	}
	// The same checked path the launcher and transport use, so the hook's
	// work dir matches theirs
	base, err := discuss.EnsurePrivateDir(base)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Work dir: %s\n", err)
		os.Exit(1)
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Find discuss binary: %s\n", err)
		os.Exit(1)
	}
	path, err := discuss.InstallAgentFile(exe, base)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		os.Exit(1)
	}
	fmt.Printf("Installed the %s agent: %s\n", discuss.WorkerAgentName, path)
	os.Exit(0)
}

// runNext is `discuss next <dir> <token>`: wait for inbox files and print
// them.
func runNext(args []string) {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "Usage: discuss next <work-dir>/discuss-<id> <worker-token>")
		os.Exit(1)
	}
	if _, err := discuss.Next(args[0], args[1], discuss.DefaultNextOptions(), os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// runHook is `discuss hook --work-dir <base> --exe <path>`: the
// discuss-worker agent's PreToolUse hook. It reads the tool call from stdin
// and allows or blocks it (see discuss.CheckToolUse). --exe is the binary
// path exactly as the agent file and the prompt's wait command spell it.
func runHook(args []string) {
	var workBase, exe string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--work-dir" && i+1 < len(args):
			workBase = args[i+1]
			i++
		case args[i] == "--exe" && i+1 < len(args):
			exe = args[i+1]
			i++
		}
	}
	if workBase == "" || exe == "" {
		fmt.Fprintln(os.Stderr, "discuss hook: --work-dir and --exe are required; run discuss install-agent again")
		os.Exit(2)
	}
	input, err := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	if err != nil {
		fmt.Fprintf(os.Stderr, "discuss hook: read input: %s\n", err)
		os.Exit(2)
	}
	code, stdout, stderr := discuss.RunHook(discuss.HookPolicy{
		Exe: filepath.FromSlash(exe), WorkBase: filepath.FromSlash(workBase),
	}, input)
	if stdout != "" {
		fmt.Fprintln(os.Stdout, stdout)
	}
	if stderr != "" {
		fmt.Fprintln(os.Stderr, stderr)
	}
	os.Exit(code)
}
