package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func BindReadOutput(cmd *cobra.Command) *cobra.Command {
	cmd.Flags().String("output", "", "Write the result to `FILE` instead of stdout, replacing an existing file")
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if !cmd.Flags().Changed("output") {
			return nil
		}
		path, _ := cmd.Flags().GetString("output")
		if strings.TrimSpace(path) == "" || strings.ContainsRune(path, 0) {
			return lakehouse.UsageError("Provide a file path with --output.")
		}
		info, err := os.Lstat(path)
		if (err != nil && !os.IsNotExist(err)) || (err == nil && !info.Mode().IsRegular()) {
			return readOutputPathError(path)
		}
		return nil
	}
	return cmd
}

func readOutputPathError(path string) error {
	return lakehouse.UsageError(fmt.Sprintf("Cannot write to %q. Use a regular file in a writable directory.", path))
}

func WriteResult(
	cmd *cobra.Command,
	writer *output.Writer,
	result json.RawMessage,
) error {
	outputPath, _ := cmd.Flags().GetString("output")
	if outputPath == "" {
		return writer.APIResult(result)
	}
	return writeResultToFile(outputPath, *writer, result)
}

func writeResultToFile(
	path string,
	destination output.Writer,
	result json.RawMessage,
) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".datalens-output-*")
	if err != nil {
		return readOutputPathError(path)
	}
	destination.Out = file
	writeErr := destination.APIResult(result)
	closeErr := file.Close()
	// os.Rename replaces an existing output file. Wait for both the write
	// and close to succeed so a failure leaves the previous result intact.
	if writeErr == nil && closeErr == nil && os.Rename(file.Name(), path) == nil {
		return nil
	}
	_ = os.Remove(file.Name())
	return readOutputFailure(path)
}

func readOutputFailure(path string) error {
	return &output.Error{
		Code: "JOB_OUTPUT_FAILED", ExitCode: 1,
		Message: fmt.Sprintf("Could not save the result to %q.", path),
	}
}
