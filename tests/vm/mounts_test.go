package sandbox_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	launcherconfig "opencode-sandbox/internal/config"
	"opencode-sandbox/internal/logging"
	"opencode-sandbox/internal/sandbox"

	"github.com/stretchr/testify/require"
	m "github.com/superradcompany/microsandbox/sdk/go"
)

func TestHostFileAndDirectoryMounts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config := filepath.Join(dir, "cli.json")
	require.NoError(t, os.WriteFile(config, []byte(`{"mouse":false}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "host-only"), []byte("private"), 0600))
	skills := filepath.Join(dir, "skills")
	require.NoError(t, os.MkdirAll(filepath.Join(skills, "example"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(skills, "example", "SKILL.md"), []byte("skill contents"), 0600))
	output := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(output, "obsolete"), nil, 0600))
	settings := testSettings(t)
	settings.Files = []launcherconfig.FileSettings{
		{Source: config, Target: "/root/.config/opencode/cli.json"},
		{Source: skills, Target: "/root/.config/opencode/skills", Mode: "mount-ro"},
		{Source: output, Target: "/mnt/shared-output", Mode: "mount-rw"},
	}
	s := prepareSandboxWithSettings(t, newWorktree(t), settings)
	require.Equal(t, `{"mouse":false}`, execInSandbox(t, s, "cat", "/root/.config/opencode/cli.json"))
	require.Equal(t, "skill contents", execInSandbox(t, s, "cat", "/root/.config/opencode/skills/example/SKILL.md"))
	execInSandbox(t, s, "test", "!", "-e", "/root/.config/opencode/host-only")
	execInSandbox(t, s, "bash", "-eu", "-c", `
if printf 'changed' > /root/.config/opencode/cli.json; then exit 1; fi
if touch /root/.config/opencode/skills/new; then exit 1; fi
if rm /root/.config/opencode/skills/example/SKILL.md; then exit 1; fi
`)
	execInSandbox(t, s, "bash", "-eu", "-c", `printf result > /mnt/shared-output/result; rm /mnt/shared-output/obsolete`)
	result, err := os.ReadFile(filepath.Join(output, "result"))
	require.NoError(t, err)
	require.Equal(t, "result", string(result))
	require.NoFileExists(t, filepath.Join(output, "obsolete"))
	contents, err := os.ReadFile(config)
	require.NoError(t, err)
	require.Equal(t, `{"mouse":false}`, string(contents))
	// An editor may atomically replace the host file rather than updating it in place.
	replacement := filepath.Join(dir, "replacement")
	require.NoError(t, os.WriteFile(replacement, []byte(`{"mouse":true}`), 0600))
	require.NoError(t, os.Rename(replacement, config))
	require.Equal(t, `{"mouse":true}`, execInSandbox(t, s, "cat", "/root/.config/opencode/cli.json"))
	require.NoError(t, os.WriteFile(filepath.Join(skills, "new"), []byte("new skill"), 0600))
	require.Equal(t, "new skill", execInSandbox(t, s, "cat", "/root/.config/opencode/skills/new"))
	// The mappings also survive stop/start without any copying.
	require.NoError(t, s.Shutdown())
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	resumed, err := sandbox.Prepare(ctx, s.Worktree, nil, settings)
	require.NoError(t, err)
	defer func() { require.NoError(t, resumed.Close()) }()
	require.Equal(t, `{"mouse":true}`, execInSandbox(t, resumed, "cat", "/root/.config/opencode/cli.json"))

	execInSandbox(t, resumed, "touch", "/root/mount-change-disk-proof")
	require.NoError(t, os.WriteFile(replacement, []byte(`{"mouse":false}`), 0600))
	settings.Files = []launcherconfig.FileSettings{
		{Source: replacement, Target: "/root/.config/opencode/cli.json"},
		{Source: output, Target: "/mnt/shared-output"},
		{Source: skills, Target: "/mnt/new-skills"},
	}
	var messages bytes.Buffer
	ctx = logging.WithLogger(ctx, slog.New(slog.NewTextHandler(&messages, nil)))
	bootID := execInSandbox(t, resumed, "cat", "/proc/sys/kernel/random/boot_id")
	running, err := sandbox.Prepare(ctx, s.Worktree, nil, settings)
	require.NoError(t, err)
	require.Contains(t, messages.String(), "Host file mount changes will apply on VM restart")
	require.Equal(t, bootID, execInSandbox(t, running, "cat", "/proc/sys/kernel/random/boot_id"))
	require.Equal(t, `{"mouse":true}`, execInSandbox(t, running, "cat", "/root/.config/opencode/cli.json"))
	require.Contains(t, execInSandbox(t, running, "cat", guestInstructions), `"/root/.config/opencode/skills"`)
	execInSandbox(t, running, "test", "!", "-e", "/mnt/new-skills")
	require.NoError(t, running.Shutdown())

	// Start outside the launcher: this must use the mounts already saved by Modify.
	handle, err := m.GetSandbox(ctx, s.Name)
	require.NoError(t, err)
	defer func() { require.NoError(t, handle.Close()) }()
	require.NoError(t, handle.EnsureRunning(ctx))
	require.NoError(t, handle.Detach(ctx))
	check, err := handle.Exec(ctx, "bash", []string{"-eu", "-c", `
test "$(cat /root/.config/opencode/cli.json)" = '{"mouse":false}'
test -f /mnt/new-skills/example/SKILL.md
test ! -e /root/.config/opencode/skills/example/SKILL.md
if touch /mnt/shared-output/blocked; then exit 1; fi
`})
	require.NoError(t, err)
	require.Zero(t, check.ExitCode(), "%s", check.Stderr())

	updated, err := sandbox.Prepare(ctx, s.Worktree, nil, settings)
	require.NoError(t, err)
	defer func() { require.NoError(t, updated.Shutdown()) }()
	require.Equal(t, resumed.Name, updated.Name)
	require.Equal(t, `{"mouse":false}`, execInSandbox(t, updated, "cat", "/root/.config/opencode/cli.json"))
	require.Equal(t, "skill contents", execInSandbox(t, updated, "cat", "/mnt/new-skills/example/SKILL.md"))
	instructions := execInSandbox(t, updated, "cat", guestInstructions)
	require.Contains(t, instructions, `"/mnt/new-skills"`)
	require.Contains(t, instructions, `"/mnt/shared-output"`)
	require.NotContains(t, instructions, `"/root/.config/opencode/skills"`)
	execInSandbox(t, updated, "test", "!", "-e", "/root/.config/opencode/skills/example/SKILL.md")
	execInSandbox(t, updated, "test", "-f", "/root/mount-change-disk-proof")
	execInSandbox(t, updated, "bash", "-eu", "-c", `if touch /mnt/shared-output/blocked; then exit 1; fi`)
	require.NoFileExists(t, filepath.Join(output, "blocked"))
}

func TestNoImplicitOpenCodeMounts(t *testing.T) {
	t.Parallel()
	s := startSandbox(t)
	for _, target := range []string{"/root/.config/opencode/opencode.json", "/root/.config/opencode/cli.json", "/root/.config/opencode/AGENTS.md", "/root/.config/opencode/skills"} {
		execInSandbox(t, s, "test", "!", "-e", target)
	}
}
