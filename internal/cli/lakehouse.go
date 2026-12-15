package cli

import (
	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs/jobinstance"
	"github.com/spf13/cobra"
)

func (a *app) lakehouseCommand() *cobra.Command {
	jobCommands := jobs.NewCommand(a.lakehouseSession, &a.prompter)
	jobCommands.AddCommand(
		jobinstance.NewExecuteCommand(a.lakehouseSession),
		jobinstance.NewCommand(a.lakehouseSession, &a.prompter, &a.writer),
	)
	return lakehouse.NewCommand(jobCommands)
}

func (a *app) lakehouseSession(cmd *cobra.Command) (lakehouse.Session, error) {
	profile, err := a.selectedProfile()
	if err != nil {
		return lakehouse.Session{}, err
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
		client.HelperStderr = &commandStream{ctx: cmd.Context(), dest: cmd.ErrOrStderr()}
	}
	client, err = client.WithResolvedToken(cmd.Context())
	if err != nil {
		return lakehouse.Session{ProfileName: profile.name}, err
	}
	return lakehouse.Session{
		ProfileName: profile.name,
		Client:      client,
		Output:      &a.writer,
	}, nil
}
