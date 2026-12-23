package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"opencode-sandbox/internal/config"
	"opencode-sandbox/internal/logging"
	"opencode-sandbox/internal/workspace"

	"github.com/spf13/cobra"
)

// NewCommand constructs the CLI without loading host state or launching a sandbox.
func NewCommand() *cobra.Command {
	return newCommand(hostConfigInspection)
}

func newCommand(resolveInspection configInspectionInputs) *cobra.Command {
	var awsRole, awsProfile, awsPolicy string
	root := &cobra.Command{
		Use:               "opencode-sandbox",
		Short:             "Launch a coding agent in an isolated VM for the current directory (default: OpenCode)",
		Args:              cobra.NoArgs,
		SilenceUsage:      true,
		SilenceErrors:     true, // Execute handles errors once, including runtime failures.
		PersistentPreRunE: configureConsoleLogging,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var role, profile, policy *string
			if cmd.Flags().Changed("aws-role") {
				role = &awsRole
			}
			if cmd.Flags().Changed("aws-profile") {
				profile = &awsProfile
			}
			if cmd.Flags().Changed("aws-policy") {
				policy = &awsPolicy
			}
			return launch(cmd.Context(), role, profile, policy)
		},
	}
	root.PersistentFlags().String("console-log-level", "", "Minimum stderr log level: debug, info, warn, or error (default info; overrides config)")
	root.Flags().StringVar(&awsRole, "aws-role", "", "IAM role ARN to assume for this session (optional)")
	root.Flags().StringVar(&awsProfile, "aws-profile", "", "Optional host AWS source profile (requires a configured role, --aws-role, or --aws-policy)")
	root.Flags().StringVar(&awsPolicy, "aws-policy", "", "IAM JSON policy file to scope down the host AWS session")
	root.AddCommand(newAttachCommand(), newListCommand(), newRemoveCommand(), newPruneCommand(), newConfigCommand(resolveInspection), newDiagnosticsCommand(), newSnapshotCommand(), newSecretCommand(), newGatewayCommand(), newStateCommand())
	return root
}

func configureConsoleLogging(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	e, ok := ctx.Value(executionKey{}).(*execution)
	if !ok {
		e = newExecution(cmd.ErrOrStderr())
		ctx = context.WithValue(ctx, executionKey{}, e)
		cmd.SetContext(ctx)
	}
	ctx = logging.WithLogger(ctx, e.logger)
	cmd.SetContext(ctx)
	if cmd.Flags().Changed("console-log-level") {
		value, err := cmd.Flags().GetString("console-log-level")
		if err != nil {
			return err
		}
		switch value {
		case "debug", "info", "warn", "error":
		default:
			return fmt.Errorf("--console-log-level must be debug, info, warn, or error (got %q)", value)
		}
		var level slog.Level
		if err := level.UnmarshalText([]byte(value)); err != nil {
			return err
		}
		e.level.Set(level)
		e.override = true
	}
	// Attaching, inspecting config, looking up state, and completing commands
	// do not need trust-dependent logging config.
	if cmd.Name() == "attach" || cmd.Name() == "completion" || cmd.Name() == "__complete" {
		return nil
	}
	if parent := cmd.Parent(); parent != nil && (parent.Name() == "config" || parent.Name() == "state" || parent.Name() == "completion") {
		return nil
	}
	if e.override {
		return nil
	}
	configDir, err := hostConfigDir(os.Getenv("XDG_CONFIG_HOME"), os.Getenv("HOME"))
	if err != nil {
		return err
	}
	stateDir, err := hostStateDir(os.Getenv("XDG_STATE_HOME"), os.Getenv("HOME"))
	if err != nil {
		return err
	}
	var directory string
	if w, err := workspace.Resolve(ctx, "."); err == nil {
		directory = w.Root()
	}
	settings, err := (config.Paths{ConfigDir: configDir, StateDir: stateDir}).LoadLoggingSettings(directory)
	if err != nil {
		return err
	}
	return applyConsoleLevel(ctx, settings.ConsoleLevel)
}

func requireSubcommand(cmd *cobra.Command, _ []string) error {
	return fmt.Errorf("a subcommand is required for %s; run '%s --help' for usage", cmd.CommandPath(), cmd.CommandPath())
}
