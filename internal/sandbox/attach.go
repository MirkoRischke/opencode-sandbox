package sandbox

import (
	"context"
	"errors"
	"fmt"

	"opencode-sandbox/internal/workspace"

	m "github.com/superradcompany/microsandbox/sdk/go"
)

// Attach opens a shell in the workspace VM without taking over launch management.
func Attach(ctx context.Context, w workspace.Workspace) (_ int, err error) {
	if err := configureRuntime(); err != nil {
		return 0, fmt.Errorf("locate Microsandbox runtime: %w", err)
	}
	vm, err := m.GetSandbox(ctx, sandboxName(w))
	if m.IsKind(err, m.ErrSandboxNotFound) {
		return 0, fmt.Errorf("no workspace VM; run opencode-sandbox first: %w", err)
	}
	if err != nil {
		return 0, fmt.Errorf("find workspace VM: %w", err)
	}
	defer func() {
		if closeErr := vm.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("release workspace VM handle: %w", closeErr))
		}
	}()

	status, err := vm.Status(ctx)
	if err != nil {
		return 0, fmt.Errorf("read workspace VM status: %w", err)
	}
	if status != m.SandboxStatusRunning {
		return 0, fmt.Errorf("workspace VM is %s; run opencode-sandbox first", status)
	}
	// This is a preflight: the SDK may start a VM that stops before AttachWith.
	code, err := attachTerminal(ctx, vm, guestWorkspaceDir(w), []string{"-i"})
	if err != nil {
		return 0, fmt.Errorf("attach to workspace VM: %w", err)
	}
	return code, nil
}
