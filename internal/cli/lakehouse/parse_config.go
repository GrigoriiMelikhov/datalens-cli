package lakehouse

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func (s *Session) parseJobConfig(cmd *cobra.Command, yamlConfig string) (api.JobFileDeclarations, error) {
	ctx := cmd.Context()
	client := &s.Client
	declarations, err := client.ParseJobConfig(ctx, yamlConfig)
	if err == nil || !s.Interactive || client.Profile.Installation != "cloud" || client.ExplicitToken != nil {
		return declarations, err
	}
	var failure *output.Error
	if !errors.As(err, &failure) {
		return declarations, err
	}
	if isTokenSourceMissing(failure) {
		client.Profile.TokenCommand = []string{"yc", "iam", "create-token"}
		declarations, err = client.ParseJobConfig(ctx, yamlConfig)
		if !errors.As(err, &failure) {
			return declarations, err
		}
	}
	if cannotRetryWithBrowserLogin(failure) {
		return declarations, err
	}
	signedIn, loginErr := runCloudLogin(cmd, client.Profile.TokenCommand)
	if loginErr != nil {
		return api.JobFileDeclarations{}, loginErr
	}
	if !signedIn {
		return declarations, err
	}
	return client.ParseJobConfig(ctx, yamlConfig)
}

func isTokenSourceMissing(failure *output.Error) bool {
	return failure.Code == "AUTH_TOKEN_REQUIRED"
}

func cannotRetryWithBrowserLogin(failure *output.Error) bool {
	return failure.Code != "AUTH_REJECTED" && failure.Code != "AUTH_TOKEN_COMMAND_FAILED"
}

func runCloudLogin(cmd *cobra.Command, tokenCommand []string) (bool, error) {
	loginArgs, supported := cloudLoginArgs(tokenCommand)
	if !supported {
		return false, nil
	}
	login := exec.CommandContext(cmd.Context(), loginArgs[0], loginArgs[1:]...)
	login.Stdin, login.Stdout, login.Stderr = cmd.InOrStdin(), cmd.ErrOrStderr(), cmd.ErrOrStderr()
	login.WaitDelay = 100 * time.Millisecond
	cmd.PrintErrln("Sign in to Yandex Cloud in your browser to continue.")
	if err := login.Run(); err != nil {
		return false, &output.Error{Code: "AUTH_LOGIN_FAILED", Message: "Could not complete Yandex Cloud sign-in. Ensure yc is installed and retry.", ExitCode: 3}
	}
	return true, nil
}

func cloudLoginArgs(tokenCommand []string) ([]string, bool) {
	if isNotIAMCreateTokenCommand(tokenCommand) {
		return nil, false
	}
	executable := strings.ToLower(filepath.Base(tokenCommand[0]))
	if executable != "yc" && executable != "yc.exe" {
		return nil, false
	}
	profile := tokenCommand[3:]
	switch {
	case len(profile) == 0:
	case len(profile) == 1 && strings.HasPrefix(profile[0], "--profile=") && len(profile[0]) > len("--profile="):
	case len(profile) == 2 && profile[0] == "--profile" && profile[1] != "":
	default:
		return nil, false
	}
	return append([]string{tokenCommand[0], "init"}, profile...), true
}

func isNotIAMCreateTokenCommand(tokenCommand []string) bool {
	return len(tokenCommand) < 3 || tokenCommand[1] != "iam" || tokenCommand[2] != "create-token"
}
