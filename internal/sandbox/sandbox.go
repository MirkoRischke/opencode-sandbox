package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	launcherconfig "opencode-sandbox/internal/config"
	"opencode-sandbox/internal/logging"
	"opencode-sandbox/internal/workspace"

	m "github.com/superradcompany/microsandbox/sdk/go"
)

const (
	workspaceVMKind   = "workspace-vm"
	preparationVMKind = "workspace-preparation"
)

type Sandbox struct {
	Name              string
	Worktree          string // Canonical host path for a workspace VM.
	guestDir          string
	vm                *m.Sandbox
	diagnostics       *networkDiagnostics
	logger            *slog.Logger
	stopGitHubRefresh func()
}

func (s *Sandbox) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return logging.FromContext(context.Background())
}

// Prepare resolves an exact directory and prepares its workspace VM.
// GitHub credentials stay in the host proxy; the guest gets only a placeholder.
// When diagnostics are enabled, supply exactly one host diagnostics configuration.
func Prepare(ctx context.Context, directory string, secrets []Secret, settings launcherconfig.Settings, diagnostics ...DiagnosticsOptions) (*Sandbox, error) {
	w, err := workspace.Resolve(ctx, directory)
	if err != nil {
		return nil, err
	}
	return PrepareWorkspace(ctx, w, secrets, settings, diagnostics...)
}

// PrepareWorkspace creates or resumes one VM for an already resolved workspace.
func PrepareWorkspace(ctx context.Context, w workspace.Workspace, secrets []Secret, settings launcherconfig.Settings, diagnostics ...DiagnosticsOptions) (*Sandbox, error) {
	return prepareWorkspace(ctx, w, secrets, settings, loadGitHubAuth, diagnostics)
}

func prepareWorkspace(ctx context.Context, w workspace.Workspace, secrets []Secret, settings launcherconfig.Settings, loadGitHub func(context.Context, *launcherconfig.GitHubSettings, string) (*githubAuth, error), diagnostics []DiagnosticsOptions) (*Sandbox, error) {
	diagnosticOptions, stateDir, err := validatePreparation(w, settings, diagnostics)
	if err != nil {
		return nil, err
	}
	if err := configureRuntime(); err != nil {
		return nil, fmt.Errorf("locate Microsandbox runtime: %w", err)
	}
	s := &Sandbox{Name: sandboxName(w), Worktree: w.Root(), guestDir: guestWorkspaceDir(w), logger: logging.FromContext(ctx).With("vm", sandboxName(w))}
	s.log().Info("Preparing VM")
	started := time.Now().UTC()
	github, err := loadGitHub(ctx, settings.GitHub, githubRepository(w))
	if err != nil {
		return nil, err
	}
	connection, err := connectOrRestore(ctx, s.Name, w, secrets, settings, github, diagnosticOptions, stateDir)
	if err != nil {
		return nil, fmt.Errorf("prepare sandbox: %w", err)
	}
	s.vm = connection.vm
	created := connection.created
	s.log().Info("VM connected", "created", created, "duration_ms", time.Since(started).Milliseconds())
	if settings.Network.Diagnostics {
		s.diagnostics = startNetworkDiagnostics(ctx, s.vm, w.Root(), w.RepositoryID(), started, diagnosticOptions)
	}
	if created {
		if err := s.configureGuest(ctx, settings); err != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			return nil, errors.Join(err, s.Remove(cleanup))
		}
	}
	if connection.refreshMountInstructions {
		if err := s.refreshMountInstructions(ctx); err != nil {
			return nil, errors.Join(err, s.Shutdown())
		}
	}
	if github != nil || connection.refreshGitHubInstructions {
		if err := s.configureGitHubInstructions(ctx, github); err != nil {
			return nil, errors.Join(err, s.Shutdown())
		}
	}
	if err := s.initializeRuntime(ctx, github.secrets(secrets, false)); err != nil {
		return nil, errors.Join(err, s.Shutdown())
	}
	if err := s.recordLaunch(ctx, w, github == nil && connection.refreshGitHubInstructions); err != nil {
		return nil, errors.Join(err, s.Shutdown())
	}
	s.log().Info("VM ready", "duration_ms", time.Since(started).Milliseconds())
	s.startGitHubRefresh(ctx, github, false)
	return s, nil
}

