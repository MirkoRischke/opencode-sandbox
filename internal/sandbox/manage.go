package sandbox

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"opencode-sandbox/internal/logging"
	"opencode-sandbox/internal/workspace"

	m "github.com/superradcompany/microsandbox/sdk/go"
)

type VMInfo struct {
	Name   string
	Status m.SandboxStatus
}

// List returns all labeled VMs, including stopped VMs, sorted by name.
func List(ctx context.Context) ([]VMInfo, error) {
	vms, err := listManagedVMs(ctx)
	if err != nil {
		return nil, err
	}
	defer closeVMs(ctx, vms)
	result := make([]VMInfo, 0, len(vms))
	for _, vm := range vms {
		status, err := vm.Status(ctx)
		if m.IsKind(err, m.ErrSandboxNotFound) || m.IsKind(err, m.ErrSandboxReplaced) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read VM status for %s: %w", vm.Name(), err)
		}
		result = append(result, VMInfo{Name: vm.Name(), Status: status})
	}
	return result, nil
}

func listManagedVMs(ctx context.Context) ([]*m.Sandbox, error) {
	return listVMs(ctx, map[string]string{"opencode-sandbox": ""})
}

func listVMs(ctx context.Context, labels map[string]string) ([]*m.Sandbox, error) {
	if err := configureRuntime(); err != nil {
		return nil, fmt.Errorf("locate Microsandbox runtime: %w", err)
	}
	var vms []*m.Sandbox
	cursor := ""
	for {
		opts := []m.SandboxListOption{m.WithListLabels(labels)}
		if cursor != "" {
			opts = append(opts, m.WithListCursor(cursor))
		}
		page, err := m.ListSandboxesWith(ctx, opts...)
		if err != nil {
			closeVMs(ctx, vms)
			return nil, fmt.Errorf("list managed VMs: %w", err)
		}
		vms = append(vms, page.Sandboxes...)
		if page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	sort.Slice(vms, func(i, j int) bool { return vms[i].Name() < vms[j].Name() })
	return vms, nil
}

func closeVMs(ctx context.Context, vms []*m.Sandbox) {
	for _, vm := range vms {
		if err := vm.Close(); err != nil {
			logging.FromContext(ctx).Warn("Could not release VM handle", "vm", vm.Name(), "error", err)
		}
	}
}

// Remove stops and deletes only the VM for the exact directory.
// Missing VMs are a no-op; workspace snapshots are left untouched.
func Remove(ctx context.Context, directory string, observers ...RemovalObserver) error {
	w, err := workspace.Resolve(ctx, directory)
	if err != nil {
		return err
	}
	vms, err := listManagedVMs(ctx)
	if err != nil {
		return err
	}
	defer closeVMs(ctx, vms)
	name := sandboxName(w)
	for _, vm := range vms {
		if vm.Name() == name {
			if err := vm.Destroy(ctx, m.WithDestroyTimeout(30*time.Second)); err != nil {
				return fmt.Errorf("remove %s: %w", name, err)
			}
			notifyRemoval(observers, name, nil)
			return nil
		}
	}
	return nil
}

// RemoveAll stops and deletes all labeled VMs, attempting every target on failure.
func RemoveAll(ctx context.Context, observers ...RemovalObserver) error {
	// Collect all pages before deleting, so removal cannot disturb pagination.
	vms, err := listManagedVMs(ctx)
	if err != nil {
		return err
	}
	defer closeVMs(ctx, vms)
	var errs []error
	for _, vm := range vms {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := vm.Destroy(ctx, m.WithDestroyTimeout(30*time.Second)); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", vm.Name(), err))
			continue
		}
		notifyRemoval(observers, vm.Name(), nil)
	}
	return errors.Join(errs...)
}
