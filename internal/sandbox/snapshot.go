package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"opencode-sandbox/internal/config"
	"opencode-sandbox/internal/logging"
	"opencode-sandbox/internal/workspace"

	m "github.com/superradcompany/microsandbox/sdk/go"
)

type workspaceSnapshot struct {
	root  string
	name  string
	id    string
	group string
}

func resolveSnapshotWorkspace(ctx context.Context, directory string) (workspaceSnapshot, error) {
	w, err := workspace.Resolve(ctx, directory)
	if err != nil {
		return workspaceSnapshot{}, err
	}
	return repositorySnapshot(w), nil
}

func repositorySnapshot(w workspace.Workspace) workspaceSnapshot {
	id, name := w.RepositoryID(), w.RepositoryName()
	return workspaceSnapshot{root: w.RepositoryRoot(), name: name, id: id,
		group: fmt.Sprintf("oc-workspace-%s-%s", namePart(name), id[:16])}
}

func snapshotIdentity(root string) workspaceSnapshot {
	hash := sha256.Sum256([]byte(root))
	name := filepath.Base(root)
	return workspaceSnapshot{root: root, name: name, id: fmt.Sprintf("%x", hash),
		group: fmt.Sprintf("oc-workspace-%s-%x", namePart(name), hash[:8])}
}

func (r workspaceSnapshot) labels() map[string]string {
	return map[string]string{
		"opencode-sandbox": "",
		"kind":             "workspace-baseline",
		"repository-id":    r.id,
		"repository-name":  r.name,
		// Keep the original keys for baseline discovery and ownership checks.
		"workspace-id":   r.id,
		"workspace-name": r.name,
		"workspace-path": r.root,
	}
}

func (r workspaceSnapshot) owns(labels map[string]string) bool {
	_, managed := labels["opencode-sandbox"]
	return managed && labels["kind"] == "workspace-baseline" && labels["workspace-id"] == r.id
}

// Only a lock file is stored here, never a snapshot index or head pointer.
// Serialize publication, deletion and restore so cleanup cannot race a reader.
func (r workspaceSnapshot) lock() (func(), error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	return r.lockIn(dir)
}

func (r workspaceSnapshot) lockIn(cacheDir string) (func(), error) {
	dir := filepath.Join(cacheDir, "opencode-sandbox", "snapshot-locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, r.id+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close() //nolint:errcheck // Read-only lock handle; preserve the locking error.
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another snapshot operation is in progress for %s: %w", r.name, err)
		}
		return nil, fmt.Errorf("lock snapshot operations for %s: %w", r.name, err)
	}
	return func() { _ = f.Close() }, nil //nolint:errcheck // Closing releases the lock; no buffered data to flush.
}

// CreateSnapshot always prepares from the configured image, never the old head.
// Guest files and the owned Docker disk are captured; bind mounts are not.
func CreateSnapshot(ctx context.Context, directory string, secrets []Secret, settings config.Settings, diagnostics ...DiagnosticsOptions) (reference string, err error) {
	w, err := workspace.Resolve(ctx, directory)
	if err != nil {
		return "", err
	}
	return CreateWorkspaceSnapshot(ctx, w, secrets, settings, diagnostics...)
}

// CreateWorkspaceSnapshot captures a baseline for an already resolved workspace.
func CreateWorkspaceSnapshot(ctx context.Context, w workspace.Workspace, secrets []Secret, settings config.Settings, diagnostics ...DiagnosticsOptions) (reference string, err error) {
	diagnosticOptions, _, err := validatePreparation(w, settings, diagnostics)
	if err != nil {
		return "", err
	}
	repo := repositorySnapshot(w)
	unlock, err := repo.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := configureRuntime(); err != nil {
		return "", err
	}
	github, err := loadGitHubAuth(ctx, settings.GitHub, "")
	if err != nil {
		return "", err
	}
	return repo.prepare(ctx, w, secrets, settings, github, diagnosticOptions)
}