// Validate all host inputs before allocating runtime resources.
func validatePreparation(w workspace.Workspace, settings launcherconfig.Settings, diagnostics []DiagnosticsOptions) (DiagnosticsOptions, string, error) {
	if err := settings.Validate(); err != nil {
		return DiagnosticsOptions{}, "", err
	}
	if err := settings.ValidateFileSources(); err != nil {
		return DiagnosticsOptions{}, "", err
	}
	diagnosticOptions, err := resolveDiagnostics(settings.Network.Diagnostics, diagnostics)
	if err != nil {
		return DiagnosticsOptions{}, "", err
	}
	if err := validateMounts(w, settings); err != nil {
		return DiagnosticsOptions{}, "", err
	}
	stateDir, err := hostStateDirectory()
	if err != nil {
		return DiagnosticsOptions{}, "", err
	}
	if err := validateStateLocation(w, stateDir); err != nil {
		return DiagnosticsOptions{}, "", err
	}
	return diagnosticOptions, stateDir, nil
}

func (s *Sandbox) configureGuest(ctx context.Context, settings launcherconfig.Settings) error {
	if err := s.copyFiles(ctx, settings); err != nil {
		return err
	}
	return s.configureEnvironment(ctx, settings)
}

func sandboxOptions(w workspace.Workspace, settings launcherconfig.Settings, kind string) []m.SandboxOption {
	mounts := workspaceMounts(w)
	mounts["/var/lib/docker"] = m.Mount.Owned(m.OwnedVolumeOptions{
		Kind: m.VolumeKindDisk, SizeMiB: settings.VM.DockerDiskMiB,
	})
	maps.Copy(mounts, fileMounts(settings))
	opts := []m.SandboxOption{
		m.WithImage(settings.VM.Image), m.WithPullPolicy(m.PullPolicyNever),
		m.WithCPUs(settings.VM.CPUs), m.WithMemory(settings.VM.MemoryMiB),
		m.WithRootDisk(m.RootDisk.Managed(settings.VM.RootDiskMiB)),
		m.WithWorkdir(guestWorkspaceDir(w)), m.WithMounts(mounts), m.WithDetached(),
		m.WithNetwork(networkPolicy(settings.Network)), m.WithInterceptTLS(),
		m.WithPortBindings(portBindings(settings.Network.HostToVM)...),
		m.WithLabels(workspaceLabels(w, kind)),
	}
	if settings.Network.Diagnostics {
		opts = append(opts, m.WithLogLevel(m.LogLevelDebug))
	}
	return opts
}

func workspaceLabels(w workspace.Workspace, kind string) map[string]string {
	labels := map[string]string{
		"opencode-sandbox": "",
		"kind":             kind,
		"repository-id":    w.RepositoryID(),
		"repository-name":  w.RepositoryName(),
		"workspace-id":     w.ID(),
		"workspace-name":   filepath.Base(w.Root()),
		"workspace-path":   w.Root(),
	}
	if linked, ok := w.(workspace.GitWorktree); ok {
		labels["linked-worktree"] = "true"
		labels["git-common-dir"] = linked.GitCommonDir()
	}
	return labels
}

func workspaceVMLabelPatch(w workspace.Workspace) m.ModifyOptions {
	patch := m.ModifyOptions{Labels: workspaceLabels(w, workspaceVMKind)}
	if _, linked := patch.Labels["linked-worktree"]; !linked {
		patch.LabelsRemove = []string{"linked-worktree", "git-common-dir"}
	}
	return patch
}

// Record successful VM initialization with a live update: connection options
// do not change persisted labels when resuming an existing VM.
func (s *Sandbox) recordLaunch(ctx context.Context, w workspace.Workspace, clearGitHubLabel bool) error {
	patch := workspaceVMLabelPatch(w)
	patch.Labels["last-launched-at"] = time.Now().UTC().Format(time.RFC3339Nano)
	if clearGitHubLabel {
		patch.LabelsRemove = append(patch.LabelsRemove, githubAppLabel)
	}
	plan, err := s.vm.Modify(ctx, patch)
	if err != nil {
		return fmt.Errorf("record workspace launch labels: %w", err)
	}
	if !plan.Applied {
		return fmt.Errorf("record workspace launch labels: modification not applied")
	}
	return nil
}

