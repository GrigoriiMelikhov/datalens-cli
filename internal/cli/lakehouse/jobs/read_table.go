package jobs

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

type tableRecord struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	JobID       string          `json:"jobId"`
	CreatedBy   string          `json:"createdById"`
	CreatedAt   json.RawMessage `json:"createdAt"`
	State       struct {
		Status     string          `json:"status"`
		FinishedAt json.RawMessage `json:"finishedAt"`
		StartedAt  json.RawMessage `json:"startedAt"`
	} `json:"state"`
}

func writeTable(
	cmd *cobra.Command,
	writer *output.Writer,
	result any,
) error {
	var table string
	var err error
	switch value := result.(type) {
	case json.RawMessage:
		table, err = renderTable([]json.RawMessage{value}, "", cmd.Parent().Name() == "instances")
	case api.ListJobsResponse:
		table, err = renderTable(value.Jobs, value.NextPageToken, false)
	case api.ListJobInstancesResponse:
		table, err = renderTable(value.JobInstances, value.NextPageToken, true)
	default:
		return fmt.Errorf("unsupported table result %T", result)
	}
	if err != nil {
		return err
	}
	return writeReadOutput(cmd, writer, func(out *output.Writer) error {
		return out.Result(nil, table)
	})
}

func renderTable(
	rows []json.RawMessage,
	next string,
	instances bool,
) (string, error) {
	var text strings.Builder
	table := tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, tableHeader(instances))
	for _, raw := range rows {
		var row tableRecord
		if err := jsonv2.Unmarshal(raw, &row); err != nil || row.ID == "" {
			return "", &output.Error{
				Code: "API_INVALID_RESPONSE", ExitCode: 1,
				Message: "Cannot display the API response as a table.",
			}
		}
		fmt.Fprintln(table, row.line(instances))
	}
	if err := table.Flush(); err != nil {
		return "", err
	}
	if next != "" {
		fmt.Fprintln(&text, "nextPageToken:", tableCell(next))
	}
	return text.String(), nil
}

func tableHeader(instances bool) string {
	if instances {
		return "ID\tJOB ID\tSTATUS\tCREATED AT\tSTARTED AT\tFINISHED AT\tCREATED BY"
	}
	return "ID\tNAME\tDESCRIPTION\tCREATED AT\tCREATED BY"
}

func (row tableRecord) line(instance bool) string {
	var cells []string
	if instance {
		cells = []string{row.ID, row.JobID, row.State.Status, tableTime(row.CreatedAt),
			tableTime(row.State.StartedAt), tableTime(row.State.FinishedAt), row.CreatedBy}
	} else {
		cells = []string{row.ID, row.Name, row.Description, tableTime(row.CreatedAt), row.CreatedBy}
	}
	for index, cell := range cells {
		cells[index] = tableCell(cell)
	}
	return strings.Join(cells, "\t")
}

func tableCell(value string) string {
	if value == "" {
		return "-"
	}
	// Keep tabs, newlines and terminal escape sequences inside one cell.
	var cell strings.Builder
	for _, r := range value {
		if unicode.IsPrint(r) {
			cell.WriteRune(r)
			continue
		}
		quoted := strconv.QuoteRune(r)
		cell.WriteString(quoted[1 : len(quoted)-1])
	}
	return cell.String()
}

func tableTime(raw json.RawMessage) string {
	var stamp struct {
		Seconds json.Number `json:"seconds"`
	}
	if json.Unmarshal(raw, &stamp) == nil {
		if seconds, err := stamp.Seconds.Int64(); err == nil {
			return time.Unix(seconds, 0).UTC().Format(time.RFC3339)
		}
	}
	var timestamp string
	if json.Unmarshal(raw, &timestamp) != nil {
		return ""
	}
	parsed, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		return ""
	}
	return parsed.UTC().Format(time.RFC3339)
}
