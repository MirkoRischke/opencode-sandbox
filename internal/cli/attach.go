package cli

import (
	"fmt"
	"os"

	"opencode-sandbox/internal/sandbox"
	"opencode-sandbox/internal/workspace"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func newAttachCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "attach",
		Short: "Open an interactive shell in the running VM for this directory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
				return fmt.Errorf("attach requires an interactive terminal")
			}
			ctx := cmd.Context()
			w, err := workspace.Resolve(ctx, ".")
			if err != nil {
				return err
			}
			code, err := sandbox.Attach(ctx, w)
			if err != nil {
				return err
			}
			if code < 0 {
				return fmt.Errorf("guest terminal disconnected without a shell exit status")
			}
			if code != 0 {
				return attachedShellExit(code)
			}
			return nil
		},
	}
}

type attachedShellExit int

func (e attachedShellExit) Error() string {
	return fmt.Sprintf("guest shell exited with code %d", e)
}
