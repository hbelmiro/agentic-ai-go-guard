// Command go-guard is a Claude Code and Codex hook that auto-allows
// recognized safe go commands and defers everything else to the host's
// normal permission flow.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/hbelmiro/agentic-ai-go-guard/internal/guard"
)

type hookInput struct {
	ToolInput struct {
		Command any `json:"command"`
	} `json:"tool_input"`
}

type claudeResponse struct {
	HookSpecificOutput struct {
		HookEventName      string `json:"hookEventName"`
		PermissionDecision string `json:"permissionDecision"`
	} `json:"hookSpecificOutput"`
}

type codexResponse struct {
	HookSpecificOutput struct {
		HookEventName string `json:"hookEventName"`
		Decision      struct {
			Behavior string `json:"behavior"`
		} `json:"decision"`
	} `json:"hookSpecificOutput"`
}

var validLogLevels = map[string]slog.Level{
	"debug":    slog.LevelDebug,
	"info":     slog.LevelInfo,
	"warning":  slog.LevelWarn,
	"error":    slog.LevelError,
	"critical": slog.LevelError,
}

func setupLogging(level string) (*os.File, error) {
	logDir := os.Getenv("GO_GUARD_LOG_DIR")
	if logDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		logDir = filepath.Join(home, ".agentic-ai-go-guard", "logs")
	}
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, err
	}
	logPath := filepath.Join(logDir, "go_guard.log")
	flags := os.O_APPEND | os.O_CREATE | os.O_WRONLY
	if info, err := os.Stat(logPath); err == nil && info.Size() > 1024*1024 {
		flags |= os.O_TRUNC
	}
	logFile, err := os.OpenFile(logPath, flags, 0o644)
	if err != nil {
		return nil, err
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(logFile, &slog.HandlerOptions{
		Level: validLogLevels[level],
	})))
	return logFile, nil
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("go-guard", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	logLevel := fs.String("log-level", "", "log level: debug, info, warning, error, critical")
	hookTarget := fs.String("hook-target", "claude", "hook target: claude or codex")

	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected argument: %s", fs.Arg(0))
	}

	level := strings.ToLower(*logLevel)
	if _, ok := validLogLevels[level]; !ok {
		return errors.New("--log-level is required and must be debug, info, warning, error, or critical")
	}

	if *hookTarget != "claude" && *hookTarget != "codex" {
		return errors.New("--hook-target must be claude or codex")
	}

	if logFile, err := setupLogging(level); err == nil {
		defer func() {
			_ = logFile.Close()
		}()
	} else {
		fmt.Fprintf(os.Stderr, "go-guard: logging disabled: %v\n", err)
	}

	var input hookInput
	command := ""
	// Host payloads are a few KB; a cap keeps a runaway stdin from
	// ballooning memory. Oversized input degrades to the empty-command path.
	if err := json.NewDecoder(io.LimitReader(stdin, 1024*1024)).Decode(&input); err == nil {
		if cmd, ok := input.ToolInput.Command.(string); ok {
			command = cmd
		}
	} else {
		slog.Warn("failed to parse input", "error", err)
	}

	decision := guard.Ask
	if command != "" {
		decision = guard.EvaluateCommand(command)
	}
	slog.Info("decision", "decision", decision)

	if decision != guard.Allow {
		if !guard.ContainsGoCommand(command) || *hookTarget == "codex" {
			return nil
		}
	}

	switch *hookTarget {
	case "codex":
		if !guard.ContainsGoCommand(command) {
			return nil
		}
		var response codexResponse
		response.HookSpecificOutput.HookEventName = "PermissionRequest"
		response.HookSpecificOutput.Decision.Behavior = "allow"
		return writeJSON(stdout, response)
	default:
		var response claudeResponse
		response.HookSpecificOutput.HookEventName = "PreToolUse"
		response.HookSpecificOutput.PermissionDecision = decision
		return writeJSON(stdout, response)
	}
}

func writeJSON(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := w.Write(append(data, '\n')); err != nil {
		return err
	}
	return nil
}

func main() {
	if err := run(os.Args, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
