package jobs

import (
	"context"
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
	transfers, unavailablePaths, err := prepareJobFileTransfers(downloadLinks)
	if err != nil {
		return err
	}
	savedPaths, err := saveJobDownloads(ctx, session.Client.Transport, outputDir, transfers)
	if err != nil {
		return err
	}
	warnAboutUnavailableJobFiles(session.Output.Err, unavailablePaths)
	result := struct {
		JobID            string   `json:"jobId"`
		OutputDir        string   `json:"outputDir"`
		Files            []string `json:"files"`
		UnavailableFiles []string `json:"unavailableFiles,omitempty"`
	}{JobID: jobID, OutputDir: outputDir, Files: savedPaths, UnavailableFiles: unavailablePaths}
	return session.Output.Result(result, fmt.Sprintf("Downloaded %d file(s) from Job %q to %q.\n", len(savedPaths), jobID, outputDir))
}

func warnAboutUnavailableJobFiles(stderr io.Writer, unavailablePaths []string) {
	if len(unavailablePaths) == 0 {
		return
	}
	quotedPaths := make([]string, len(unavailablePaths))
	for i, unavailablePath := range unavailablePaths {
		quotedPaths[i] = strconv.Quote(unavailablePath)
	}
	fmt.Fprintf(stderr, "Warning: Could not download Job files %s.\n", strings.Join(quotedPaths, ", "))
}

type jobFileTransfer struct {
	relativePath string
	signedURL    *url.URL
}

func prepareJobFileTransfers(downloadLinks []api.JobFileDownloadLink) ([]jobFileTransfer, []string, error) {
	transfers := make([]jobFileTransfer, 0, len(downloadLinks))
	filesByLocalPath := make(map[string]api.JobFile, len(downloadLinks))
	var unavailablePaths []string
	for _, downloadLink := range downloadLinks {
		if downloadLink.DownloadURL == "" {
			unavailablePaths = append(unavailablePaths, downloadLink.File.FileDescriptor.Path)
			continue
		}
		localPath, err := localJobFilePath(downloadLink.File)
		if err != nil {
			return nil, nil, err
		}
		signedURL, err := parseSignedJobFileURL(localPath, downloadLink.DownloadURL)
		if err != nil {
			return nil, nil, err
		}
		if previousFile, exists := filesByLocalPath[localPath]; exists {
			if previousFile.SHA256 == downloadLink.File.SHA256 && previousFile.CompressionType == downloadLink.File.CompressionType {
				continue
			}
			return nil, nil, jobDownloadFailure(localPath, "multiple Job files have the same destination")
		}
		filesByLocalPath[localPath] = downloadLink.File
		transfers = append(transfers, jobFileTransfer{relativePath: localPath, signedURL: signedURL})
	}
	return transfers, unavailablePaths, nil
}

func localJobFilePath(file api.JobFile) (string, error) {
	declaredPath := file.FileDescriptor.Path
	if path.IsAbs(declaredPath) || strings.ContainsAny(declaredPath, "\\:") ||
		strings.ContainsFunc(declaredPath, unicode.IsControl) || slices.Contains(strings.Split(declaredPath, "/"), "..") {
		return "", unsafeJobDownloadPath(declaredPath)
	}
	relativePath := path.Clean(declaredPath)
	if relativePath == "." {
		return "", unsafeJobDownloadPath(declaredPath)
	}
	if file.CompressionType == "ZIP" && !strings.EqualFold(path.Ext(relativePath), ".zip") {
		relativePath += ".zip"
	}
	localPath, err := filepath.Localize(relativePath)
	if err != nil {
		return "", unsafeJobDownloadPath(declaredPath)
	}
	return localPath, nil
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
	return writeJobDownload(ctx, root, transfer.relativePath, response.Body)
}

func writeJobDownload(
	ctx context.Context,
	root *os.Root,
	relativePath string,
	responseBody io.Reader,
) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	destinationFile, err := root.OpenFile(relativePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return jobDownloadFailure(relativePath, err.Error())
	}
	_, copyErr := io.Copy(destinationFile, responseBody)
	closeErr := destinationFile.Close()
	cause := context.Cause(ctx)
	if copyErr == nil && closeErr == nil && cause == nil {
		return nil
	}
	if err := root.Remove(relativePath); err != nil {
		return jobDownloadFailure(relativePath, "cannot remove the incomplete file. "+err.Error())
	}
	if cause != nil {
		return cause
	}
	if copyErr != nil {
		return jobDownloadFailure(relativePath, "cannot transfer the file")
	}
	return jobDownloadFailure(relativePath, closeErr.Error())
}

func jobDownloadFailure(filePath, detail string) error {
	return &output.Error{
		Code: "JOB_DOWNLOAD_FAILED", Message: fmt.Sprintf("Cannot download Job file %q: %s.", filePath, detail), ExitCode: 1,
	}
}
