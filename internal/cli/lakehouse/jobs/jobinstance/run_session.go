package jobinstance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse/jobs"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

const requestTimeout = 30 * time.Second

type runSession struct {
	lakehouse.Session
	polling *jobs.Polling
	logs    *logOutput
}

func openRunSession(
	cmd *cobra.Command,
	open func(*cobra.Command) (lakehouse.Session, error),
) (runSession, error) {
	session, err := authenticateRun(cmd, open)
	if err != nil {
		return runSession{Session: session}, err
	}
	session.Client.RequestTimeout = requestTimeout
	files, err := openLogFiles(cmd)
	if err != nil {
		return runSession{Session: session}, err
	}
	logs := newLogOutput(cmd, session.Output, files)
	run := runSession{Session: session, polling: jobs.NewRunPolling(logs.notice), logs: logs}
	if files != nil {
		if err := logs.notice(cmd.Context(), "Log directory: "+files.dir); err != nil {
			return run, run.finishRun(err)
		}
	}
	return run, nil
}

func authenticateRun(
	cmd *cobra.Command,
	open func(*cobra.Command) (lakehouse.Session, error),
) (lakehouse.Session, error) {
	parent := cmd.Context()
	auth, cancel := context.WithTimeout(parent, requestTimeout)
	defer cancel()
	cmd.SetContext(auth)
	defer cmd.SetContext(parent)
	return open(cmd)
}

func newLogOutput(
	cmd *cobra.Command,
	out *output.Writer,
	files *logFiles,
) *logOutput {
	logs := &logOutput{Writer: *out, files: files, noticeStream: out.Out}
	logs.Err = cmd.ErrOrStderr()
	// Keep standalone log records and async execution IDs usable in pipelines.
	if cmd.Name() == "logs" || isAsyncExecution(cmd) {
		logs.noticeStream = logs.Err
	}
	return logs
}

// The root command reports the error on stderr. Record it once, even if
// submission failed before the CLI received a JobInstance ID.
func (session runSession) finishRun(runErr error) error {
	if session.logs.files == nil {
		return runErr
	}
	if runErr == nil {
		return session.logs.closeFiles()
	}
	session.logFailure(runErr)
	_ = session.logs.closeFiles()
	return runErr
}

func (session runSession) logFailure(runErr error) {
	// Download warnings are already logged separately, even in JSON mode.
	if warning := session.logs.ErrorWarning; warning != "" {
		_ = session.logs.files.message("Warning: " + warning)
	}
	if failure := session.Output.ExecutionError; failure != nil {
		_ = session.logs.files.message(failure.Error())
	}
	_ = session.logs.files.message(session.Output.FailureMessage(runErr))
	if command := session.Output.ResumeCommand; command != "" {
		_ = session.logs.files.message("Resume with:\n" + command)
	}
}

func (writer *logOutput) closeFiles() error {
	err := writer.files.close()
	writer.files = nil
	return err
}

func (writer *logOutput) notice(ctx context.Context, message string) error {
	if err := writer.files.message(message); err != nil {
		return err
	}
	if writer.Format != "text" {
		return nil
	}
	err := writer.writeText(ctx, writer.noticeStream, []byte(message+"\n"))
	if errors.Is(err, io.ErrClosedPipe) {
		return &output.Error{Code: "OUTPUT_CLOSED", Message: "The output pipe closed while reporting job progress.", ExitCode: 1}
	}
	return err
}

// The status poller and log reader can write to the same stream concurrently.
func (writer *logOutput) writeText(
	ctx context.Context,
	stream io.Writer,
	data []byte,
) error {
	writer.textMu.Lock()
	defer writer.textMu.Unlock()
	_, err := output.WriteContext(ctx, stream, data)
	return err
}

// When the result goes to a file or stdout contains a log array, diagnostics
// are the only document on stderr.
func (writer *logOutput) writeRunDiagnostics() error {
	if writer.Format != "json" || writer.Diagnostics == nil {
		return writer.WriteDiagnostics()
	}
	return json.NewEncoder(writer.Err).Encode(map[string]*output.Diagnostics{"diagnostics": writer.Diagnostics})
}

type runStdout struct {
	ctx context.Context
	out io.Writer
}

func (stream runStdout) Write(data []byte) (int, error) {
	return output.WriteContext(stream.ctx, stream.out, data)
}
