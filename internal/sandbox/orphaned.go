package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"opencode-sandbox/internal/logging"
	"opencode-sandbox/internal/workspace"

	m "github.com/superradcompany/microsandbox/sdk/go"
)

// OrphanedVM describes a stopped managed VM whose linked worktree is gone.
type OrphanedVM struct {
	Name, WorktreePath string
}

// OrphanedVMs previews the stopped linked-worktree VMs eligible for removal.
func OrphanedVMs(ctx context.Context, directory string, all bool) ([]OrphanedVM, error) {
	candidates, repositoryID, err := orphanSearch(ctx, directory, all)
	if err != nil {
		return nil, err
	}
	defer closeVMs(ctx, candidates)
	var result []OrphanedVM
	for _, vm := range candidates {
		if path, _ := orphanedWorktree(ctx, vm, repositoryID); path != "" {
			result = append(result, OrphanedVM{Name: vm.Name(), WorktreePath: path})
		}
	}
	return result, ctx.Err()
}

// RemoveOrphaned deletes only stopped VMs for absent, unregistered linked worktrees.
func RemoveOrphaned(ctx context.Context, directory string, all bool, observers ...RemovalObserver) error {
	candidates, repositoryID, err := orphanSearch(ctx, directory, all)
	if err != nil {
		return err
	}
	defer closeVMs(ctx, candidates)
	var errs []error
	for _, vm := range candidates {
		if ctx.Err() != nil {
			break
		}
		path, owner := orphanedWorktree(ctx, vm, repositoryID)
		if path == "" {
			continue
		}
		removed, err := removeOrphanedVM(ctx, vm, workspaceSnapshot{id: owner, name: filepath.Base(path)})
		if err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", vm.Name(), err))
		} else if removed {
			notifyRemoval(observers, vm.Name(), nil)
		}
	}
	return errors.Join(append(errs, ctx.Err())...)
}

func removeOrphanedVM(ctx context.Context, vm *m.Sandbox, repo workspaceSnapshot) (bool, error) {
	// The SDK's stopped-only removal takes a name. Hold the same lock as
	// workspace creation and recheck the original handle before using that name.
	unlock, err := repo.lock()
	if err != nil {
		return false, err
	}
	defer unlock()
	if path, _ := orphanedWorktree(ctx, vm, repo.id); path == "" {
		return false, nil
	}
	err = m.SandboxCtx(vm.Context()).Remove(ctx, vm.Name())
	if m.IsKind(err, m.ErrSandboxStillRunning) || m.IsKind(err, m.ErrSandboxNotFound) || m.IsKind(err, m.ErrSandboxReplaced) {
		return false, nil
	}
	return err == nil, err
}

func orphanSearch(ctx context.Context, directory string, all bool) ([]*m.Sandbox, string, error) {
	var repositoryID string
	labels := map[string]string{"opencode-sandbox": "", "kind": "workspace-vm"}
	if !all {
		var err error
		repositoryID, err = workspace.CurrentGitRepositoryID(ctx, directory)
		if err != nil {
			return nil, "", fmt.Errorf("--orphaned requires a Git repository unless --all is used: %w", err)
		}
		labels["repository-id"] = repositoryID
	}
	vms, err := listVMs(ctx, labels)
	return vms, repositoryID, err
}

func orphanedWorktree(ctx context.Context, vm *m.Sandbox, repositoryID string) (path, owner string) {
	status, err := vm.Status(ctx)
	if err != nil {
		logging.FromContext(ctx).Warn("Could not check VM status", "vm", vm.Name(), "error", err)
		return "", ""
	}
	if status != m.SandboxStatusStopped {
		return "", ""
	}
	config, err := vm.Config(ctx)
	if err != nil {
		logging.FromContext(ctx).Warn("Could not check VM labels", "vm", vm.Name(), "error", err)
		return "", ""
	}
	path, err = missingLinkedWorktree(ctx, config.Spec.Labels, repositoryID)
	if err != nil {
		logging.FromContext(ctx).Warn("Could not check former worktree", "vm", vm.Name(), "error", err)
	}
	return path, config.Spec.Labels["repository-id"]
}

func missingLinkedWorktree(ctx context.Context, labels map[string]string, repositoryID string) (string, error) {
	path, commonDir, owner := labels["workspace-path"], labels["git-common-dir"], labels["repository-id"]
	if labels["kind"] != "workspace-vm" || !filepath.IsAbs(path) || !filepath.IsAbs(commonDir) ||
		owner != workspace.GitRepositoryID(commonDir) || (repositoryID != "" && owner != repositoryID) {
		return "", nil
	}
	if missing, err := missingWorktreePath(path); err != nil || !missing {
		return "", err
	}
	paths, err := workspace.ListedWorktrees(ctx, commonDir)
	if err != nil {
		return "", err
	}
	if paths[filepath.Clean(path)] {
		return "", nil
	}
	// A worktree may have been created while Git was listing its registry.
	if missing, err := missingWorktreePath(path); err != nil || !missing {
		return "", err
	}
	return path, nil
}

func missingWorktreePath(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect worktree path %q: %w", path, err)
	}
	return false, nil
}
