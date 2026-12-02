package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	launcherconfig "opencode-sandbox/internal/config"
	"opencode-sandbox/internal/logging"
	"opencode-sandbox/internal/sandbox"
	"opencode-sandbox/internal/workspace"
)

func launch(ctx context.Context, awsRole, awsProfile, awsPolicy *string) (err error) {
	configDir, err := hostConfigDir(os.Getenv("XDG_CONFIG_HOME"), os.Getenv("HOME"))
	if err != nil {
		return err
	}
	stateDir, err := hostStateDir(os.Getenv("XDG_STATE_HOME"), os.Getenv("HOME"))
	if err != nil {
		return err
	}
	paths := launcherconfig.Paths{ConfigDir: configDir, StateDir: stateDir}
	w, err := workspace.Resolve(ctx, ".")
	if err != nil {
		return err
	}
	console := &launchConsole{output: os.Stderr}
	ctx, finish := startLogging(ctx, stateDir, w.Root(), w.RepositoryID(), "launch", console)
	defer func() { finish(err) }()
	logger := logging.FromContext(ctx)
	paths.Logger = logger
	logger.Debug("CLI configuration overrides", "aws_role", awsRole, "aws_profile", awsProfile)
	settings, err := paths.LoadWorkspaceSettings(w.Root(), configApprover())
	if err != nil {
		return err
	}
	if err := applyConsoleLevel(ctx, settings.Logging.ConsoleLevel); err != nil {
		return err
	}
	awsSettings, err := resolveAWSSettings(settings.AWS, awsRole, awsProfile, awsPolicy)
	if err != nil {
		return err
	}
	var policy string
	if awsPolicy != nil {
		policy, err = readAWSPolicy(*awsPolicy)
		if err != nil {
			return err
		}
	}
	settings.AWS = awsSettings
	unlock, err := lockWorkspaceLaunch(stateDir, w.ID())
	if err != nil {
		return err
	}
	defer unlock()
	// Gateway credentials are managed per VM, never loaded from user secrets.
	for name, secret := range settings.Secrets {
		if name == "llm_gateway" || secret.Guest.Env == "LLM_GATEWAY_KEY" {
			delete(settings.Secrets, name)
		}
	}
	logger.Debug("Effective configuration", "settings", settings)
	secrets, err := sandbox.LoadSecrets(settings)
	if err != nil {
		return err
	}
	gateway, err := hostGateway()
	if err != nil {
		return err
	}
	if err := gateway.Ensure(ctx, os.Stderr); err != nil {
		return err
	}
	teamID, err := gateway.EnsureTeam(ctx, w.RepositoryID(), w.RepositoryName())
	if err != nil {
		return err
	}
	key, err := gateway.EnsureKey(ctx, teamID, sandbox.Name(w))
	if err != nil {
		return err
	}
	secrets = sandbox.AddGatewaySecret(secrets, key)
	s, err := sandbox.PrepareWorkspace(ctx, w, secrets, settings, sandbox.DiagnosticsOptions{StateDir: stateDir})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, s.Shutdown()) }()
	awsOptions, err := loadHostAWS(ctx, awsSettings, policy, logger)
	if err != nil {
		return err
	}
	stopAWS, err := s.StartAWS(ctx, awsOptions)
	if err != nil {
		return err
	}
	defer stopAWS()
	return console.whileAttached(func() error {
		return s.Open(ctx, settings.Startup.Command)
	})
}

// Only one launcher can own a workspace VM's session and renew its credentials.
func lockWorkspaceLaunch(stateDir, workspaceID string) (func(), error) {
	dir := filepath.Join(stateDir, "opencode-sandbox", "launch-locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create workspace launch lock directory: %w", err)
	}
	file, err := os.OpenFile(filepath.Join(dir, workspaceID+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open workspace launch lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close() //nolint:errcheck // Closing the unbuffered lock file does not change the acquisition error.
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another launcher already owns this workspace VM: %w", err)
		}
		return nil, fmt.Errorf("lock workspace launch: %w", err)
	}
	return func() { _ = file.Close() }, nil //nolint:errcheck // Closing releases the lock; no buffered data to flush.
}
