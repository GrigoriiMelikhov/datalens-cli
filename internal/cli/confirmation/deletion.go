package confirmation

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

type TimeoutPolicy string

const (
	timeoutPolicyKey                  = "datalens.timeout-after-confirmation"
	DeferDefaultTimeout TimeoutPolicy = "default"
	DeferAllTimeouts    TimeoutPolicy = "all"
)

// AddFlag declares which command timeouts start after interactive confirmation.
func AddFlag(cmd *cobra.Command, policy TimeoutPolicy) {
	cmd.Flags().String("confirm", "", "Pass yes to delete without a prompt")
	if cmd.Annotations == nil {
		cmd.Annotations = make(map[string]string)
	}
	cmd.Annotations[timeoutPolicyKey] = string(policy)
}

func ShouldDeferTimeout(cmd *cobra.Command, explicitTimeout bool) bool {
	confirm := cmd.Flag("confirm")
	if confirm == nil || confirm.Value.String() != "" {
		return false
	}
	policy := TimeoutPolicy(cmd.Annotations[timeoutPolicyKey])
	return policy == DeferAllTimeouts || (policy == DeferDefaultTimeout && !explicitTimeout)
}

func FromFlag(cmd *cobra.Command) (bool, error) {
	if !cmd.Flags().Changed("confirm") {
		return false, nil
	}
	if value, _ := cmd.Flags().GetString("confirm"); value != "yes" {
		return false, &output.Error{Code: "INVALID_USAGE", Message: "use --confirm=yes to confirm deletion", ExitCode: 2}
	}
	return true, nil
}

type Prompter struct {
	StartTimeout func(*cobra.Command)
}

func (p *Prompter) PromptDeletion(
	cmd *cobra.Command,
	resourceType string,
	name string,
	warning string,
) error {
	nonInteractive, _ := cmd.Flags().GetBool("non-interactive")
	format, _ := cmd.Flags().GetString("format")
	if nonInteractive || format == "json" {
		return &output.Error{
			Code:     "CONFIRMATION_REQUIRED",
			Message:  "pass --confirm=yes when deleting non-interactively or with --format=json",
			ExitCode: 2,
		}
	}
	if warning != "" {
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(), warning); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Delete %s %q? [y/N] ", resourceType, name); err != nil {
		return err
	}
	if err := waitForAnswer(cmd.Context(), cmd.InOrStdin(), resourceType); err != nil {
		return err
	}
	if p.StartTimeout != nil {
		p.StartTimeout(cmd)
	}
	return nil
}

func waitForAnswer(
	ctx context.Context,
	in io.Reader,
	resourceType string,
) error {
	answer := make(chan bool, 1)
	go func() { answer <- readConfirmation(in) }()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case confirmed := <-answer:
		if !confirmed {
			return &output.Error{Code: "CONFIRMATION_DECLINED", Message: resourceType + " deletion cancelled", ExitCode: 1}
		}
		return context.Cause(ctx)
	}
}

func readConfirmation(in io.Reader) bool {
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(scanner.Text()))
	return answer == "y" || answer == "yes"
}
