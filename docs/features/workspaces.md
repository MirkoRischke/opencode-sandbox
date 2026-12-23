# Workspace VMs

Each directory gets its own VM, so you can work on several projects or Git
worktrees in parallel without mixing dependencies or fighting over guest
ports. Run `opencode-sandbox` from the directory you want to work in.
[Ports exposed on the host](networking.md#host-to-vm) must still be unique.

1. [Choose a workspace](#choose-a-workspace)
2. [Launch, stop, and resume](#launch-stop-and-resume)
3. [Open another terminal in the same VM](#open-another-terminal-in-the-same-vm)
4. [Set VM resources](#set-vm-resources)

## Choose a workspace

- Launch from the exact directory you want the guest to edit. It is mounted
  at `/root/workspace/<repo-name>` (`$HOME/workspace/<repo-name>` in the base
  image). A repo and its linked worktrees use the same path in their respective
  VMs. For a non-Git directory, the mount uses the directory's name. Guest
  commands and shells start there, and changes are visible immediately on the host.
  If you still have a VM and baseline from the old `/workspace` layout,
  [rebuild the baseline and recreate the VM](snapshots.md#rebuild-a-baseline).
- Launch from a Git checkout or worktree root if you want Git metadata
  available. From a subdirectory, the parent repository and its configuration
  are not shared. Use Git's default absolute paths for linked worktrees
  that reference metadata outside the checkout. Git is optional.
- Use a project directory, not a drive root, home directory, or system
  directory. Symlinks to the same directory use the same VM.
- Use [host file mappings](host-files.md) to share other files. Review the
  [accepted risks](../risks.md) before running files the guest can modify.

## Launch, stop, and resume

1. The launcher resumes the workspace's VM if one exists. Otherwise it
   [restores or prepares a baseline](snapshots.md).
2. Use your [coding agent](coding-agents.md) in the guest. When you quit the
   agent, you land in Bash.
3. Exit Bash in the original launcher terminal to stop the VM. Run
   `opencode-sandbox` again to resume it.

Guest disks survive stop/start but are deleted by `opencode-sandbox remove`.
Use [persistent workspace state](persistent-state.md) for selected directories
that should survive removal. See [resource cleanup](cleanup.md) for the
difference between removing a VM, deleting a baseline, and pruning a workspace.

## Open another terminal in the same VM

Use a second terminal to run tests, inspect logs, or start another agent in the
same checkout. Keep the original launcher open. In a new host terminal, go to
the exact directory you launched from and run:

```sh
opencode-sandbox attach
```

This opens interactive Bash in the guest workspace. Run `opencode` there if you
want a second OpenCode session. Both terminals share the checkout, guest
services, and VM state. Use a separate Git worktree if you want independent
edits or guest ports.

Exit the attached shell to close just that terminal. Stopping the VM from the
original launcher disconnects all attached terminals. If `attach` reports that
the VM isn't running, start it with `opencode-sandbox` first. Avoid closing the
launcher while a new terminal is
[connecting](../limitations/microsandbox.md#msb-21--interactive-attach-can-start-a-stopped-vm).

## Set VM resources

These are the default resource settings. Override individual fields in
[launcher configuration](../config/README.md).

```toml
[vm]
cpus = 2
memory_mib = 2048
root_disk_mib = 4096
docker_disk_mib = 10240
```

Disk sizes are in MiB. The root disk setting does not limit the size of the
mounted workspace. Recreate the VM to apply CPU or memory changes. Also
[rebuild the snapshot](snapshots.md#rebuild-a-baseline) if you change disk
sizes or the [VM image](vm-images.md).