// initializeRuntime runs on every launch, including restored and resumed VMs.
func (s *Sandbox) initializeRuntime(ctx context.Context, secrets []Secret) error {
	if err := s.EnsureDocker(ctx); err != nil {
		return err
	}
	githubEnabled := false
	for _, secret := range secrets {
		githubEnabled = githubEnabled || secret.entry.EnvVar == githubTokenEnv
	}
	return s.configureGitHub(ctx, githubEnabled)
}

// initializeProject provisions tools only in disposable snapshot preparation VMs.
func (s *Sandbox) initializeProject(ctx context.Context) error {
	// Trust first: even config discovery parses trust-sensitive environment settings.
	var output bytes.Buffer
	if err := s.Exec(ctx, nil, &output, os.Stderr, "bash", "-eu", "-c", `
mise trust --all >&2
mise config ls --json
`); err != nil {
		return fmt.Errorf("discover project tool configuration: %w", err)
	}
	// The JSON paths are absolute; the display table abbreviates $HOME as ~.
	var configs []struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(output.Bytes(), &configs); err != nil {
		return fmt.Errorf("decode project tool configuration: %w", err)
	}
	for _, cfg := range configs {
		// Ignore the image's global config when deciding whether to install.
		if strings.HasPrefix(cfg.Path, s.guestDir+"/") {
			if err := s.Exec(ctx, nil, os.Stdout, os.Stderr, "mise", "install"); err != nil {
				return fmt.Errorf("initialize project tools: %w", err)
			}
			break
		}
	}
	// Restored VMs can bind another linked worktree here without rerunning setup.
	if err := s.Exec(ctx, nil, os.Stdout, os.Stderr, "mise", "settings", "add", "trusted_config_paths", s.guestDir); err != nil {
		return fmt.Errorf("trust project tool configuration path: %w", err)
	}
	return nil
}

func (s *Sandbox) Exec(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, command ...string) error {
	if len(command) == 0 {
		return fmt.Errorf("missing guest command")
	}
	opts := []m.ExecOption{m.WithExecCwd(s.guestDir)}
	if deadline, ok := ctx.Deadline(); ok {
		opts = append(opts, m.WithExecTimeout(time.Until(deadline)))
	}
	if stdin != nil {
		opts = append(opts, m.WithExecStdinPipe())
	}
	h, err := s.vm.ExecStream(ctx, command[0], command[1:], opts...)
	if err != nil {
		return err
	}
	defer h.Close() //nolint:errcheck // Release the stream after completion or failure; preserve the command result.
	var inputDone chan error
	if stdin != nil {
		sink := h.TakeStdin()
		if sink == nil {
			return fmt.Errorf("guest stdin unavailable")
		}
		defer sink.Close() //nolint:errcheck // Fallback cleanup; the input goroutine checks its own Close error.
		inputDone = make(chan error, 1)
		go func() {
			_, err := io.Copy(sink, stdin)
			inputDone <- errors.Join(err, sink.Close())
		}()
	}
	return receiveCommand(ctx, h.Recv, stdout, stderr, inputDone)
}

// Drain output before reporting the exit status. Input completion is checked
// only after the guest stream finishes; caller-owned handles stay in Exec.
func receiveCommand(ctx context.Context, recv func(context.Context) (*m.ExecEvent, error), stdout, stderr io.Writer, inputDone <-chan error) error {
	exitCode := -1
	var inputErr error
	for {
		event, err := recv(ctx)
		if err != nil {
			return errors.Join(inputErr, err)
		}
		switch event.Kind {
		case m.ExecEventStdout:
			err = writeCommandOutput(stdout, event.Data)
		case m.ExecEventStderr:
			err = writeCommandOutput(stderr, event.Data)
		case m.ExecEventExited:
			exitCode = event.ExitCode
		case m.ExecEventFailed:
			return errors.Join(inputErr, commandFailure("start guest command", event.Failure))
		case m.ExecEventStdinError:
			// Stdin errors are non-terminal: drain output and retain the failure
			// even if the guest subsequently exits successfully.
			inputErr = errors.Join(inputErr, commandFailure("write guest stdin", event.Failure))
		case m.ExecEventDone:
			return errors.Join(inputErr, waitCommandInput(ctx, inputDone), checkExit(exitCode))
		}
		if err != nil {
			return errors.Join(inputErr, err)
		}
	}
}

