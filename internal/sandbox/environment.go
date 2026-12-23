package sandbox

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"text/template"

	"opencode-sandbox/internal/config"
)

const (
	sandboxConfigDir    = "/etc/opencode-sandbox"
	sandboxInstructions = sandboxConfigDir + "/agent-sandbox-instructions.md"
)

//go:embed agent-sandbox-instructions.md.tmpl
var sandboxInstructionsSource string

var sandboxInstructionsTemplate = template.Must(template.New("sandbox-instructions").Parse(sandboxInstructionsSource))

type environmentInstructions struct {
	Unrestricted   bool
	AllowedHosts   []string
	ReadOnlyMounts []string
}

func renderEnvironmentInstructions(environment environmentInstructions) ([]byte, error) {
	var contents bytes.Buffer
	if err := sandboxInstructionsTemplate.Execute(&contents, environment); err != nil {
		return nil, fmt.Errorf("render sandbox instructions: %w", err)
	}
	return contents.Bytes(), nil
}

func (s *Sandbox) configureGitHubInstructions(ctx context.Context, auth *githubAuth) error {
	var environment struct {
		Mode string
		Repo string
	}
	if auth != nil {
		environment.Mode = "read-only"
		if auth.repo != "" {
			environment.Mode = "read-write"
			environment.Repo = auth.owner + "/" + auth.repo
		}
	}
	var contents bytes.Buffer
	if err := sandboxInstructionsTemplate.ExecuteTemplate(&contents, "github", environment); err != nil {
		return fmt.Errorf("render sandbox GitHub instructions: %w", err)
	}
	// Keep the existing instructions about applied network and mount settings.
	// The launcher owns the GitHub section at the end of this file.
	err := s.Exec(ctx, &contents, nil, nil, "bash", "-eu", "-c", `
file=$1
tmp=$(mktemp "$file.XXXXXX")
trap 'rm -f -- "$tmp"' EXIT
if [[ -f "$file" ]]; then
  sed '/^<!-- opencode-sandbox:github -->$/,$d' "$file" > "$tmp"
fi
cat >> "$tmp"
chmod 644 "$tmp"
mv -f -- "$tmp" "$file"
`, "sandbox-github-instructions", sandboxInstructions)
	if err != nil {
		return fmt.Errorf("configure sandbox GitHub instructions: %w", err)
	}
	return nil
}

func (s *Sandbox) refreshMountInstructions(ctx context.Context) error {
	var output bytes.Buffer
	if err := s.Exec(ctx, nil, &output, nil, "findmnt", "--json", "--list", "--types", "virtiofs", "--output", "TARGET,VFS-OPTIONS"); err != nil {
		return fmt.Errorf("inspect active host mounts: %w", err)
	}
	var mounts struct {
		Filesystems []struct {
			Target  string `json:"target"`
			Options string `json:"vfs-options"`
		} `json:"filesystems"`
	}
	if err := json.Unmarshal(output.Bytes(), &mounts); err != nil {
		return fmt.Errorf("decode active host mounts: %w", err)
	}
	var readOnly []string
	for _, mount := range mounts.Filesystems {
		if !config.MountTargetsOverlap(mount.Target, "/.msb") && slices.Contains(strings.Split(mount.Options, ","), "ro") {
			readOnly = append(readOnly, mount.Target)
		}
	}
	slices.Sort(readOnly)
	var contents bytes.Buffer
	if err := sandboxInstructionsTemplate.ExecuteTemplate(&contents, "mounts", readOnly); err != nil {
		return fmt.Errorf("render host mount instructions: %w", err)
	}
	err := s.Exec(ctx, &contents, nil, nil, "bash", "-eu", "-c", `
file=$1
grep -qx '<!-- opencode-sandbox:mounts -->' "$file" || exit 0
grep -qx '<!-- opencode-sandbox:mounts-end -->' "$file" || exit 0
tmp=$(mktemp "$file.XXXXXX")
trap 'rm -f -- "$tmp"' EXIT
sed '/^<!-- opencode-sandbox:mounts -->$/,$d' "$file" > "$tmp"
cat >> "$tmp"
sed '1,/^<!-- opencode-sandbox:mounts-end -->$/d' "$file" >> "$tmp"
if ! cmp -s "$file" "$tmp"; then
  chmod 644 "$tmp"
  mv -f -- "$tmp" "$file"
fi
`, "sandbox-mount-instructions", sandboxInstructions)
	if err != nil {
		return fmt.Errorf("refresh host mount instructions: %w", err)
	}
	return nil
}

// Configure the original network instructions when a VM is created or restored.
func (s *Sandbox) configureEnvironment(ctx context.Context, settings config.Settings) error {
	environment := environmentInstructions{
		Unrestricted: settings.Network.Unrestricted,
		AllowedHosts: settings.Network.EffectiveAllowedHosts(),
	}
	for _, mount := range settings.Files {
		if mount.IsCopy() || mount.IsWritableMount() {
			continue
		}
		environment.ReadOnlyMounts = append(environment.ReadOnlyMounts, mount.Target)
	}
	slices.Sort(environment.ReadOnlyMounts)
	contents, err := renderEnvironmentInstructions(environment)
	if err != nil {
		return err
	}
	err = s.Exec(ctx, bytes.NewReader(contents), nil, nil, "bash", "-eu", "-c", `
mkdir -p "$1"
cat > "$2"
`, "sandbox-environment", sandboxConfigDir, sandboxInstructions)
	if err != nil {
		return fmt.Errorf("configure sandbox instructions: %w", err)
	}
	return nil
}
