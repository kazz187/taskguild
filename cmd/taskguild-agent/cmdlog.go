package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	claudeagent "github.com/kazz187/claude-agent-sdk-go"
)

// turnLog writes log entries to a single file per turn in real-time.
// Each method appends to the file immediately so that partial logs
// are available even if the process is interrupted.
type turnLog struct {
	mu   sync.Mutex
	file *os.File
	idx  int // message counter
}

// newTurnLog creates a new turn log file and writes the header.
// If workDir is empty, logging is disabled (all methods become no-ops).
func newTurnLog(workDir, projectID, taskID, label string) *turnLog {
	if workDir == "" {
		return &turnLog{}
	}

	projectDir := projectID
	if projectDir == "" {
		projectDir = "_system"
	}

	taskDir := taskID
	if taskDir == "" {
		taskDir = "_system"
	}

	logDir := filepath.Join(workDir, ".taskguild", "logs", projectDir, taskDir)
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		slog.Warn("failed to create cmd-log directory", "dir", logDir, "error", err)
		return &turnLog{}
	}

	// Rotate old log files to prevent unbounded disk growth.
	const maxLogFiles = 50
	if entries, err := os.ReadDir(logDir); err == nil && len(entries) > maxLogFiles {
		// Entries are sorted by name (timestamp-prefixed), so oldest are first.
		toDelete := len(entries) - maxLogFiles
		for i := range toDelete {
			if entries[i].IsDir() {
				continue
			}

			_ = os.Remove(filepath.Join(logDir, entries[i].Name()))
		}
	}

	ts := time.Now().UTC().Format(time.RFC3339Nano)
	filename := fmt.Sprintf("%s_%s.log", ts, label)
	logPath := filepath.Join(logDir, filename)

	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		slog.Warn("failed to open turn-log file", "path", logPath, "error", err)
		return &turnLog{}
	}

	tl := &turnLog{file: f}
	tl.write(fmt.Sprintf("# Turn log: %s\n# Project: %s\n# Task: %s\n# Label: %s\n", ts, projectID, taskID, label))

	return tl
}

// Close closes the underlying file.
func (tl *turnLog) Close() {
	tl.mu.Lock()
	defer tl.mu.Unlock()

	if tl.file != nil {
		tl.file.Close()
		tl.file = nil
	}
}

// write appends text to the file. Caller must not hold tl.mu.
func (tl *turnLog) write(s string) {
	if tl.file == nil {
		return
	}

	if _, err := tl.file.WriteString(s); err != nil {
		slog.Warn("failed to write to turn-log", "error", err)
	}
}

// writeLocked appends text while holding the lock.
func (tl *turnLog) writeLocked(s string) {
	tl.mu.Lock()
	defer tl.mu.Unlock()

	tl.write(s)
}

func separator() string {
	return "\n" + strings.Repeat("=", 60) + "\n"
}

func ts() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// LogCommandArgs writes command arguments immediately.
func (tl *turnLog) LogCommandArgs(args []string) {
	if tl.file == nil || len(args) == 0 {
		return
	}

	var sb strings.Builder
	sb.WriteString(separator())
	fmt.Fprintf(&sb, "[%s] ## Command Args\n\n", ts())

	for _, arg := range args {
		sb.WriteString(arg)
		sb.WriteString("\n")
	}

	fmt.Fprintf(&sb, "\n# Full command:\n%s\n", strings.Join(args, " "))
	tl.writeLocked(sb.String())
}

// LogStdinMessage writes the stdin JSON message immediately.
func (tl *turnLog) LogStdinMessage(jsonData []byte) {
	if tl.file == nil {
		return
	}

	var sb strings.Builder
	sb.WriteString(separator())
	fmt.Fprintf(&sb, "[%s] ## Stdin Message\n\n", ts())

	var prettyJSON bytes.Buffer

	err := json.Indent(&prettyJSON, jsonData, "", "  ")
	if err == nil {
		sb.WriteString(prettyJSON.String())
	} else {
		sb.Write(jsonData)
	}

	sb.WriteString("\n")
	tl.writeLocked(sb.String())
}

// LogMessage writes a single received message immediately with a timestamp.
func (tl *turnLog) LogMessage(msg claudeagent.Message) {
	if tl.file == nil {
		return
	}

	tl.mu.Lock()
	idx := tl.idx
	tl.idx++
	tl.mu.Unlock()

	data, err := json.Marshal(msg)
	if err != nil {
		tl.writeLocked(fmt.Sprintf("\n[%s] ## Message[%d] (marshal error: %v)\n", ts(), idx, err))
		return
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "\n[%s] ## Message[%d]\n", ts(), idx)

	var prettyJSON bytes.Buffer
	if err := json.Indent(&prettyJSON, data, "", "  "); err == nil {
		sb.WriteString(prettyJSON.String())
	} else {
		sb.Write(data)
	}

	sb.WriteString("\n")
	tl.writeLocked(sb.String())
}

// LogResult writes the final result summary immediately.
func (tl *turnLog) LogResult(result *claudeagent.ResultMessage, queryErr error) {
	if tl.file == nil {
		return
	}

	var sb strings.Builder
	sb.WriteString(separator())
	fmt.Fprintf(&sb, "[%s] ## Final Result\n\n", ts())

	if queryErr != nil {
		fmt.Fprintf(&sb, "### Error\n%v\n\n", queryErr)
	}

	if result == nil {
		sb.WriteString("Result: nil\n")
	} else {
		fmt.Fprintf(&sb, "Session ID: %s\n", result.SessionID)
		fmt.Fprintf(&sb, "Is Error: %v\n", result.IsError)

		if result.StopReason != "" {
			fmt.Fprintf(&sb, "Stop Reason: %s\n", result.StopReason)
		}

		if len(result.Errors) > 0 {
			fmt.Fprintf(&sb, "Errors: %v\n", result.Errors)
		}

		fmt.Fprintf(&sb, "Result Text (%d chars):\n", len(result.Result))
		sb.WriteString(result.Result)
		sb.WriteString("\n")
	}

	tl.writeLocked(sb.String())
}

