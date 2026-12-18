package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs/downloadfiles"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

// ExecutionInputs keeps the metadata and the exact bytes it describes together until submission.
type ExecutionInputs struct {
	Overrides []api.InputFileOverride
	files     *preparedJobFiles
}

func PrepareExecutionInputs(ctx context.Context, inputs []api.FileDescriptor) (*ExecutionInputs, error) {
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
		selected, err := inputs.selectUploads(ctx, uploads)
		if err != nil {
			return err
		}
		return inputs.files.upload(ctx, transport, selected)
	}
	return submitWithUploads(submit, upload, "Retry Job execution.")
}

// Prepare all missing content before starting any PUT.
func (inputs *ExecutionInputs) selectUploads(ctx context.Context, uploads []api.FileUpload) ([]api.FileUpload, error) {
	var selected []api.FileUpload
	seen := make(map[string]bool)
	for _, upload := range uploads {
		hash := strings.ToLower(upload.SHA256)
		if seen[hash] {
			continue
		}
		if _, ok := inputs.files.byHash[hash]; !ok {
			if err := inputs.files.restoreInput(ctx, upload); err != nil {
				return nil, err
			}
		}
		selected = append(selected, upload)
		seen[hash] = true
	}
	return selected, nil
}

func (files *preparedJobFiles) restoreInput(ctx context.Context, upload api.FileUpload) error {
	if digest, err := hex.DecodeString(upload.SHA256); err != nil || len(digest) != sha256.Size {
		return badUploadInstructions("Lakehouse returned an invalid SHA-256 for a missing Job file.")
	}
	root, err := os.OpenRoot(".")
	if err != nil {
		return &output.Error{Code: "JOB_FILE_INVALID", Message: "Cannot open the working directory.", ExitCode: 1}
	}
	defer root.Close()
	if err := files.ensureSnapshotDir(); err != nil {
		return err
	}
	return files.matchUsage(ctx, root, upload)
}

func (files *preparedJobFiles) matchUsage(
	ctx context.Context,
	root *os.Root,
	upload api.FileUpload,
) error {
	var paths []string
	for _, usage := range upload.Usages {
		for _, path := range savedInputPaths(usage, upload.SHA256) {
			if err := context.Cause(ctx); err != nil {
				return err
			}
			paths = append(paths, fmt.Sprintf("%q", path))
			if file, ok := files.snapshotUsage(ctx, root, path, usage); ok {
				return files.addSnapshot(file)
			}
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return unavailableInput(paths)
}

func savedInputPaths(usage api.JobFile, hash string) []string {
	path := usage.FileDescriptor.Path
	portable := strings.ReplaceAll(path, "\\", "/")
	if isInvalidJobFilePath(path) || isInvalidJobFilePath(portable) || strings.ContainsRune(portable, ':') {
		return nil
	}
	if !strings.EqualFold(usage.SHA256, hash) || !usage.SupportsDownloadCompression() {
		return nil
	}
	if archive, ok := downloadfiles.GeneratedArchivePath(usage); ok {
		return []string{archive, path}
	}
	return []string{path}
}

// Server-provided paths stay under root. Restore ZIPs byte-for-byte, never rebuild a module.
func (files *preparedJobFiles) snapshotUsage(
	ctx context.Context,
	root *os.Root,
	path string,
	usage api.JobFile,
) (preparedJobFile, bool) {
	_, info, err := resolveJobFileSource(root, path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != usage.SizeBytes {
		return preparedJobFile{}, false
	}
	file, err := snapshotJobFile(ctx, root, files.dir, path, false)
	if err != nil {
		return preparedJobFile{}, false
	}
	if file.SizeBytes != usage.SizeBytes || !strings.EqualFold(file.SHA256, usage.SHA256) {
		_ = os.Remove(file.filename)
		return preparedJobFile{}, false
	}
	return file, true
}

func unavailableInput(paths []string) error {
	message := "Cannot find matching Job content in the working directory."
	if len(paths) > 0 {
		message += " Check the size and SHA-256 of " + strings.Join(paths, ", ") + "."
	}
	return &output.Error{Code: "JOB_INPUT_UNAVAILABLE", ExitCode: 1, Message: message}
}
