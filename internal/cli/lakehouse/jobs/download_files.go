package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

const maxParallelJobDownloads = 3

func downloadFilesCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var jobID, outputDir string
	cmd := &cobra.Command{
		Use:     "download-files --job-id JOB_ID --output-dir DIR",
		Short:   "Download the saved files of a Lakehouse Job",
		Example: "  datalens lakehouse jobs download-files --job-id JOB_ID --output-dir ./job-files",
		Args:    lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDownloadJobFilesCommand(cmd, jobID, outputDir, openSession)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&jobID, "job-id", "", "Job ID returned by Create (required)")
	flags.StringVar(&outputDir, "output-dir", "", "Destination directory for Job files (required)")
	flags.Duration("timeout", 10*time.Minute, "Time limit for authentication and downloading Job files")
	return cmd
}

func runDownloadJobFilesCommand(
	cmd *cobra.Command,
	jobID string,
	outputDir string,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if err := ValidateID(jobID, "--job-id"); err != nil {
		return err
	}
	if err := validateJobOutputDir(outputDir); err != nil {
		return err
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	return downloadJobFiles(cmd.Context(), session, jobID, outputDir)
}

func validateJobOutputDir(outputDir string) error {
	if strings.TrimSpace(outputDir) == "" || strings.ContainsRune(outputDir, 0) {
		return lakehouse.UsageError("Provide a valid directory with --output-dir.")
	}
	info, err := os.Stat(outputDir)
	if os.IsNotExist(err) || (err == nil && info.IsDir()) {
		return nil
	}
	return lakehouse.UsageError(fmt.Sprintf("Cannot use %q as the output directory.", outputDir))
}

func downloadJobFiles(
	ctx context.Context,
	session lakehouse.Session,
	jobID string,
	outputDir string,
) error {
	downloadLinks, err := session.Client.GetJobFileDownloadLinks(ctx, jobID)
	if err != nil {
		return err
	}
	unavailablePaths := unavailableJobFilePaths(downloadLinks)
	warning := unavailableJobFilesWarning(unavailablePaths)
	session.Output.ErrorWarning = warning
	if len(downloadLinks) > 0 && len(unavailablePaths) == len(downloadLinks) {
		return &output.Error{
			Code: "JOB_FILES_UNAVAILABLE", Message: "No Job files were available for download.",
			ExitCode: 1, UnavailableFiles: unavailablePaths,
		}
	}
	transfers, err := prepareJobFileTransfers(downloadLinks)
	if err != nil {
		return err
	}
	savedPaths, err := saveJobDownloads(ctx, session.Client.Transport, outputDir, transfers)
	if err != nil {
		return err
	}
	result := jobDownloadResult{
		JobID:            jobID,
		OutputDir:        outputDir,
		Files:            savedPaths,
		UnavailableFiles: unavailablePaths,
	}
	return reportJobDownloadResult(session.Output, result, warning)
}

type jobDownloadResult struct {
	JobID            string   `json:"jobId"`
	OutputDir        string   `json:"outputDir"`
	Files            []string `json:"files"`
	UnavailableFiles []string `json:"unavailableFiles,omitempty"`
}

func reportJobDownloadResult(
	writer *output.Writer,
	result jobDownloadResult,
	warning string,
) error {
	summary := fmt.Sprintf("Downloaded %d file(s) from Job %q to %q.\n", len(result.Files), result.JobID, result.OutputDir)
	if err := writer.Result(result, summary); err != nil {
		return err
	}
	if warning == "" {
		return nil
	}
	writer.ErrorWarning = ""
	_, err := fmt.Fprintln(writer.Err, "Warning: "+warning)
	return err
}

func unavailableJobFilePaths(downloadLinks []api.JobFileDownloadLink) []string {
	var unavailablePaths []string
	for _, downloadLink := range downloadLinks {
		if downloadLink.DownloadURL == "" {
			unavailablePaths = append(unavailablePaths, downloadLink.File.FileDescriptor.Path)
		}
	}
	return unavailablePaths
}

func unavailableJobFilesWarning(unavailablePaths []string) string {
	if len(unavailablePaths) == 0 {
		return ""
	}
	quotedPaths := make([]string, len(unavailablePaths))
	for i, unavailablePath := range unavailablePaths {
		quotedPaths[i] = strconv.Quote(unavailablePath)
	}
	return "Could not download Job files " + strings.Join(quotedPaths, ", ") + "."
}

type jobFileTransfer struct {
	relativePath string
	signedURL    *url.URL
	sizeBytes    int64
	sha256       string
}

type jobFileDownloadCandidate struct {
	file                 api.JobFile
	preferredPath        string
	signedURL            *url.URL
	generatedArchiveName bool
}

func prepareJobFileTransfers(downloadLinks []api.JobFileDownloadLink) ([]jobFileTransfer, error) {
	candidates := make([]jobFileDownloadCandidate, 0, len(downloadLinks))
	for _, downloadLink := range downloadLinks {
		candidate, err := jobFileCandidate(downloadLink)
		if err != nil {
			if downloadLink.DownloadURL == "" {
				continue
			}
			return nil, err
		}
		candidates = append(candidates, candidate)
	}
	return assignJobFileDestinations(candidates)
}

func jobFileCandidate(downloadLink api.JobFileDownloadLink) (jobFileDownloadCandidate, error) {
	file := downloadLink.File
	localPath, generatedArchiveName, err := localJobFilePath(file)
	if err != nil {
		return jobFileDownloadCandidate{}, err
	}
	var signedURL *url.URL
	if downloadLink.DownloadURL != "" {
		signedURL, err = parseSignedJobFileURL(localPath, downloadLink.DownloadURL)
		if err != nil {
			return jobFileDownloadCandidate{}, err
		}
	}
	return jobFileDownloadCandidate{
		file:                 file,
		preferredPath:        localPath,
		signedURL:            signedURL,
		generatedArchiveName: generatedArchiveName,
	}, nil
}

func localJobFilePath(file api.JobFile) (string, bool, error) {
	declaredPath := file.FileDescriptor.Path
	portablePath := strings.ReplaceAll(declaredPath, "\\", "/")
	if path.IsAbs(portablePath) || strings.ContainsRune(portablePath, ':') ||
		strings.ContainsFunc(portablePath, unicode.IsControl) || slices.Contains(strings.Split(portablePath, "/"), "..") {
		return "", false, unsafeJobDownloadPath(declaredPath)
	}
	relativePath := path.Clean(portablePath)
	generatedArchiveName := file.CompressionType == "ZIP" && !strings.EqualFold(path.Ext(relativePath), ".zip")
	switch {
	case relativePath == "." && generatedArchiveName:
		relativePath = "job-module.zip"
	case relativePath == ".":
		return "", false, unsafeJobDownloadPath(declaredPath)
	case generatedArchiveName:
		relativePath += ".zip"
	}
	localPath, err := filepath.Localize(relativePath)
	if err != nil {
		return "", false, unsafeJobDownloadPath(declaredPath)
	}
	return localPath, generatedArchiveName, nil
}

func assignJobFileDestinations(candidates []jobFileDownloadCandidate) ([]jobFileTransfer, error) {
	reservedPaths := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		if !candidate.generatedArchiveName {
			reservedPaths[strings.ToLower(candidate.preferredPath)] = true
		}
		for dir := filepath.Dir(candidate.preferredPath); dir != "."; dir = filepath.Dir(dir) {
			reservedPaths[strings.ToLower(dir)] = true
		}
	}

	filePositions := make(map[jobFileIdentity]int, len(candidates))
	transfers := make([]jobFileTransfer, len(candidates))
	for index, candidate := range candidates {
		identity := jobFileIdentity{
			preferredPath:        candidate.preferredPath,
			sha256:               strings.ToLower(candidate.file.SHA256),
			sizeBytes:            candidate.file.SizeBytes,
			generatedArchiveName: candidate.generatedArchiveName,
		}
		if previousIndex, seen := filePositions[identity]; seen {
			if transfers[previousIndex].signedURL == nil {
				transfers[previousIndex].signedURL = candidate.signedURL
			}
			continue
		}
		filePositions[identity] = index
		localPath := candidate.preferredPath
		if candidate.generatedArchiveName {
			localPath = availableArchivePath(localPath, reservedPaths)
			reservedPaths[strings.ToLower(localPath)] = true
		}
		transfers[index] = jobFileTransfer{
			relativePath: localPath,
			signedURL:    candidate.signedURL,
			sizeBytes:    candidate.file.SizeBytes,
			sha256:       candidate.file.SHA256,
		}
	}

	transfers = slices.DeleteFunc(transfers, func(transfer jobFileTransfer) bool { return transfer.signedURL == nil })
	if err := validateJobFileDestinations(transfers); err != nil {
		return nil, err
	}
	return transfers, nil
}