// prepare shares publication and cleanup between explicit rebuilds and first
// launches. The caller holds the workspace lock and has validated host inputs.
func (repo workspaceSnapshot) prepare(ctx context.Context, w workspace.Workspace, secrets []Secret, settings config.Settings, github *githubAuth, diagnostics DiagnosticsOptions) (reference string, err error) {
	logging.FromContext(ctx).Info("Preparing workspace snapshot")
	// Refuse to overwrite unrelated artifacts, even at our deterministic name.
	if _, err := repo.head(ctx); err != nil {
		return "", err
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	generation := fmt.Sprintf("prepared-%x", nonce)
	prep, err := createPreparationVM(ctx, w, "oc-prepare-"+generation, secrets, settings, github, diagnostics)
	if err != nil {
		return "", err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		err = errors.Join(err, prep.Remove(cleanup))
	}()
	if err := prep.quiesceSnapshot(ctx, settings.Snapshot.Command); err != nil {
		return "", err
	}
	return repo.publish(ctx, prep.Name, generation)
}

// Each fresh preparation needs its own native group, which is bound to the
// source VM's identity. Keep the old groups until the new capture succeeds.
func (repo workspaceSnapshot) publish(ctx context.Context, preparation, generation string) (string, error) {
	snapshot, err := m.CreateSnapshot(ctx, m.SnapshotCreateOptions{
		Name: generation, Group: repo.group + "-" + generation, FromSandbox: preparation, Labels: repo.labels(),
	})
	if err != nil {
		return "", fmt.Errorf("capture workspace snapshot: %w", err)
	}
	if err := repo.removeMembers(ctx, snapshot.ID()); err != nil {
		return snapshot.Reference(), fmt.Errorf("new snapshot is current, but previous snapshot cleanup failed: %w", err)
	}
	return snapshot.Reference(), nil
}

func (s *Sandbox) quiesceSnapshot(ctx context.Context, command string) error {
	if strings.TrimSpace(command) != "" {
		if err := s.Exec(ctx, nil, os.Stdout, os.Stderr, "bash", "-eu", "-c", command); err != nil {
			return fmt.Errorf("snapshot preparation: %w", err)
		}
	}
	if err := s.Exec(ctx, nil, os.Stdout, os.Stderr, "bash", "-eu", "-c", stopDockerForSnapshot); err != nil {
		return fmt.Errorf("quiesce snapshot: %w", err)
	}
	if err := s.Stop(ctx); err != nil {
		return fmt.Errorf("stop preparation VM: %w", err)
	}
	return nil
}

// The caller has validated settings, resolved paths and configured the runtime.
// Preparation always creates a disposable VM, never resumes/restores one.
func createPreparationVM(ctx context.Context, w workspace.Workspace, name string, secrets []Secret, settings config.Settings, github *githubAuth, diagnostics DiagnosticsOptions) (*Sandbox, error) {
	image, err := resolveImage(ctx, settings.VM.Image)
	if err != nil {
		return nil, err
	}
	// Preparation does not serve applications and must not compete with a
	// running workspace VM for its host ports. Restore uses current mappings.
	preparationSettings := settings
	preparationSettings.Network.HostToVM = nil
	// Trusted provisioning needs arbitrary public tool/download hosts. Only this
	// disposable VM gets broad access; restore applies the workspace policy.
	// Explicit host-service permissions remain; other protected destinations stay blocked.
	preparationSettings.Network.Unrestricted = true
	opts := sandboxOptions(w, preparationSettings, preparationVMKind)
	opts = append(opts, m.WithImage(image))
	secrets = github.secrets(secrets, true)
	for _, secret := range secrets {
		// Shared snapshots must not retain a particular worktree's gateway key.
		if secret.entry.EnvVar == "LLM_GATEWAY_KEY" {
			continue
		}
		opts = append(opts, m.WithSecrets(secret.entry))
	}
	started := time.Now().UTC()
	vm, err := m.CreateSandbox(ctx, name, opts...)
	if err != nil {
		return nil, fmt.Errorf("create preparation VM: %w", err)
	}
	prep := &Sandbox{Name: name, Worktree: w.Root(), guestDir: guestWorkspaceDir(w), vm: vm, logger: logging.FromContext(ctx).With("vm", name)}
	prep.startGitHubRefresh(ctx, github, true)
	prep.log().Info("Preparation VM created")
	if settings.Network.Diagnostics {
		prep.diagnostics = startNetworkDiagnostics(ctx, vm, w.Root(), w.RepositoryID(), started, diagnostics)
	}
	if err := prep.configureGuest(ctx, settings); err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return nil, errors.Join(err, prep.Remove(cleanup))
	}
	if err := prep.initializeRuntime(ctx, secrets); err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return nil, errors.Join(err, prep.Remove(cleanup))
	}
	if err := prep.initializeProject(ctx); err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return nil, errors.Join(err, prep.Remove(cleanup))
	}
	return prep, nil
}