// runSettleTime is how long to keep reading after the run is over. The CLI
// normally exits well within it; it does not while a background shell command
// (e.g. a dev server) is still running, which must not hold up the task.
const runSettleTime = time.Second

// runQuerySyncWithLog executes a synchronous SDK query and logs the CLI
// command arguments, stdin message, each received message, and the final
// result to a single file per turn in real-time.
//
// With hooks or CanUseTool set, it also waits for background sub-agents and the
// turns Claude runs when they finish.
func runQuerySyncWithLog(
	ctx context.Context,
	prompt any, // string or []map[string]any for image content blocks
	options *claudeagent.ClaudeAgentOptions,
	workDir, projectID, taskID, label string,
) (*claudeagent.QueryResult, error) {
	tl := newTurnLog(workDir, projectID, taskID, label)
	defer tl.Close()

	message := map[string]any{
		"type":               "user",
		"message":            map[string]any{"role": "user", "content": prompt},
		"parent_tool_use_id": nil,
		"session_id":         "default",
	}

	data, err := json.Marshal(message)
	if err != nil {
		return nil, fmt.Errorf("marshal prompt: %w", err)
	}

	client := claudeagent.NewClaudeSDKClient(options)
	if err = client.Connect(ctx); err != nil {
		tl.LogResult(nil, err)
		return nil, err
	}

	defer func() {
		if closeErr := client.Close(); closeErr != nil {
			slog.Warn("failed to close claude client", "error", closeErr)
		}
	}()

	if args := client.CommandArgs(); args != nil {
		tl.LogCommandArgs(args)
		slog.Debug("claude CLI command", "args", strings.Join(args, " "))
	}

	tl.LogStdinMessage(data)

	prompts := make(chan map[string]any, 1)
	prompts <- message

	close(prompts)

	// SendQueryStream returns once the run is over and stdin is closed. Until
	// then the CLI can ask hooks and CanUseTool, however long they take.
	runEnded := make(chan error, 1)

	go func() { runEnded <- client.SendQueryStream(ctx, prompts) }()

	msgs, errs := client.ReceiveMessages(ctx)
	result, err := collectRun(ctx, msgs, errs, runEnded, tl.LogMessage)
	tl.LogResult(result.Result, err)

	return result, err
}

// collectRun reads messages until the CLI exits, or until runSettleTime after
// the run ended with a result. The returned QueryResult is never nil.
//
// Once a result has arrived the error is nil unless ctx is done: a failed run is
// reported by ResultMessage.IsError.
func collectRun(
	ctx context.Context,
	msgs <-chan claudeagent.Message,
	errs <-chan error,
	runEnded <-chan error,
	onMessage func(claudeagent.Message),
) (*claudeagent.QueryResult, error) {
	var (
		messages = make([]claudeagent.Message, 0)
		results  []*claudeagent.ResultMessage
		ended    bool
		settled  <-chan time.Time
	)

	for {
		select {
		case <-ctx.Done():
			return newRunResult(messages, results), ctx.Err()
		case <-settled:
			return newRunResult(messages, results), nil
		case err := <-runEnded:
			runEnded = nil
			ended = true

			if err != nil {
				// The reader reports why the CLI went away.
				slog.Debug("sending the prompt ended with an error", "error", err)
			}
		case msg, ok := <-msgs:
			if !ok {
				return newRunResult(messages, results), runError(ctx, errs, len(results) > 0)
			}

			messages = append(messages, msg)
			onMessage(msg)

			if rm, ok := msg.(*claudeagent.ResultMessage); ok {
				results = append(results, rm)
				settled = nil
			}
		}

		if ended && len(results) > 0 && settled == nil {
			settled = time.After(runSettleTime)
		}
	}
}

// runError returns the error the CLI ended with, once its messages are read.
func runError(ctx context.Context, errs <-chan error, hasResult bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	var parseErr *claudeagent.MessageParseError

	err := <-errs
	if err == nil || errors.As(err, &parseErr) {
		return nil
	}

	if hasResult {
		// Expected after a result with IsError: the CLI then exits non-zero.
		slog.Debug("claude CLI ended with an error after its result", "error", err)
		return nil
	}

	return err
}

// newRunResult builds the QueryResult of a run. Turns that Claude ran for
// finished background sub-agents have results of their own; their texts are
// joined, so that directives such as NEXT_STATUS count whichever turn has them.
func newRunResult(messages []claudeagent.Message, results []*claudeagent.ResultMessage) *claudeagent.QueryResult {
	run := &claudeagent.QueryResult{Messages: messages}
	if len(results) == 0 {
		return run
	}

	last := *results[len(results)-1]
	run.Result = &last

	if last.IsError {
		return run
	}

	var texts []string

	for _, rm := range results {
		if !rm.IsError && rm.Result != "" {
			texts = append(texts, rm.Result)
		}
	}

	last.Result = strings.Join(texts, "\n\n")

	return run
}

// resultErrorText returns the most informative text of a result with IsError.
// Some failures, such as error_max_turns, only fill Errors.
func resultErrorText(rm *claudeagent.ResultMessage) string {
	if rm.Result != "" {
		return rm.Result
	}

	if len(rm.Errors) > 0 {
		return strings.Join(rm.Errors, "; ")
	}

	if rm.Subtype != "" {
		return "Claude returned an error: " + rm.Subtype
	}

	return "Claude returned an error"
}
