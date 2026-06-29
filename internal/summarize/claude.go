package summarize

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"time"
)

// Config is the subset of config needed to invoke claude -p.
type Config struct {
	Bin        string
	TimeoutSec int
	Model      string // optional; empty = use claude's default
}

// Summarizer wraps `claude -p` invocation.
type Summarizer struct {
	cfg    Config
	logger *slog.Logger
}

func New(cfg Config, logger *slog.Logger) *Summarizer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Summarizer{cfg: cfg, logger: logger}
}

// Summarize asks Claude to summarize the given dialogue transcript.
// promptPreamble is the instruction text; transcript is the raw dialogue to summarize.
// Returns the model's text response.
//
// The prompt is fed via stdin to avoid Windows CreateProcess' 32K command-line
// length limit on long transcripts.
func (s *Summarizer) Summarize(ctx context.Context, promptPreamble, transcript string) (string, error) {
	if strings.TrimSpace(transcript) == "" {
		return "", fmt.Errorf("transcript is empty")
	}

	fullPrompt := promptPreamble
	if !strings.HasSuffix(strings.TrimRight(promptPreamble, " \t\n"), ":") {
		fullPrompt += "\n\n会话增量消息："
	}
	fullPrompt += "\n\n" + transcript

	timeout := time.Duration(s.cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"-p", "--no-session-persistence"}
	if s.cfg.Model != "" {
		args = append([]string{"--model", s.cfg.Model}, args...)
	}

	cmd := exec.CommandContext(cctx, s.cfg.Bin, args...)
	cmd.Stdin = strings.NewReader(fullPrompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	err := cmd.Run()
	duration := time.Since(start)
	if err != nil {
		stderrTrim := strings.TrimSpace(stderr.String())
		// claude (and some gateways) write failure detail to STDOUT, not stderr.
		// Fall back to stdout so the error is actually diagnosable instead of a
		// bare "exit status 1; stderr:".
		detail := stderrTrim
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		s.logger.Error("claude invocation failed",
			"duration", duration.String(),
			"err", err.Error(),
			"detail", truncate(detail, 500))
		if cctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("claude timed out after %s", timeout)
		}
		return "", fmt.Errorf("claude run: %w; output: %s", err, truncate(detail, 300))
	}

	out := strings.TrimSpace(stdout.String())
	s.logger.Debug("claude invocation ok",
		"duration", duration.String(),
		"prompt_chars", len(fullPrompt),
		"output_chars", len(out))
	return out, nil
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