// RemoveSnapshot removes this repository's shared baseline, not any restored VMs.
func RemoveSnapshot(ctx context.Context, directory string, observers ...RemovalObserver) error {
	repo, err := resolveSnapshotWorkspace(ctx, directory)
	if err != nil {
		return err
	}
	unlock, err := repo.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := configureRuntime(); err != nil {
		return err
	}
	return repo.remove(ctx, observers...)
}

// RemoveAllSnapshots removes managed baselines across workspaces, including
// directories that no longer exist. Restored VMs remain.
func RemoveAllSnapshots(ctx context.Context, observers ...RemovalObserver) error {
	if err := configureRuntime(); err != nil {
		return err
	}
	members, err := m.ListSnapshots(ctx)
	if err != nil {
		return fmt.Errorf("list workspace snapshots: %w", err)
	}
	repositories := map[string]workspaceSnapshot{}
	for _, member := range members {
		repo, info, err := readSnapshotWorkspace(ctx, member)
		if err != nil {
			return err
		}
		if info != nil {
			repositories[repo.id] = repo
		}
	}
	ids := make([]string, 0, len(repositories))
	for id := range repositories {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var errs []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		repo := repositories[id]
		if err := repo.removeLocked(ctx, observers...); err != nil {
			errs = append(errs, fmt.Errorf("remove snapshots for %s: %w", repo.root, err))
		}
	}
	return errors.Join(errs...)
}

// Use the same ownership checks for discovery and bulk deletion.
func readSnapshotWorkspace(ctx context.Context, member *m.Checkpoint) (workspaceSnapshot, *m.SnapshotInfo, error) {
	group := member.Group()
	name := member.Name()
	if group == nil || name == nil || !strings.HasPrefix(*group, "oc-workspace-") || !strings.HasPrefix(*name, "prepared-") {
		return workspaceSnapshot{}, nil, nil
	}
	base, ok := strings.CutSuffix(*group, "-"+*name)
	if !ok {
		return workspaceSnapshot{}, nil, nil
	}
	info, err := member.Info(ctx)
	if err != nil {
		return workspaceSnapshot{}, nil, fmt.Errorf("read snapshot %s: %w", member.Reference(), err)
	}
	if info.Scope != m.SnapshotScopeDisk {
		return workspaceSnapshot{}, nil, nil
	}
	labels, err := member.Labels(ctx)
	if err != nil {
		return workspaceSnapshot{}, nil, fmt.Errorf("read snapshot labels %s: %w", member.Reference(), err)
	}
	repo, managed := managedSnapshotWorkspace(base, labels)
	if !managed {
		return workspaceSnapshot{}, nil, nil
	}
	return repo, info, nil
}

func managedSnapshotWorkspace(group string, labels map[string]string) (workspaceSnapshot, bool) {
	_, managed := labels["opencode-sandbox"]
	if !strings.HasPrefix(group, "oc-workspace-") || !managed || labels["kind"] != "workspace-baseline" || labels["workspace-id"] == "" {
		return workspaceSnapshot{}, false
	}
	return workspaceSnapshot{id: labels["workspace-id"], name: labels["workspace-name"], root: labels["workspace-path"], group: group}, true
}

func (r workspaceSnapshot) removeLocked(ctx context.Context, observers ...RemovalObserver) error {
	dir, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	return r.removeLockedIn(ctx, dir, observers...)
}

func (r workspaceSnapshot) removeLockedIn(ctx context.Context, cacheDir string, observers ...RemovalObserver) error {
	unlock, err := r.lockIn(cacheDir)
	if err != nil {
		return err
	}
	defer unlock()
	return r.remove(ctx, observers...)
}

func (repo workspaceSnapshot) remove(ctx context.Context, observers ...RemovalObserver) error {
	return repo.removeMembers(ctx, "", observers...)
}

func (r workspaceSnapshot) head(ctx context.Context) (*m.Checkpoint, error) {
	members, err := r.members(ctx)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, nil
	}
	return members[0].checkpoint, nil
}

type workspaceCheckpoint struct {
	checkpoint *m.Checkpoint
	info       SnapshotInfo
}

