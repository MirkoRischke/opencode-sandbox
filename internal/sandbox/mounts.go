package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"

	"opencode-sandbox/internal/config"
	"opencode-sandbox/internal/logging"
	"opencode-sandbox/internal/workspace"

	m "github.com/superradcompany/microsandbox/sdk/go"
)

const fileMountTargetsLabel = "file-mount-targets"
const noFileMountTargets = "{}"

func guestWorkspaceDir(w workspace.Workspace) string {
	// All checkouts sharing a baseline must bind the workspace at the same path.
	return path.Join("/root/workspace", w.RepositoryName())
}

func validateMounts(w workspace.Workspace, settings config.Settings) error {
	reservedPaths := []string{"/var/lib/docker", "/proc", "/sys", "/dev", sandboxConfigDir,
		"/run/opencode-sandbox", "/var/run/opencode-sandbox", "/var/log/opencode-sandbox"}
	for _, mount := range w.Mounts(guestWorkspaceDir(w)) {
		reservedPaths = append(reservedPaths, mount.Target)
	}
	for i, mount := range settings.Files {
		for _, reserved := range reservedPaths {
			if config.MountTargetsOverlap(mount.Target, reserved) {
				return fmt.Errorf("files[%d].target %q overlaps launcher/runtime mount %q", i, mount.Target, reserved)
			}
		}
	}
	for i, entry := range settings.State {
		for _, reserved := range reservedPaths {
			if config.MountTargetsOverlap(entry.Target, reserved) {
				return fmt.Errorf("state[%d].target %q overlaps launcher/runtime mount %q", i, entry.Target, reserved)
			}
		}
	}
	return nil
}

func workspaceMounts(w workspace.Workspace) map[string]m.MountConfig {
	mounts := map[string]m.MountConfig{}
	owner := m.MountOptions{Owner: &m.MountOwner{UID: 0, GID: 0}}
	for _, mount := range w.Mounts(guestWorkspaceDir(w)) {
		mounts[mount.Target] = m.Mount.Bind(mount.Source, owner)
	}
	return mounts
}

func fileMounts(settings config.Settings) map[string]m.MountConfig {
	mounts := make(map[string]m.MountConfig)
	for _, mount := range settings.Files {
		if mount.IsCopy() {
			continue
		}
		mounts[mount.Target] = m.Mount.Bind(mount.Source, m.MountOptions{
			Readonly: !mount.IsWritableMount(), Owner: &m.MountOwner{UID: 0, GID: 0},
		})
	}
	return mounts
}

// A target's kind is recorded at configuration time because the host path
// might be gone or have changed kind by the time the VM is next launched.
func fileMountKinds(mounts map[string]m.MountConfig) (map[string]bool, error) {
	directories := make(map[string]bool, len(mounts))
	for target, mount := range mounts {
		info, err := os.Stat(mount.Bind)
		if err != nil {
			return nil, fmt.Errorf("inspect host file mount %q: %w", target, err)
		}
		directories[target] = info.IsDir()
	}
	return directories, nil
}

func encodeFileMountKinds(directories map[string]bool) string {
	data, _ := json.Marshal(directories) //nolint:errcheck // A map of strings to bool always marshals.
	return string(data)
}

func reconcileFileMounts(ctx context.Context, vm *m.Sandbox, status m.SandboxStatus, stored *m.SandboxConfigInspection, settings config.Settings) error {
	// Only VMs that record [[files]] ownership can distinguish its mounts from other binds.
	recorded, tracked := stored.Spec.Labels[fileMountTargetsLabel]
	if !tracked {
		return nil
	}
	desired := fileMounts(settings)
	if len(desired) == 0 && recorded == noFileMountTargets {
		return nil
	}
	patch, err := fileMountPatch(stored, recorded, desired)
	if err != nil {
		return err
	}
	// Stage before credential reconciliation, which can restart a running VM.
	plan, err := vm.Modify(ctx, patch)
	if err != nil {
		return fmt.Errorf("update host file mounts: %w", err)
	}
	if !plan.Applied {
		return fmt.Errorf("update host file mounts: modification not applied: %v", plan.Conflicts)
	}
	if status != m.SandboxStatusStopped && len(plan.Changes) != 0 {
		logging.FromContext(ctx).Warn("Host file mount changes will apply on VM restart", "vm", vm.Name())
	}
	return nil
}

func fileMountPatch(stored *m.SandboxConfigInspection, recorded string, desired map[string]m.MountConfig) (m.ModifyOptions, error) {
	var previous map[string]bool
	if err := json.Unmarshal([]byte(recorded), &previous); err != nil {
		return m.ModifyOptions{}, fmt.Errorf("read tracked host file mounts: %w", err)
	}
	directories, err := fileMountKinds(desired)
	if err != nil {
		return m.ModifyOptions{}, err
	}
	for target, isDirectory := range directories {
		if wasDirectory, exists := previous[target]; exists && wasDirectory != isDirectory {
			return m.ModifyOptions{}, fmt.Errorf("host file mount %q cannot switch between a file and a directory; choose a different guest target", target)
		}
	}
	patch := m.ModifyOptions{
		Policy: m.ModificationPolicyNextStart,
		Mounts: desired,
		Labels: map[string]string{fileMountTargetsLabel: encodeFileMountKinds(directories)},
	}
	for _, mount := range stored.Spec.Mounts {
		target, ok := mount["guest"].(string)
		if !ok {
			return m.ModifyOptions{}, fmt.Errorf("stored VM mount is missing its guest path")
		}
		if _, tracked := previous[target]; mount["type"] == "Bind" && tracked {
			if _, keep := desired[target]; !keep {
				patch.MountsRemove = append(patch.MountsRemove, target)
			}
			continue
		}
		for guest := range desired {
			if config.MountTargetsOverlap(guest, target) {
				return m.ModifyOptions{}, fmt.Errorf("host file mount %q overlaps an existing mount %q outside [[files]]", guest, target)
			}
		}
	}
	return patch, nil
}
