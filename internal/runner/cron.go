package runner

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/robfig/cron/v3"
)

// Cron wraps a robfig/cron scheduler that triggers Runner.RunOnce.
type Cron struct {
	cron    *cron.Cron
	runner  *Runner
	logger  *slog.Logger
	trigger TriggerFunc
}

// TriggerFunc is invoked on each cron tick. By default it calls Runner.RunOnce.
// Tests can override it.
type TriggerFunc func(ctx context.Context)

// NewCron builds a scheduler using the given location and schedule expressions.
func NewCron(runner *Runner, schedule []string, trigger TriggerFunc, logger *slog.Logger) (*Cron, error) {
	if trigger == nil {
		trigger = func(ctx context.Context) {
			runner.RunOnce(ctx, "", "")
		}
	}
	if logger == nil {
		logger = slog.Default()
	}
	cl := cronLogger{l: logger}
	c := cron.New(
		cron.WithLogger(cl),
		cron.WithChain(cron.Recover(cl)),
	)
	for i, expr := range schedule {
		if _, err := c.AddFunc(expr, func() {
			defer func() {
				if r := recover(); r != nil {
					logger.Error("cron panic recovered", "panic", fmt.Sprintf("%v", r))
				}
			}()
			logger.Info("cron tick", "schedule_idx", i)
			trigger(context.Background())
		}); err != nil {
			return nil, fmt.Errorf("invalid schedule[%d] %q: %w", i, expr, err)
		}
	}
	return &Cron{cron: c, runner: runner, logger: logger, trigger: trigger}, nil
}

// Start kicks off the scheduler.
func (c *Cron) Start() {
	c.logger.Info("cron starting", "entries", len(c.cron.Entries()))
	c.cron.Start()
}

// Stop halts the scheduler, waiting for in-flight jobs.
func (c *Cron) Stop() context.Context {
	c.logger.Info("cron stopping")
	return c.cron.Stop()
}

// Next returns the next scheduled time after t for the first entry, useful for logs.
func (c *Cron) Next() (string, error) {
	entries := c.cron.Entries()
	if len(entries) == 0 {
		return "", fmt.Errorf("no cron entries")
	}
	return entries[0].Next.Format("2006-01-02 15:04:05"), nil
}

type cronLogger struct{ l *slog.Logger }

func (cl cronLogger) Info(msg string, keysAndValues ...interface{}) {
	cl.l.Info("[cron] "+msg, keysAndValues...)
}
func (cl cronLogger) Error(err error, msg string, keysAndValues ...interface{}) {
	kv := append([]interface{}{"err", err}, keysAndValues...)
	cl.l.Error("[cron] "+msg, kv...)
}
