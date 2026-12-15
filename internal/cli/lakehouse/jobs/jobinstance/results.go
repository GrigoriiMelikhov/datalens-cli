package jobinstance

import (
	"context"
	"fmt"
	"strings"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs/downloadfiles"
)

func canDownload(err error) bool {
	return err == nil || executionFailure(err) != nil
}

// A timeout or interrupt can stop the download after the job already failed.
// Keep that outcome alongside the command error, just as for a log read error.
func (session runSession) resultError(runErr, downloadErr error) error {
	if downloadErr == nil {
		return runErr
	}
	session.Output.ExecutionError = executionFailure(runErr)
	return downloadErr
}

func (session runSession) saveResults(
	ctx context.Context,
	links []api.JobFileDownloadLink,
	failed int,
	linkErr error,
) (*downloadfiles.RunDownloads, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if len(links) == 0 && failed == 0 && linkErr == nil {
		return nil, nil
	}
	result := &downloadfiles.RunDownloads{}
	if failed > 0 {
		result.Warnings = append(result.Warnings, fmt.Sprintf("The service could not save %d output file(s).", failed))
	}
	if linkErr != nil {
		result.Warnings = append(result.Warnings, "Some output file links could not be read.")
	}
	result.Save(ctx, session.Client.Transport, links, session.logs.files.isLogFile)
	if err := context.Cause(ctx); err != nil {
		session.recordPartialDownloads(result)
		return nil, err
	}
	return result, session.reportDownloads(ctx, result)
}

// Progress notices use the cancelled context. Keep the summary with the error instead.
func (session runSession) recordPartialDownloads(result *downloadfiles.RunDownloads) {
	if len(result.Files) == 0 && len(result.Warnings) == 0 {
		return
	}
	session.Output.PartialDownloads = &result.DownloadSummary
	_ = session.logs.files.message(result.Text())
}

func (session runSession) reportDownloads(ctx context.Context, result *downloadfiles.RunDownloads) error {
	if len(result.Files) > 0 {
		message := fmt.Sprintf("Downloaded %d output file(s) to the working directory.", len(result.Files))
		if err := session.logs.notice(ctx, message); err != nil {
			return err
		}
	}
	for _, warning := range result.Warnings {
		if err := session.logs.notice(ctx, "Warning: "+warning); err != nil {
			return err
		}
	}
	if session.Output.Format == "json" && len(result.Warnings) > 0 {
		warnings := append([]string{session.Output.ErrorWarning}, result.Warnings...)
		session.Output.ErrorWarning = strings.TrimSpace(strings.Join(warnings, " "))
	}
	return nil
}