type jobFileIdentity struct {
	preferredPath        string
	sha256               string
	sizeBytes            int64
	generatedArchiveName bool
}

func validateJobFileDestinations(transfers []jobFileTransfer) error {
	filePaths := make(map[string]bool, len(transfers))
	for _, transfer := range transfers {
		key := strings.ToLower(transfer.relativePath)
		if filePaths[key] {
			return jobDownloadFailure(transfer.relativePath, "multiple Job paths use the same destination")
		}
		filePaths[key] = true
	}
	for _, transfer := range transfers {
		for dir := filepath.Dir(transfer.relativePath); dir != "."; dir = filepath.Dir(dir) {
			if filePaths[strings.ToLower(dir)] {
				return jobDownloadFailure(transfer.relativePath, "a destination directory conflicts with a Job file")
			}
		}
	}
	return nil
}

func availableArchivePath(preferredPath string, reservedArchivePaths map[string]bool) string {
	extension := filepath.Ext(preferredPath)
	stem := strings.TrimSuffix(preferredPath, extension)
	localPath := preferredPath
	for suffix := 2; reservedArchivePaths[strings.ToLower(localPath)]; suffix++ {
		localPath = fmt.Sprintf("%s-%d%s", stem, suffix, extension)
	}
	return localPath
}

func unsafeJobDownloadPath(declaredPath string) error {
	return &output.Error{
		Code: "API_INVALID_RESPONSE", Message: fmt.Sprintf("Lakehouse returned an unsafe Job file path %q.", declaredPath), ExitCode: 1,
	}
}

