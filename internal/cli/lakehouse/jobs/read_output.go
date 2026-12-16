package jobs

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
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
	cmd.Flags().String("format", "table", "Output format: table, text (indented JSON), or json (compact JSON)")
	cmd.Flags().String("output", "", "Write the result to `FILE` instead of stdout, replacing an existing file")
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if !cmd.Flags().Changed("output") {
			return nil
		}
		path, _ := cmd.Flags().GetString("output")
		if strings.TrimSpace(path) == "" || strings.ContainsRune(path, 0) {
			return lakehouse.UsageError("Provide a file path with --output.")
		}
		if !regularOrMissing(os.Lstat(path)) {
			return readOutputPathError(path)
		}
		return nil
	}
	return cmd
}

func regularOrMissing(info os.FileInfo, err error) bool {
	return os.IsNotExist(err) || (err == nil && info.Mode().IsRegular())
}

func readOutputPathError(path string) error {
	return lakehouse.UsageError(fmt.Sprintf("Cannot write to %q. Use a regular file in a writable directory.", path))
}

func WriteResult(
	cmd *cobra.Command,
	writer *output.Writer,
	result any,
) error {
	format, _ := cmd.Flags().GetString("format")
	if format == "table" {
		return writeTable(cmd, writer, result)
	}
	data, err := resultJSON(result)
	if err != nil {
		return err
	}
	return writeReadOutput(cmd, writer, func(out *output.Writer) error {
		return out.APIResult(data)
	})
}

func resultJSON(result any) (json.RawMessage, error) {
	if raw, ok := result.(json.RawMessage); ok {
		return raw, nil
	}
	var page bytes.Buffer
	encoder := json.NewEncoder(&page)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(result); err != nil {
		return nil, err
	}
	return page.Bytes(), nil
}

func writeReadOutput(
	cmd *cobra.Command,
	writer *output.Writer,
	render func(*output.Writer) error,
) error {
	outputPath, _ := cmd.Flags().GetString("output")
	if outputPath == "" {
		return render(writer)
	}
	return writeResultToFile(cmd.Context(), outputPath, *writer, render)
}

func writeResultToFile(
	ctx context.Context,
	path string,
	destination output.Writer,
	render func(*output.Writer) error,
) error {
	// Keep the temporary file, destination check and rename in the same directory.
	dir, name := filepath.Split(path)
	root, err := os.OpenRoot(cmp.Or(dir, "."))
	if err != nil {
		return readOutputFailure(path)
	}
	defer root.Close()
	temp := ".datalens-output-" + rand.Text()
	file, err := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return readOutputFailure(path)
	}
	destination.Out = file
	writeErr := render(&destination)
	closeErr := file.Close()
	// A regular file write can succeed even after the command was cancelled.
	canReplace := writeErr == nil && closeErr == nil && regularOrMissing(root.Lstat(name))
	if err := context.Cause(ctx); err != nil {
		_ = root.Remove(temp)
		return err
	}
	if canReplace && root.Rename(temp, name) == nil {
		return nil
	}
	_ = root.Remove(temp)
	return readOutputFailure(path)
}

func readOutputFailure(path string) error {
	return &output.Error{
		Code: "JOB_OUTPUT_FAILED", ExitCode: 1,
		Message: fmt.Sprintf("Could not save the result to %q.", path),
	}
}
