package downloadfiles

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

func ValidateOutputDir(outputDir string) error {
	if strings.TrimSpace(outputDir) == "" || strings.ContainsRune(outputDir, 0) {
		return lakehouse.UsageError("Provide a valid directory with --output-dir.")
	}
	info, err := os.Stat(outputDir)
	if os.IsNotExist(err) || (err == nil && info.IsDir()) {
		return nil
	}
	return lakehouse.UsageError(fmt.Sprintf("Cannot use %q as the output directory.", outputDir))
}

type Resource string

const (
	Job         Resource = "Job"
	JobInstance Resource = "JobInstance"
)

func (resource Resource) errorCode(suffix string) string {
	if resource == JobInstance {
		return "JOB_INSTANCE_" + suffix
	}
	return "JOB_" + suffix
}

type Request struct {
	Resource   Resource
	ID         string
	OutputDir  string
	Links      []api.JobFileDownloadLink
	YAMLConfig string
}

func SaveFiles(
	ctx context.Context,
	session lakehouse.Session,
	request Request,
) error {
	resource, links := request.Resource, request.Links
	unavailable := resource.unavailablePaths(links, nil)
	session.Output.ErrorWarning = resource.unavailableWarning(unavailable)
	if len(links) > 0 && len(unavailable) == len(links) {
		return &output.Error{
			Code:     resource.errorCode("FILES_UNAVAILABLE"),
			Message:  fmt.Sprintf("No %s files were available for download.", resource),
			ExitCode: 1, UnavailableFiles: unavailable,
		}
	}
	transfers, err := resource.prepareJobFileTransfers(links)
	if err != nil {
		return err
	}
	result, err := resource.saveJobDownloads(ctx, session.Client.Transport, request, transfers)
	if err != nil {
		return err
	}
	unavailable = resource.unavailablePaths(links, transfers)
	session.Output.ErrorWarning = resource.downloadWarning(unavailable, transfers)
	result.UnavailableFiles = unavailable
	return resource.report(session.Output, request.ID, result)
}

type downloadResult struct {
	JobID            string   `json:"jobId,omitempty"`
	JobInstanceID    string   `json:"jobInstanceId,omitempty"`
	OutputDir        string   `json:"outputDir"`
	ConfigFile       string   `json:"configFile,omitempty"`
	Files            []string `json:"files"`
	UnavailableFiles []string `json:"unavailableFiles,omitempty"`
}

func (resource Resource) report(
	writer *output.Writer,
	id string,
	result downloadResult,
) error {
	if resource == JobInstance {
		result.JobInstanceID = id
	} else {
		result.JobID = id
	}
	summary := fmt.Sprintf("Downloaded %d file(s) from %s %q to %q.\n", len(result.Files), resource, id, result.OutputDir)
	if result.ConfigFile != "" {
		summary += fmt.Sprintf("Saved the Job configuration to %q.\n", result.ConfigFile)
	}
	if err := writer.Result(result, summary); err != nil {
		return err
	}
	warning := writer.ErrorWarning
	if warning == "" {
		return nil
	}
	writer.ErrorWarning = ""
	_, err := fmt.Fprintln(writer.Err, "Warning: "+warning)
	return err
}

func (resource Resource) unavailablePaths(
	links []api.JobFileDownloadLink,
	savedTransfers []jobFileTransfer,
) []string {
	destinations := make(map[string]bool)
	if resource == JobInstance {
		for _, transfer := range savedTransfers {
			destinations[transfer.relativePath] = true
		}
	}

	var unavailable []string
	for _, link := range links {
		if link.DownloadURL != "" {
			continue
		}
		if len(destinations) != 0 {
			local, generatedArchiveName, err := resource.localJobFilePath(link.File)
			if err == nil && !generatedArchiveName && destinations[local] {
				continue
			}
		}
		unavailable = append(unavailable, link.File.FileDescriptor.Path)
	}
	return unavailable
}

func (resource Resource) downloadWarning(unavailable []string, transfers []jobFileTransfer) string {
	warnings := []string{resource.unavailableWarning(unavailable)}
	for _, transfer := range transfers {
		if transfer.renamedFrom != "" {
			warnings = append(warnings, fmt.Sprintf("Saved archive as %q because %q conflicts with another destination.",
				filepath.ToSlash(transfer.relativePath), filepath.ToSlash(transfer.renamedFrom)))
		}
	}
	return strings.TrimSpace(strings.Join(warnings, " "))
}

func (resource Resource) unavailableWarning(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	quoted := make([]string, len(paths))
	for i, name := range paths {
		quoted[i] = strconv.Quote(name)
	}
	return fmt.Sprintf("Could not download %s files %s.", resource, strings.Join(quoted, ", "))
}

type jobFileDownloadCandidate struct {
	file                 api.JobFile
	preferredPath        string
	signedURL            *url.URL
	generatedArchiveName bool
}

func (resource Resource) prepareJobFileTransfers(downloadLinks []api.JobFileDownloadLink) ([]jobFileTransfer, error) {
	candidates := make([]jobFileDownloadCandidate, 0, len(downloadLinks))
	for _, downloadLink := range downloadLinks {
		candidate, err := resource.jobFileCandidate(downloadLink)
		if err != nil {
			if downloadLink.DownloadURL == "" {
				continue
			}
			return nil, err
		}
		candidates = append(candidates, candidate)
	}
	return resource.assignJobFileDestinations(candidates)
}

func (resource Resource) jobFileCandidate(downloadLink api.JobFileDownloadLink) (jobFileDownloadCandidate, error) {
	file := downloadLink.File
	localPath, generatedArchiveName, err := resource.localJobFilePath(file)
	if err != nil {
		return jobFileDownloadCandidate{}, err
	}
	var signedURL *url.URL
	if downloadLink.DownloadURL != "" {
		signedURL, err = resource.parseSignedJobFileURL(localPath, downloadLink.DownloadURL)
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

func (resource Resource) parseSignedJobFileURL(localPath, downloadURL string) (*url.URL, error) {
	signedURL, ok := lakehouse.ParsePresignedURL(downloadURL)
	if !ok {
		return nil, &output.Error{
			Code: "API_INVALID_RESPONSE", Message: fmt.Sprintf("Lakehouse returned an invalid HTTPS URL for %s file %q.", resource, localPath), ExitCode: 1,
		}
	}
	return signedURL, nil
}

func (resource Resource) jobDownloadFailure(filePath, detail string) error {
	return &output.Error{
		Code: resource.errorCode("DOWNLOAD_FAILED"), Message: fmt.Sprintf("Cannot download %s file %q: %s.", resource, filePath, detail), ExitCode: 1,
	}
}