func parseSignedJobFileURL(localPath, downloadURL string) (*url.URL, error) {
	signedURL, err := url.Parse(downloadURL)
	if err != nil || isInvalidPresignedURL(signedURL) {
		return nil, &output.Error{
			Code: "API_INVALID_RESPONSE", Message: fmt.Sprintf("Lakehouse returned an invalid HTTPS URL for Job file %q.", localPath), ExitCode: 1,
		}
	}
	return signedURL, nil
}

func saveJobDownloads(
	ctx context.Context,
	transport http.RoundTripper,
	outputDir string,
	transfers []jobFileTransfer,
) ([]string, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return nil, jobDownloadFailure(outputDir, err.Error())
	}
	root, err := os.OpenRoot(outputDir)
	if err != nil {
		return nil, jobDownloadFailure(outputDir, err.Error())
	}
	defer root.Close()

	if err := transferJobFiles(ctx, transport, root, transfers); err != nil {
		return nil, err
	}
	savedPaths := make([]string, 0, len(transfers))
	for _, transfer := range transfers {
		savedPaths = append(savedPaths, filepath.ToSlash(transfer.relativePath))
	}
	return savedPaths, nil
}

func transferJobFiles(
	ctx context.Context,
	transport http.RoundTripper,
	root *os.Root,
	transfers []jobFileTransfer,
) error {
	client := newJobObjectStorageClient(transport)
	transferContext, stopTransfers := context.WithCancelCause(ctx)
	defer stopTransfers(nil)
	pendingTransfers := make(chan jobFileTransfer, len(transfers))
	for _, transfer := range transfers {
		pendingTransfers <- transfer
	}
	close(pendingTransfers)

	var workers sync.WaitGroup
	for range min(maxParallelJobDownloads, len(transfers)) {
		workers.Go(func() {
			for transfer := range pendingTransfers {
				if transferContext.Err() != nil {
					return
				}
				if err := saveJobDownload(transferContext, client, root, transfer); err != nil {
					stopTransfers(err)
					return
				}
			}
		})
	}
	workers.Wait()
	return context.Cause(transferContext)
}

func saveJobDownload(
	ctx context.Context,
	client *http.Client,
	root *os.Root,
	transfer jobFileTransfer,
) error {
	if err := root.MkdirAll(filepath.Dir(transfer.relativePath), 0755); err != nil {
		return jobDownloadFailure(transfer.relativePath, err.Error())
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, transfer.signedURL.String(), nil)
	if err != nil {
		return jobDownloadFailure(transfer.relativePath, "cannot build the Object Storage request")
	}
	request.Header.Set("Accept-Encoding", "identity")
	response, err := client.Do(request)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return jobDownloadFailure(transfer.relativePath, "cannot reach Object Storage")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return jobDownloadFailure(transfer.relativePath, fmt.Sprintf("Object Storage returned HTTP %d", response.StatusCode))
	}
	return writeJobDownload(ctx, root, transfer, response.Body)
}

func writeJobDownload(
	ctx context.Context,
	root *os.Root,
	transfer jobFileTransfer,
	responseBody io.Reader,
) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	relativePath := transfer.relativePath
	destinationFile, err := root.OpenFile(relativePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return jobDownloadFailure(relativePath, err.Error())
	}
	copyErr := copyAndVerifyJobFile(destinationFile, responseBody, transfer)
	closeErr := destinationFile.Close()
	if copyErr == nil && closeErr == nil {
		return nil
	}
	removeErr := root.Remove(relativePath)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if removeErr != nil {
		return jobDownloadFailure(relativePath, "cannot remove the incomplete file. "+removeErr.Error())
	}
	if copyErr != nil {
		return jobDownloadFailure(relativePath, copyErr.Error())
	}
	return jobDownloadFailure(relativePath, closeErr.Error())
}

func copyAndVerifyJobFile(destination io.Writer, source io.Reader, transfer jobFileTransfer) error {
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(destination, hash), io.LimitReader(source, transfer.sizeBytes))
	if err != nil {
		var pathError *os.PathError
		if errors.As(err, &pathError) && pathError.Op == "write" {
			return fmt.Errorf("cannot write the file: %w", pathError.Err)
		}
		return errors.New("cannot read the file from Object Storage")
	}
	if written != transfer.sizeBytes {
		return errors.New("file size does not match the Job file descriptor")
	}
	if _, err := io.CopyN(io.Discard, source, 1); err != io.EOF {
		if err == nil {
			return errors.New("file size does not match the Job file descriptor")
		}
		return errors.New("cannot read the file from Object Storage")
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), transfer.sha256) {
		return errors.New("file SHA-256 does not match the Job file descriptor")
	}
	return nil
}

func jobDownloadFailure(filePath, detail string) error {
	return &output.Error{
		Code: "JOB_DOWNLOAD_FAILED", Message: fmt.Sprintf("Cannot download Job file %q: %s.", filePath, detail), ExitCode: 1,
	}
}
