package logging

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConsoleProgressAndAttributes(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	start := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	logger := Console(&output, slog.LevelInfo, start).With("workspace", "/project", "pid", 123, "command", "launch", "vm", "example")
	logger.Debug("hidden details")
	connected := slog.NewRecord(start.Add(2320*time.Millisecond), slog.LevelInfo, "VM connected", 0)
	connected.Add("created", true, "duration_ms", 2300, "image", "ubuntu:24.04", "new_field", "retained")
	require.NoError(t, logger.Handler().Handle(t.Context(), connected))
	failed := slog.NewRecord(start.Add(4*time.Second), slog.LevelError, "Operation failed", 0)
	failed.Add("error", errors.New("permission denied"))
	require.NoError(t, logger.Handler().Handle(t.Context(), failed))
	require.Equal(t, "+2.3s INFO VM connected created=true (2.3s) image=ubuntu:24.04 new_field=retained\n+4.0s ERROR Operation failed error=\"permission denied\"\n", output.String())
}

func TestConsoleGroupsAndDerivedHandlers(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	logger := Console(&output, nil, time.Now()).With("component", "test")
	group := logger.WithGroup("operation").With("attempt", 1)
	first := group.With("branch", "first")
	second := group.With("branch", "second")
	first.Info("First", slog.Group("nested", "path", "/my project"), slog.Group("", "inline", true), slog.Attr{}, slog.Group("empty"))
	second.Info("Second")
	logger.Info("Root")
	require.Regexp(t, `^\+\d+\.\ds INFO First component=test operation.attempt=1 operation.branch=first operation.nested.path="/my project" operation.inline=true
\+\d+\.\ds INFO Second component=test operation.attempt=1 operation.branch=second
\+\d+\.\ds INFO Root component=test
$`, output.String())
}

func TestConsoleEscapesControlCharacters(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	Console(&output, nil, time.Now()).Info("message\nnext line", "path", "a\nb")
	require.Regexp(t, `^\+\d+\.\ds INFO "message\\nnext line" path="a\\nb"\n$`, output.String())
}

func TestConsoleConcurrentDerivedHandlers(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	logger := Console(&output, nil, time.Now())
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() { logger.With("worker", i).Info("Working") })
	}
	wg.Wait()
	require.Len(t, bytes.Split(bytes.TrimSpace(output.Bytes()), []byte{'\n'}), 10)
}

func TestConsolePresentationDoesNotChangeJSON(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	state := t.TempDir()
	start := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	logger, closer, err := OpenWithLevel(state, "/project", testRepoID, &output, slog.LevelInfo, start)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })
	logger.Debug("Effective configuration", "settings", "diagnostic detail")
	ready := slog.NewRecord(start.Add(2300*time.Millisecond), slog.LevelInfo, "VM ready", 0)
	ready.Add("vm", "example", "duration_ms", 2300)
	require.NoError(t, logger.Handler().Handle(t.Context(), ready))
	require.Equal(t, "+2.3s INFO VM ready (2.3s)\n", output.String())
	files := logFiles(t, Directory(state, "/project", testRepoID))
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	require.Contains(t, string(data), `"time":"2026-12-02T12:00:02.3Z","level":"INFO","msg":"VM ready"`)
	for _, field := range []string{`"level":"DEBUG"`, `"settings":"diagnostic detail"`, `"workspace":"/project"`, `"pid":`, `"vm":"example"`, `"duration_ms":2300`} {
		require.Contains(t, string(data), field)
	}
}
