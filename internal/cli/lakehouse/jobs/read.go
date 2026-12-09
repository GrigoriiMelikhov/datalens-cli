package jobs

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/spf13/cobra"
)

func getJobCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var jobID string
	get := &cobra.Command{
		Use:     "get --job-id JOB_ID",
		Short:   "Get a Lakehouse Job by ID",
		Example: "  datalens lakehouse jobs get --job-id JOB_ID",
		Args:    lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runGetJob(cmd, jobID, openSession)
		},
	}
	get.Flags().StringVar(&jobID, "job-id", "", "Job ID returned by Create (required)")
	return get
}

func runGetJob(
	cmd *cobra.Command,
	jobID string,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if err := validateReadID(jobID, "--job-id"); err != nil {
		return err
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	result, err := session.Client.GetJob(cmd.Context(), jobID)
	if err != nil {
		return err
	}
	return session.Output.APIResult(result)
}

func validateReadID(id, flag string) error {
	if strings.TrimSpace(id) == "" || utf8.RuneCountInString(id) > 50 {
		return lakehouse.UsageError("Provide a nonempty " + flag + " of at most 50 characters.")
	}
	return nil
}

func listJobsCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var request api.ListJobsRequest
	var pageSize string
	list := &cobra.Command{
		Use:     "list --collection-id COLLECTION_ID",
		Short:   "List a page of Lakehouse Jobs in a collection",
		Long:    "List a page of Lakehouse Jobs. Pass nextPageToken from the result as --page-token to fetch the next page.",
		Example: "  datalens lakehouse jobs list --collection-id COLLECTION_ID",
		Args:    lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runListJobs(cmd, request, pageSize, openSession)
		},
	}
	flags := list.Flags()
	flags.StringVar(&request.CollectionID, "collection-id", "", "Collection ID (required)")
	flags.StringVar(&pageSize, "page-size", "10", "Maximum `count` of Jobs per page (1–100)")
	flags.StringVar(&request.PageToken, "page-token", "", "Continuation token from the previous page")
	return list
}

func runListJobs(
	cmd *cobra.Command,
	request api.ListJobsRequest,
	pageSize string,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if err := validateReadID(request.CollectionID, "--collection-id"); err != nil {
		return err
	}
	size, err := parsePageSize(pageSize)
	if err != nil {
		return err
	}
	request.PageSize = size
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	page, err := session.Client.ListJobs(cmd.Context(), request)
	if err != nil {
		return err
	}
	result, err := json.Marshal(page)
	if err != nil {
		return err
	}
	return session.Output.APIResult(result)
}

func parsePageSize(value string) (int, error) {
	size, err := strconv.ParseInt(value, 10, 64)
	if err != nil || size < 1 || size > 100 {
		return 0, lakehouse.UsageError("--page-size must be between 1 and 100.")
	}
	return int(size), nil
}
