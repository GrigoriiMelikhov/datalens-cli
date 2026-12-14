package jobinstance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

const logRequestTimeout = 30 * time.Second

func logsCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	var instanceID, from string
	cmd := &cobra.Command{
		Use:   "logs --job-instance-id=JOB_INSTANCE_ID",
		Short: "Read available Lakehouse JobInstance logs",
		Long: "Read logs from the beginning or the specified offset. Stop at the first empty batch " +
			"or after printing the final batch. If the command read any records and more logs " +
			"may appear, it prints the last offset and the next --offset to stderr.",
		Example: "  datalens lakehouse jobs instances logs --job-instance-id=JOB_INSTANCE_ID",
		Args:    lakehouse.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLogs(cmd, instanceID, from, openSession)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&instanceID, "job-instance-id", "", "JobInstance ID returned by Execute (required)")
	flags.StringVar(&from, "offset", "0", "Start reading at this offset, inclusive (nonnegative decimal)")
	flags.Duration("timeout", 0, "Time limit for the entire command (unlimited by default)")
	return cmd
}

func runLogs(
	cmd *cobra.Command,
	instanceID string,
	from string,
	openSession func(*cobra.Command) (lakehouse.Session, error),
) error {
	if err := jobs.ValidateID(instanceID, "--job-instance-id"); err != nil {
		return err
	}
	offset, err := api.ParseJobLogOffset(from)
	if err != nil {
		return lakehouse.UsageError("Provide a nonnegative decimal offset up to 9223372036854775807 for --offset.")
	}
	session, err := openSession(cmd)
	if err != nil {
		return err
	}
	return printAvailableLogs(cmd, session, instanceID, offset)
}

type logOutput struct {
	output.Writer
	jsonArrayStarted   bool
	partialJSONRecord  bool
	stderrNeedsNewline bool
}

type logContinuation struct {
	LastOffset int64 `json:"lastOffset,string"`
	NextOffset int64 `json:"nextOffset,string"`
}

func printAvailableLogs(
	cmd *cobra.Command,
	session lakehouse.Session,
	instanceID string,
	offset int64,
) error {
	ctx := cmd.Context()
	writer := logOutput{Writer: *session.Output}
	writer.Err = cmd.ErrOrStderr()
	continuation, readErr := readAvailableLogs(ctx, session.Client, instanceID, offset, &writer)
	if finishErr := writer.finish(ctx, readErr); finishErr != nil {
		return finishErr
	}
	return writer.writeSummary(continuation)
}

func readAvailableLogs(
	ctx context.Context,
	client api.LakehouseClient,
	instanceID string,
	offset int64,
	writer *logOutput,
) (*logContinuation, error) {
	var continuation *logContinuation
	for {
		batch, err := readLogBatch(ctx, client, instanceID, offset)
		if err != nil {
			return nil, err
		}
		if err := writer.writeRecords(ctx, batch.Records); err != nil {
			return nil, err
		}
		if batch.Finished {
			return nil, context.Cause(ctx)
		}
		if len(batch.Records) == 0 {
			return continuation, context.Cause(ctx)
		}
		offset = batch.LastOffset + 1
		continuation = &logContinuation{LastOffset: batch.LastOffset, NextOffset: offset}
	}
}

func readLogBatch(
	ctx context.Context,
	client api.LakehouseClient,
	instanceID string,
	offset int64,
) (api.JobLogBatch, error) {
	if err := context.Cause(ctx); err != nil {
		return api.JobLogBatch{}, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, logRequestTimeout)
	defer cancel()
	return client.ReadJobInstanceLogs(requestCtx, instanceID, offset)
}

func (writer *logOutput) writeRecords(ctx context.Context, records []api.JobLogRecord) error {
	for _, record := range records {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if err := writer.write(ctx, record); err != nil {
			return err
		}
	}
	return nil
}

func (writer *logOutput) write(ctx context.Context, record api.JobLogRecord) error {
	if writer.Format == "json" {
		return writer.writeJSON(ctx, record.JSON)
	}
	if record.Stream == "OUT" {
		_, err := writeLogBytes(ctx, writer.Out, record.Content)
		return err
	}
	_, err := writeLogBytes(ctx, writer.Err, record.Content)
	if err == nil && len(record.Content) > 0 {
		writer.stderrNeedsNewline = record.Content[len(record.Content)-1] != '\n'
	}
	return err
}

func (writer *logOutput) writeJSON(ctx context.Context, raw json.RawMessage) error {
	var entry bytes.Buffer
	if writer.jsonArrayStarted {
		entry.WriteString(",\n")
	} else {
		entry.WriteString("[\n")
	}
	if err := json.Compact(&entry, raw); err != nil {
		return err
	}
	bytesWritten, err := writeLogBytes(ctx, writer.Out, entry.Bytes())
	if bytesWritten == entry.Len() {
		writer.jsonArrayStarted = true
	} else if bytesWritten > 0 {
		writer.partialJSONRecord = true
	}
	return err
}

func writeLogBytes(
	ctx context.Context,
	dst io.Writer,
	data []byte,
) (int, error) {
	if err := context.Cause(ctx); err != nil {
		return 0, err
	}
	if writer, ok := dst.(interface {
		WriteContext(context.Context, []byte) (int, error)
	}); ok {
		return writer.WriteContext(ctx, data)
	}
	bytesWritten, err := dst.Write(data)
	if err == nil && bytesWritten != len(data) {
		err = io.ErrShortWrite
	}
	return bytesWritten, err
}

func (writer *logOutput) finish(ctx context.Context, readErr error) error {
	if readErr != nil {
		// Best effort only. Preserve the read error even if the final write fails.
		closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
		defer cancel()
		if writer.stderrNeedsNewline {
			_, _ = writeLogBytes(closing, writer.Err, []byte("\n"))
		}
		if writer.shouldFinishJSON(readErr) {
			_ = writer.closeJSONArray(closing)
		}
		return readErr
	}
	if writer.shouldFinishJSON(readErr) {
		return writer.closeJSONArray(ctx)
	}
	return nil
}

func (writer *logOutput) shouldFinishJSON(readErr error) bool {
	if writer.Format != "json" || writer.partialJSONRecord {
		return false
	}
	// An empty array indicates a successful read with no records.
	return writer.jsonArrayStarted || readErr == nil
}

func (writer *logOutput) closeJSONArray(ctx context.Context) error {
	closing := "[]\n"
	if writer.jsonArrayStarted {
		closing = "\n]\n"
	}
	_, err := writeLogBytes(ctx, writer.Out, []byte(closing))
	return err
}

func (writer logOutput) writeSummary(continuation *logContinuation) error {
	if writer.stderrNeedsNewline && (continuation != nil || writer.Diagnostics != nil) {
		if _, err := io.WriteString(writer.Err, "\n"); err != nil {
			return err
		}
	}
	if continuation == nil {
		return writer.WriteDiagnostics()
	}
	// Keep stdout exclusively for log records.
	writer.Out = writer.Err
	text := fmt.Sprintf("Last offset: %d. Continue with --offset=%d.\n", continuation.LastOffset, continuation.NextOffset)
	return writer.Result(continuation, text)
}
