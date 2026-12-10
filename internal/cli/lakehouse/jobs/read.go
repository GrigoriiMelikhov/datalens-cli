package jobs

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/output"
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
	if err := ValidateID(jobID, "--job-id"); err != nil {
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

func ValidateID(id, flag string) error {
	return validateID(id, flag, strings.TrimSpace(id) == "")
}

func ValidateJobInstanceReadID(id, flag string) error {
	return validateID(id, flag, api.IsBlankLakehouseID(id))
}

func validateID(id, flag string, blank bool) error {
	if blank || utf8.RuneCountInString(id) > 50 {
		return lakehouse.UsageError("Provide a nonempty " + flag + " of at most 50 characters.")
	}
	return nil
}

func listJobsCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var collectionID string
	var page PageFlags
	list := &cobra.Command{
		Use:     "list --collection-id COLLECTION_ID",
		Short:   "List a page of Lakehouse Jobs in a collection",
		Long:    "List a page of Lakehouse Jobs. Pass nextPageToken from the result as --page-token to fetch the next page.",
		Example: "  datalens lakehouse jobs list --collection-id COLLECTION_ID",
		Args:    lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runListJobs(cmd, collectionID, page, openSession)
		},
	}
	list.Flags().StringVar(&collectionID, "collection-id", "", "Collection ID (required)")
	page.Bind(list, "Jobs")
	return list
}

func runListJobs(
	cmd *cobra.Command,
	collectionID string,
	page PageFlags,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if err := ValidateID(collectionID, "--collection-id"); err != nil {
		return err
	}
	size, err := page.Size()
	if err != nil {
		return err
	}
	request := api.ListJobsRequest{CollectionID: collectionID, PageSize: size, PageToken: page.Token}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	result, err := session.Client.ListJobs(cmd.Context(), request)
	if err != nil {
		return err
	}
	return WritePage(session.Output, result)
}

const maxPageSize = 100

type PageFlags struct {
	size  string
	Token string
}

func (page *PageFlags) Bind(cmd *cobra.Command, resource string) {
	flags := cmd.Flags()
	sizeHelp := fmt.Sprintf("Maximum `count` of %s per page (1–%d)", resource, maxPageSize)
	flags.StringVar(&page.size, "page-size", "10", sizeHelp)
	flags.StringVar(&page.Token, "page-token", "", "Continuation token from the previous page")
}

func (page PageFlags) Size() (int, error) {
	size, err := strconv.ParseInt(page.size, 10, 64)
	if err != nil || size < 1 || size > maxPageSize {
		return 0, lakehouse.UsageError(fmt.Sprintf("--page-size must be between 1 and %d.", maxPageSize))
	}
	return int(size), nil
}

func WritePage(writer *output.Writer, page any) error {
	result, err := json.Marshal(page)
	if err != nil {
		return err
	}
	return writer.APIResult(result)
}
