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
	logs := newLogOutput(cmd, session, files)
	notice := logs.notice
	if cmd.Name() == "logs" {
		notice = logs.standaloneRetryNotice
	}
	return runSession{Session: session, polling: jobs.NewRunPolling(notice), logs: logs}, nil
}

func (writer *logOutput) reportDirectory(ctx context.Context) error {
	if writer.files == nil {
		return nil
	}
	return writer.notice(ctx, "Log directory: "+writer.files.dir)
}

// Standalone logs can still deliver records when a retry notice cannot reach
// stderr. Bypass the command stream's sticky error for this notice only.
func (writer *logOutput) standaloneRetryNotice(ctx context.Context, message string) error {
	if err := writer.files.message(message); err != nil {
		return err
	}
	if writer.Format == "text" {
		_ = writer.writeText(ctx, streamDestination(writer.Err), []byte(message+"\n"))
	}
	return context.Cause(ctx)
}

func streamDestination(stream io.Writer) io.Writer {
	if wrapped, ok := stream.(interface{ Unwrap() io.Writer }); ok {
		return wrapped.Unwrap()
	}
	return stream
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
	session lakehouse.Session,
	files *logFiles,
) *logOutput {
	out := session.Output
	logs := &logOutput{Writer: *out, files: files, noticeStream: out.Out}
	logs.Err = cmd.ErrOrStderr()
	logs.terminal = logTerminal{
		stdout: isTerminal(logs.Out),
		stderr: isTerminal(logs.Err),
		color:  session.Client.LookupEnv("NO_COLOR") == "" && session.Client.LookupEnv("TERM") != "dumb",
	}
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
