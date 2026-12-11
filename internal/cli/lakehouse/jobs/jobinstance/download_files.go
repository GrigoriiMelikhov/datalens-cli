package jobinstance

import (
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs/downloadfiles"
	"github.com/spf13/cobra"
)

func downloadFilesCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var options downloadOptions
	cmd := &cobra.Command{
		Use:     "download-files --job-instance-id=JOB_INSTANCE_ID --output-dir=DIR",
		Short:   "Download a Lakehouse JobInstance's saved output files",
		Example: "  datalens lakehouse jobs instances download-files --job-instance-id=JOB_INSTANCE_ID --output-dir=./run-files",
		Args:    lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDownloadFiles(cmd, options, openSession)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&options.instanceID, "job-instance-id", "", "JobInstance ID returned by Execute (required)")
	flags.StringVar(&options.outputDir, "output-dir", "", "Destination directory for JobInstance files (required)")
	flags.BoolVar(&options.withLogs, "with-logs", false, "Include saved log files")
	flags.BoolVar(&options.withDiagnostics, "with-diagnostics", false, "Include saved diagnostic files")
	flags.Duration("timeout", 10*time.Minute, "Time limit for authentication and downloading JobInstance files")
	return cmd
}

type downloadOptions struct {
	instanceID      string
	outputDir       string
	withLogs        bool
	withDiagnostics bool
}

func runDownloadFiles(
	cmd *cobra.Command,
	options downloadOptions,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if err := jobs.ValidateID(options.instanceID, "--job-instance-id"); err != nil {
		return err
	}
	if err := downloadfiles.ValidateOutputDir(options.outputDir); err != nil {
		return err
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	links, err := session.Client.GetJobInstanceFileDownloadLinks(ctx, options.instanceID, options.withLogs, options.withDiagnostics)
	if err != nil {
		return err
	}
	return downloadfiles.SaveFiles(ctx, session, downloadfiles.Request{
		Resource:  downloadfiles.JobInstance,
		ID:        options.instanceID,
		OutputDir: options.outputDir,
		Links:     links,
	})
}
