package jobinstance

import (
	"context"
	"encoding/json"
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
	logs := &logOutput{Writer: *session.Output, files: files}
	logs.Err = cmd.ErrOrStderr()
	if files != nil {
		logs.notice(cmd.Context(), "Log directory: "+files.dir)
		if files.err != nil {
			_ = files.close()
			return runSession{Session: session}, files.failure()
		}
	}
	return runSession{Session: session, polling: jobs.NewRunPolling(logs.notice), logs: logs}, nil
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

func (writer *logOutput) closeFiles() error {
	err := writer.files.close()
	writer.files = nil
	return err
}

// Retry notices and the program's stderr can come from different goroutines.
func (writer *logOutput) notice(ctx context.Context, message string) {
	writer.files.message(message)
	if writer.Format != "text" {
		return
	}
	_ = writer.writeStderr(ctx, []byte(message+"\n"))
}

func (writer *logOutput) writeStderr(ctx context.Context, data []byte) error {
	writer.stderrMu.Lock()
	defer writer.stderrMu.Unlock()
	_, err := output.WriteContext(ctx, writer.Err, data)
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
