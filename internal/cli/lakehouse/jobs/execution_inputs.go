package jobs

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

// ExecutionInputs keeps the metadata and the exact bytes it describes together until submission.
type ExecutionInputs struct {
	Overrides []api.InputFileOverride
	files     *preparedJobFiles
}

func PrepareExecutionInputs(ctx context.Context, inputs []api.FileDescriptor) (*ExecutionInputs, error) {
	inputs = effectiveInputs(inputs)
	var declarations api.JobFileDeclarations
	for _, input := range inputs {
		if !filepath.IsLocal(input.Path) {
			return nil, &output.Error{
				Code: "JOB_FILE_INVALID", ExitCode: 2,
				Message: "Provide an --input-file path relative to the working directory and inside it.",
			}
		}
		declarations.InputFiles = append(declarations.InputFiles, api.FileDeclaration{Path: input.Path})
	}
	files, err := prepareJobFiles(ctx, ".", declarations)
	if err != nil {
		return nil, err
	}
	return &ExecutionInputs{files: files, Overrides: files.inputOverrides(inputs)}, nil
}

// Job execution uses the last input per alias. Do not read superseded local paths.
func effectiveInputs(inputs []api.FileDescriptor) []api.FileDescriptor {
	var effective []api.FileDescriptor
	positions := make(map[string]int, len(inputs))
	for _, input := range inputs {
		if index, exists := positions[input.Alias]; exists {
			effective[index] = input
			continue
		}
		positions[input.Alias] = len(effective)
		effective = append(effective, input)
	}
	return effective
}

func (files *preparedJobFiles) inputOverrides(inputs []api.FileDescriptor) []api.InputFileOverride {
	byPath := make(map[string]api.JobFileMetadata, len(files.metadata.InputFiles))
	for _, file := range files.metadata.InputFiles {
		byPath[file.Path] = file
	}
	var overrides []api.InputFileOverride
	for _, input := range inputs {
		file := byPath[input.Path]
		overrides = append(overrides, api.InputFileOverride{
			FileDescriptor: input, SHA256: file.SHA256, SizeBytes: file.SizeBytes,
		})
	}
	return overrides
}

func (inputs *ExecutionInputs) Close() {
	inputs.files.close()
}

func (inputs *ExecutionInputs) Submit(
	ctx context.Context,
	transport http.RoundTripper,
	submit func() (api.JobOperation, error),
) (api.JobOperation, error) {
	defer inputs.Close()
	upload := func(uploads []api.FileUpload) error {
		selected, err := inputs.selectUploads(uploads)
		if err != nil {
			return err
		}
		return inputs.files.upload(ctx, transport, selected)
	}
	return submitWithUploads(submit, upload, "Retry Job execution.")
}

// Select only local snapshots by digest. Never open a path from the server's usages.
func (inputs *ExecutionInputs) selectUploads(uploads []api.FileUpload) ([]api.FileUpload, error) {
	var selected []api.FileUpload
	seen := make(map[string]bool)
	for _, upload := range uploads {
		hash := strings.ToLower(upload.SHA256)
		if _, ok := inputs.files.byHash[hash]; !ok {
			return nil, &output.Error{
				Code: "JOB_INPUT_UNAVAILABLE", ExitCode: 1,
				Message: "Lakehouse requires file content missing from the supplied inputs. Check the saved Job files and --input-file overrides.",
			}
		}
		if !seen[hash] {
			selected = append(selected, upload)
			seen[hash] = true
		}
	}
	return selected, nil
}
