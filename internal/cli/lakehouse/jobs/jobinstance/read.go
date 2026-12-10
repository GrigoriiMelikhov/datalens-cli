package jobinstance

import (
	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/spf13/cobra"
)

func NewCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	group := lakehouse.NewCommandGroup("instances", "Read Lakehouse JobInstances")
	group.AddCommand(getCommand(openSession), listCommand(openSession))
	return group
}

func getCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var instanceID string
	get := &cobra.Command{
		Use:     "get --job-instance-id=JOB_INSTANCE_ID",
		Short:   "Get a Lakehouse JobInstance by ID",
		Example: "  datalens lakehouse jobs instances get --job-instance-id=JOB_INSTANCE_ID",
		Args:    lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runGet(cmd, instanceID, openSession)
		},
	}
	get.Flags().StringVar(&instanceID, "job-instance-id", "", "JobInstance ID returned by Execute (required)")
	return get
}

func runGet(
	cmd *cobra.Command,
	instanceID string,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if err := jobs.ValidateJobInstanceReadID(instanceID, "--job-instance-id"); err != nil {
		return err
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	instance, err := session.Client.GetJobInstance(cmd.Context(), instanceID)
	if err != nil {
		return err
	}
	return session.Output.APIResult(instance)
}

func listCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var jobID string
	var page jobs.PageFlags
	list := &cobra.Command{
		Use:     "list --job-id=JOB_ID",
		Short:   "List a page of JobInstances for a Lakehouse Job",
		Long:    "List a page of JobInstances. Pass a nonempty nextPageToken as --page-token to fetch the next page, even if the current page is empty.",
		Example: "  datalens lakehouse jobs instances list --job-id=JOB_ID",
		Args:    lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runList(cmd, jobID, page, openSession)
		},
	}
	list.Flags().StringVar(&jobID, "job-id", "", "Parent Job ID (required)")
	page.Bind(list, "JobInstances")
	return list
}

func runList(
	cmd *cobra.Command,
	jobID string,
	page jobs.PageFlags,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if err := jobs.ValidateJobInstanceReadID(jobID, "--job-id"); err != nil {
		return err
	}
	size, err := page.Size()
	if err != nil {
		return err
	}
	request := api.ListJobInstancesRequest{JobID: jobID, PageSize: size, PageToken: page.Token}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	result, err := session.Client.ListJobInstances(cmd.Context(), request)
	if err != nil {
		return err
	}
	return jobs.WritePage(session.Output, result)
}