func (r workspaceSnapshot) members(ctx context.Context) ([]workspaceCheckpoint, error) {
	members, err := m.ListSnapshots(ctx)
	if err != nil {
		return nil, fmt.Errorf("list workspace snapshots: %w", err)
	}
	var results []workspaceCheckpoint
	for _, member := range members {
		group := member.Group()
		if group == nil || !strings.HasPrefix(*group, r.group+"-prepared-") {
			continue
		}
		owner, info, err := readSnapshotWorkspace(ctx, member)
		if err != nil {
			return nil, err
		}
		if info == nil || owner.id != r.id {
			return nil, fmt.Errorf("snapshot %s is not this workspace's managed disk baseline", member.Reference())
		}
		results = append(results, workspaceCheckpoint{checkpoint: member, info: snapshotInfo(member, info)})
	}
	sort.Slice(results, func(i, j int) bool { return newerSnapshot(results[i].info, results[j].info) })
	return results, nil
}

func (r workspaceSnapshot) removeMembers(ctx context.Context, keepID string, observers ...RemovalObserver) error {
	members, err := r.members(ctx)
	if err != nil {
		return err
	}
	// Remove the current generation last so a partial cleanup does not
	// make an older snapshot the current baseline.
	for i := len(members) - 1; i >= 0; i-- {
		member := members[i]
		if member.checkpoint.ID() == keepID {
			continue
		}
		group, err := m.SnapshotCtx(member.checkpoint.Context()).Get(ctx, *member.checkpoint.Group())
		if err != nil {
			return fmt.Errorf("find snapshot group for %s: %w", member.info.Reference, err)
		}
		if _, err := group.Remove(ctx); err != nil {
			return fmt.Errorf("remove workspace snapshot %s: %w", member.info.Reference, err)
		}
		notifyRemoval(observers, member.info.Reference, member.info.SizeBytes)
	}
	return nil
}

type workspaceConnection struct {
	vm                        *m.Sandbox
	created                   bool
	refreshGitHubInstructions bool
	refreshMountInstructions  bool
}

func connectOrRestore(ctx context.Context, name string, w workspace.Workspace, secrets []Secret, settings config.Settings, github *githubAuth, diagnostics DiagnosticsOptions, stateDir string) (workspaceConnection, error) {
	logger := logging.FromContext(ctx).With("vm", name)
	handle, err := m.GetSandbox(ctx, name)
	if err == nil {
		logger.Info("Reusing workspace VM")
		return resumeWorkspace(ctx, handle, github.secrets(secrets, false), settings)
	}
	if !m.IsKind(err, m.ErrSandboxNotFound) {
		return workspaceConnection{}, fmt.Errorf("find worktree VM: %w", err)
	}
	repo := repositorySnapshot(w)
	unlock, err := repo.lock()
	if err != nil {
		return workspaceConnection{}, err
	}
	defer unlock()
	// A concurrent launch may have created this VM before we took the lock.
	if handle, err := m.GetSandbox(ctx, name); err == nil {
		return resumeWorkspace(ctx, handle, github.secrets(secrets, false), settings)
	} else if !m.IsKind(err, m.ErrSandboxNotFound) {
		return workspaceConnection{}, fmt.Errorf("find worktree VM: %w", err)
	}
	head, err := repo.head(ctx)
	if err != nil {
		return workspaceConnection{}, err
	}
	if err := checkPortBindings(portBindings(settings.Network.HostToVM)); err != nil {
		return workspaceConnection{}, err
	}
	if head == nil {
		if _, err := repo.prepare(ctx, w, secrets, settings, github, diagnostics); err != nil {
			return workspaceConnection{}, err
		}
		head, err = repo.head(ctx)
		if err != nil {
			return workspaceConnection{}, err
		}
		if head == nil {
			return workspaceConnection{}, fmt.Errorf("prepared workspace snapshot has no baseline")
		}
	}
	logger.Info("Restoring workspace VM", "snapshot", head.Reference())
	vm, err := restoreWorktree(ctx, head, name, w, github.secrets(secrets, false), settings, stateDir)
	return workspaceConnection{vm: vm, created: err == nil}, err
}

