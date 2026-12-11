package jobs

import (
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs/downloadfiles"
	"github.com/spf13/cobra"
)

func downloadFilesCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var jobID, outputDir string
	cmd := &cobra.Command{
		Use:     "download-files --job-id JOB_ID --output-dir DIR",
		Short:   "Download the configuration and files of a Lakehouse Job",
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
	if err := downloadfiles.ValidateOutputDir(outputDir); err != nil {
		return err
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}

	download, err := session.Client.GetJobDownload(cmd.Context(), jobID)
	if err != nil {
		return err
	}
	return downloadfiles.SaveFiles(cmd.Context(), session, downloadfiles.Request{
		Resource:   downloadfiles.Job,
		ID:         jobID,
		OutputDir:  outputDir,
		Links:      download.Files,
		YAMLConfig: download.YAMLConfig,
	})
}
