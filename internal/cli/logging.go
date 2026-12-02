package cli

import (
	"context"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"opencode-sandbox/internal/logging"
	"opencode-sandbox/internal/workspace"
)

// launchConsole gates the console destination without affecting the file logger.
type launchConsole struct {
	output io.Writer
	mu     sync.Mutex
	paused bool
}

func (c *launchConsole) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused {
		return len(p), nil
	}
	return c.output.Write(p)
}

func (c *launchConsole) whileAttached(attach func() error) error {
	c.setPaused(true)
	defer c.setPaused(false)
	return attach()
}

func (c *launchConsole) setPaused(paused bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paused = paused
}

// startLogging is best-effort: logging errors must not block workspace operations.
func startLogging(ctx context.Context, stateDir, root, repositoryID, command string, warnings io.Writer) (context.Context, func(error)) {
	var level slog.Leveler = slog.LevelInfo
	start := time.Now()
	e, ok := ctx.Value(executionKey{}).(*execution)
	if ok {
		level = &e.level
		start = e.start
	}
	logger, closer, err := logging.OpenWithLevel(stateDir, root, repositoryID, warnings, level, start)
	if err != nil {
		logger.Warn("Launcher logging unavailable", "error", err)
	}
	logger = logger.With("command", command)
	if e != nil && e.managed {
		e.logger = logger
		e.closers = append(e.closers, closer)
	}
	ctx = logging.WithLogger(ctx, logger)
	version, revision := "unknown", "unknown"
	if info, ok := debug.ReadBuildInfo(); ok {
		version = info.Main.Version
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				revision = setting.Value
			}
		}
	}
	started := time.Now()
	logger.Debug("Invocation started", "version", version, "revision", revision)
	return ctx, func(err error) {
		if err != nil {
			logger.Debug("Invocation finished", "success", false, "duration_ms", time.Since(started).Milliseconds())
		} else {
			logger.Debug("Invocation finished", "duration_ms", time.Since(started).Milliseconds())
		}
		if e == nil || !e.managed {
			_ = closer.Close() //nolint:errcheck // The log writer reports close failures itself.
		}
	}
}

// logWorkspaceOperation also supports --all from an ordinary non-Git directory.
func logWorkspaceOperation(ctx context.Context, command string, warnings io.Writer, operation func(context.Context) error) (err error) {
	w, resolveErr := workspace.Resolve(ctx, ".")
	if resolveErr != nil {
		logging.FromContext(ctx).Warn("Launcher logging unavailable", "error", resolveErr)
		return operation(ctx)
	}
	stateDir, stateErr := hostStateDir(os.Getenv("XDG_STATE_HOME"), os.Getenv("HOME"))
	if stateErr != nil {
		logging.FromContext(ctx).Warn("Launcher logging unavailable", "error", stateErr)
		return operation(ctx)
	}
	ctx, finish := startLogging(ctx, stateDir, w.Root(), w.RepositoryID(), command, warnings)
	defer func() { finish(err) }()
	return operation(ctx)
}