func restoreWorktree(ctx context.Context, head *m.Checkpoint, name string, w workspace.Workspace, secrets []Secret, settings config.Settings, stateDir string) (*m.Sandbox, error) {
	policy := networkPolicy(settings.Network)
	// Restore accepts host policy only, not HTTP/TLS creation settings.
	policy.HTTP = nil
	mounts := fileMounts(settings)
	directories, err := fileMountKinds(mounts)
	if err != nil {
		return nil, err
	}
	workdir := guestWorkspaceDir(w)
	labels := workspaceLabels(w, workspaceVMKind)
	labels[fileMountTargetsLabel] = encodeFileMountKinds(directories)
	if settings.GitHub != nil {
		labels[githubAppLabel] = ""
	}
	restore := m.RestoreConfig{
		CPUs: &settings.VM.CPUs, MemoryMiB: &settings.VM.MemoryMiB, NetworkPolicy: policy,
		Volumes: workspaceMounts(w),
		Ports:   portBindings(settings.Network.HostToVM),
		Labels:  labels,
		Workdir: &workdir,
	}
	if err := addStateMounts(restore.Volumes, w, settings.State, stateDir); err != nil {
		return nil, err
	}
	maps.Copy(restore.Volumes, mounts)
	if settings.Network.Diagnostics {
		restore.LogLevel = m.LogLevelDebug
	}
	restored, err := m.RestoreSandbox(ctx, head, name, m.WithRestoreConfig(restore))
	if err != nil {
		return nil, fmt.Errorf("restore workspace snapshot: %w", err)
	}
	defer restored.Close() //nolint:errcheck // Release the original handle on every path; the restarted handle belongs to the caller.
	if err := configureRestoredWorktree(ctx, restored, secrets); err != nil {
		return nil, discardRestoredVM(restored, err)
	}
	restarted, err := restored.Restart(ctx, m.WithRestartDetached())
	if err != nil {
		return nil, discardRestoredVM(restored, fmt.Errorf("start configured restored VM: %w", err))
	}
	return restarted, nil
}

// Failed initialization must not leave a partially configured VM for a future
// launch to resume. Cleanup outlives cancellation of the launch context.
func discardRestoredVM(restored *m.Sandbox, cause error) error {
	cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return errors.Join(cause, restored.Destroy(cleanup))
}

func configureRestoredWorktree(ctx context.Context, restored *m.Sandbox, secrets []Secret) error {
	// Configure credentials before running project commands; restore has no secret creation interface.
	if err := restored.Stop(ctx); err != nil {
		return fmt.Errorf("stop restored VM: %w", err)
	}
	patch := restoredSecretPatch(secrets)
	// The restore interface cannot enable TLS inspection directly. A temporary
	// non-credential secret activates the runtime's supported TLS transition;
	// removing it leaves interception enabled. Never expose this to project code.
	const tlsBootstrap = "OPENCODE_SANDBOX_TLS_BOOTSTRAP"
	if len(secrets) == 0 {
		patch.Secrets[tlsBootstrap] = m.SecretModifySpec{Value: "not-a-credential", AllowedHosts: []string{"opencode-sandbox.invalid"}}
	}
	plan, err := restored.Modify(ctx, patch)
	if err != nil {
		return fmt.Errorf("configure restored VM credentials: %w", err)
	}
	if !plan.Applied {
		return fmt.Errorf("configure restored VM credentials: modification not applied")
	}
	if len(secrets) == 0 {
		plan, err = restored.Modify(ctx, m.ModifyOptions{Policy: m.ModificationPolicyNextStart, SecretsRemove: []string{tlsBootstrap}})
		if err != nil {
			return fmt.Errorf("finalize restored VM TLS inspection: %w", err)
		}
		if !plan.Applied {
			return fmt.Errorf("finalize restored VM TLS inspection: modification not applied")
		}
	}
	return nil
}

func restoredSecretPatch(secrets []Secret) m.ModifyOptions {
	patch := m.ModifyOptions{
		Policy:  m.ModificationPolicyNextStart,
		Secrets: make(map[string]m.SecretModifySpec, len(secrets)),
	}
	for _, secret := range secrets {
		patch.Secrets[secret.entry.EnvVar] = secret.modifySpec()
	}
	return patch
}

const stopDockerForSnapshot = `
if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
  containers=$(docker ps -q)
  if [ -n "$containers" ]; then docker stop $containers; fi
  pid=$(cat /var/run/docker.pid)
  kill -TERM "$pid"
  deadline=$((SECONDS + 60))
  while kill -0 "$pid" 2>/dev/null; do
    if (( SECONDS >= deadline )); then echo 'Docker did not stop cleanly' >&2; exit 1; fi
    sleep 0.2
  done
fi
sync
`
