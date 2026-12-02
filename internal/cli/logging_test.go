package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"opencode-sandbox/internal/logging"

	"github.com/stretchr/testify/require"
)

const testLogRepoID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestLoggingSetupFailureIsNonfatal(t *testing.T) {
	t.Parallel()
	state := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(state, nil, 0600))
	var warnings bytes.Buffer
	ctx, finish := startLogging(context.Background(), state, "/project", testLogRepoID, "launch", &warnings)
	logging.FromContext(ctx).Info("No file available")
	finish(nil)
	require.Contains(t, warnings.String(), "Launcher logging unavailable")
}

func TestLaunchLoggingKeepsAttachedTerminalClear(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	var terminal bytes.Buffer
	console := &launchConsole{output: &terminal}
	ctx, finish := startLogging(t.Context(), state, "/project", testLogRepoID, "launch", console)
	defer finish(nil)
	logger := logging.FromContext(ctx)
	background := logger.With("component", "background")
	logger.Info("Before attach")

	attachErr := errors.New("attach failed")
	err := console.whileAttached(func() error {
		logged := make(chan struct{})
		go func() {
			defer close(logged)
			background.Info("Background progress")
			background.Error("Background failure")
		}()
		<-logged
		require.NotContains(t, terminal.String(), "Background")

		files, err := filepath.Glob(filepath.Join(logging.Directory(state, "/project", testLogRepoID), "*.log"))
		require.NoError(t, err)
		require.Len(t, files, 1)
		records, err := os.ReadFile(files[0])
		require.NoError(t, err)
		require.Contains(t, string(records), "Before attach")
		require.Contains(t, string(records), "Background progress")
		require.Contains(t, string(records), "Background failure")
		return attachErr
	})

	require.ErrorIs(t, err, attachErr)
	logger.Info("After detach")
	require.Contains(t, terminal.String(), "Before attach")
	require.Contains(t, terminal.String(), "After detach")
	require.NotContains(t, terminal.String(), "Background")
}
