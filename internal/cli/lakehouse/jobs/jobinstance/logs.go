package jobinstance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func logsCommand(openSession func(*cobra.Command) (lakehouse.Session, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "logs --job-instance-id=JOB_INSTANCE_ID",
		Short: "Read available Lakehouse JobInstance logs",
		Long: "Read logs from the beginning or the specified offset. Stop at the first empty batch " +
			"or after printing the final batch. If the command read any records and more logs " +
			"may appear, it prints the last offset and the next --offset to stderr.",
		Example: "  datalens lakehouse jobs instances logs --job-instance-id=JOB_INSTANCE_ID",
	}
	bindLogFlags(cmd, func(cmd *cobra.Command, reader *logReader) error {
		session, err := openRunSession(cmd, openSession)
		if err != nil {
			return err
		}
		reader.polling = session.polling
		reader.client = session.Client
		return printAvailableLogs(cmd, session, reader)
	})
	return cmd
}

func bindLogFlags(
	cmd *cobra.Command,
	run func(*cobra.Command, *logReader) error,
) {
	var instanceID, from string
	flags := cmd.Flags()
	flags.StringVar(&instanceID, "job-instance-id", "", "JobInstance ID returned by Execute (required)")
	flags.StringVar(&from, "offset", "0", "Start reading at this offset, inclusive (nonnegative decimal)")
	flags.Duration("timeout", 0, "Time limit for the entire command (unlimited by default)")
	cmd.Args = lakehouse.NoArgs
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		if err := jobs.ValidateID(instanceID, "--job-instance-id"); err != nil {
			return err
		}
		offset, err := api.ParseJobLogOffset(from)
		if err != nil {
			return lakehouse.UsageError("Provide a nonnegative decimal offset up to 9223372036854775807 for --offset.")
		}
		return run(cmd, &logReader{instanceID: instanceID, offset: offset})
	}
}

type logOutput struct {
	stderrMu sync.Mutex
	output.Writer
	jsonArrayStarted   bool
	remainingJSONBytes int
	stderrNeedsNewline bool
}

type logContinuation struct {
	LastOffset int64 `json:"lastOffset,string"`
	NextOffset int64 `json:"nextOffset,string"`
}

func printAvailableLogs(
	cmd *cobra.Command,
	session runSession,
	reader *logReader,
) error {
	ctx := cmd.Context()
	writer := session.logs
	startOffset := reader.offset
	readErr := reader.read(ctx, writer)
	if finishErr := writer.finish(ctx, readErr); finishErr != nil {
		if !reader.finished {
			session.Output.ErrorNextOffset = &reader.offset
		}
		return finishErr
	}
	var continuation *logContinuation
	if !reader.finished && reader.offset > startOffset {
		continuation = &logContinuation{LastOffset: reader.offset - 1, NextOffset: reader.offset}
	}
	return writer.writeSummary(continuation)
}

type logReader struct {
	polling            *jobs.Polling
	profile            string
	client             api.LakehouseClient
	instanceID         string
	offset             int64
	finished           bool
	follow             bool
	needsResumeCommand bool
	runFailed          atomic.Bool // Set by the status poller. Only affects waiting after an empty batch.
}

func (reader *logReader) read(ctx context.Context, writer *logOutput) error {
	for !reader.finished {
		batch, err := reader.nextBatch(ctx)
		if err != nil {
			return err
		}
		if err := writer.writeRecords(ctx, batch.Records); err != nil {
			return err
		}
		// The API supplies one offset per batch. Only advance after all its records are written.
		if len(batch.Records) > 0 && batch.LastOffset < math.MaxInt64 {
			reader.offset = batch.LastOffset + 1
		}
		reader.finished = batch.Finished
		if len(batch.Records) == 0 {
			break
		}
	}
	return context.Cause(ctx)
}

func (reader *logReader) nextBatch(ctx context.Context) (api.JobLogBatch, error) {
	read := func() (api.JobLogBatch, error) {
		return readLogBatch(ctx, reader.client, reader.instanceID, reader.offset)
	}
	// A nonempty batch returns to read immediately and resets the idle delay.
	interval := jobs.RunPollInterval
	for {
		batch, err := jobs.RetryRead(ctx, reader.polling, read)
		if err != nil || !reader.follow || batch.Finished || len(batch.Records) != 0 || reader.runFailed.Load() {
			return batch, err
		}
		if err := jobs.WaitForNextRead(ctx, interval); err != nil {
			return api.JobLogBatch{}, err
		}
		interval = min(2*interval, 12*time.Second)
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
	requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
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
		_, err := output.WriteContext(ctx, writer.Out, record.Content)
		return err
	}
	writer.stderrMu.Lock()
	defer writer.stderrMu.Unlock()
	return writer.writeStderr(ctx, record.Content)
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
	bytesWritten, err := output.WriteContext(ctx, writer.Out, entry.Bytes())
	if _, pending := errors.AsType[*output.PendingWrite](err); bytesWritten > 0 || pending {
		writer.jsonArrayStarted = true
		// Earlier chunks may already be on stdout. Only the missing bytes
		// of this record can be confirmed by the pending write.
		writer.remainingJSONBytes = entry.Len() - bytesWritten
	}
	return err
}

const logCleanupTimeout = 100 * time.Millisecond

func (writer *logOutput) finish(ctx context.Context, readErr error) error {
	if readErr == nil {
		if writer.Format == "json" {
			return writer.finishJSONArray(ctx)
		}
		return nil
	}
	// Best effort only. Preserve the read error even if the final write fails.
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), logCleanupTimeout)
	defer cancel()
	if writer.stderrNeedsNewline {
		_, _ = output.WriteContext(closing, writer.Err, []byte("\n"))
	}
	if writer.canCloseInterruptedJSON(closing, readErr) {
		_, _ = writer.closeJSONArray(closing)
	}
	return readErr
}

func (writer *logOutput) canCloseInterruptedJSON(ctx context.Context, readErr error) bool {
	if writer.Format != "json" {
		return false
	}
	if pending, ok := errors.AsType[*output.PendingWrite](readErr); ok {
		result := pending.Wait(ctx)
		return result != nil && result.Err == nil && result.BytesWritten > 0 && result.BytesWritten == writer.remainingJSONBytes
	}
	// An empty array indicates a successful read with no records.
	return writer.jsonArrayStarted && writer.remainingJSONBytes == 0
}

func (writer *logOutput) finishJSONArray(ctx context.Context) error {
	written, err := writer.closeJSONArray(ctx)
	if err == nil || written != 0 || !errors.Is(err, context.Cause(ctx)) {
		return err
	}
	// Cancellation raced with the last write. Never send a second closing bracket
	// while the first one can still reach stdout.
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), logCleanupTimeout)
	defer cancel()
	if pending, ok := errors.AsType[*output.PendingWrite](err); ok {
		pending.Wait(closing)
	} else {
		_, _ = writer.closeJSONArray(closing)
	}
	return err
}

func (writer *logOutput) closeJSONArray(ctx context.Context) (int, error) {
	closing := "[]\n"
	if writer.jsonArrayStarted {
		closing = "\n]\n"
	}
	return output.WriteContext(ctx, writer.Out, []byte(closing))
}

func (writer *logOutput) writeSummary(continuation *logContinuation) error {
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