// The SDK failure payload is not an error. Keep its structured fields available
// through errors.As while adding operation context to its diagnostic message.
type guestExecFailure struct{ m.ExecFailure }

func (e *guestExecFailure) Error() string {
	message := fmt.Sprintf("%s (kind=%q, path=%q, errno_name=%q)", e.Message, e.Kind, e.Path, e.ErrnoName)
	if e.Errno != nil {
		message += " errno=" + strconv.Itoa(*e.Errno)
	}
	return message
}

func commandFailure(operation string, failure *m.ExecFailure) error {
	if failure == nil {
		return fmt.Errorf("%s failed (runtime supplied no failure details)", operation)
	}
	return fmt.Errorf("%s: %w", operation, &guestExecFailure{ExecFailure: *failure})
}

func writeCommandOutput(writer io.Writer, data []byte) error {
	if writer == nil {
		return nil
	}
	_, err := writer.Write(data)
	return err
}

func waitCommandInput(ctx context.Context, done <-chan error) error {
	if done == nil {
		return nil
	}
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("write guest stdin: %w", err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Sandbox) Open(ctx context.Context, command []string) error {
	s.log().Info("Attaching guest terminal")
	// Pass literal arguments, then keep the terminal attached to interactive Bash.
	args := append([]string{"-c", `(exec -- "$@"); exec bash -i`, "sandbox-startup"}, command...)
	code, err := attachTerminal(ctx, s.vm, s.guestDir, args)
	s.log().Info("Guest terminal detached", "exit_code", code, "success", err == nil)
	if err != nil {
		return err
	}
	return checkExit(code)
}

func attachTerminal(ctx context.Context, vm *m.Sandbox, guestDir string, args []string) (int, error) {
	terminalEnv := make(map[string]string)
	for _, key := range []string{"TERM", "COLORTERM"} {
		if value := os.Getenv(key); value != "" {
			terminalEnv[key] = value
		}
	}
	return vm.AttachWith(ctx, "bash", args, m.WithAttachCwd(guestDir), m.WithAttachEnv(terminalEnv))
}

func (s *Sandbox) Remove(ctx context.Context) (err error) {
	s.log().Info("Removing VM")
	defer func() { s.log().Info("VM removal finished", "success", err == nil) }()
	defer func() { err = errors.Join(err, s.Close()) }()
	if s.diagnostics != nil {
		if err := s.Stop(ctx); err != nil {
			return err
		}
	}
	return s.vm.Destroy(ctx)
}

// Close releases the SDK connection without stopping this persistent VM.
func (s *Sandbox) Close() error {
	if s.stopGitHubRefresh != nil {
		s.stopGitHubRefresh()
	}
	s.diagnostics.finish()
	return s.vm.Close()
}

func (s *Sandbox) Stop(ctx context.Context) error {
	if s.stopGitHubRefresh != nil {
		s.stopGitHubRefresh()
	}
	s.log().Info("Stopping VM")
	err := s.vm.Stop(ctx)
	s.diagnostics.finish()
	s.log().Info("VM stop finished", "success", err == nil)
	return err
}

// Shutdown stops the VM without deleting its disk, then releases the connection.
// Cleanup uses an independent deadline, even when the launch context was canceled.
func (s *Sandbox) Shutdown() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stopErr := s.Stop(ctx)
	if stopErr != nil {
		stopErr = fmt.Errorf("stop sandbox: %w", stopErr)
	}
	return errors.Join(stopErr, s.Close())
}

func checkExit(code int) error {
	if code != 0 {
		return &guestExitError{code: code}
	}
	return nil
}

type guestExitError struct{ code int }

func (e *guestExitError) Error() string {
	return fmt.Sprintf("guest command exited with code %d", e.code)
}
