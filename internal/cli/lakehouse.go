package cli

import (
	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs/job"
	"github.com/spf13/cobra"
)

func (a *app) lakehouseCommand() *cobra.Command {
	return job.NewCommand(a.lakehouseSession)
}

func (a *app) lakehouseSession(cmd *cobra.Command) (job.Session, error) {
	profile, err := a.selectedProfile()
	if err != nil {
		return job.Session{}, err
	}
	client := api.LakehouseClient{
		Profile:   profile.Profile,
		LookupEnv: a.options.LookupEnv,
		Transport: a.options.Transport,
	}
	if profile.RequiresOrganization() && profile.OrganizationID == "" {
		client.Profile.OrganizationID = client.LookupEnv("DATALENS_ORG_ID")
	}
	if cmd.Flags().Changed("auth-token") {
		client.ExplicitToken = &a.authToken
	}
	if a.format == "text" {
		client.HelperStderr = cmd.ErrOrStderr()
	}
	client, err = client.WithResolvedToken(cmd.Context())
	if err != nil {
		return job.Session{}, err
	}
	return job.Session{
		Client: client,
		Output: &a.writer,
	}, nil
}
