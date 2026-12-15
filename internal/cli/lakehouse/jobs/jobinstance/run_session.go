package jobinstance

import (
	"context"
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
	parent := cmd.Context()
	auth, cancel := context.WithTimeout(parent, requestTimeout)
	defer cancel()
	cmd.SetContext(auth)
	defer cmd.SetContext(parent)
	session, err := open(cmd)
	if err != nil {
		return runSession{Session: session}, err
	}
	session.Client.OperationRequestTimeout = requestTimeout
	logs := &logOutput{Writer: *session.Output}
	logs.Err = cmd.ErrOrStderr()
	return runSession{Session: session, polling: jobs.NewRunPolling(logs.notice), logs: logs}, nil
}

// Retry notices and the program's stderr can come from different goroutines.
func (writer *logOutput) notice(ctx context.Context, message string) {
	if writer.Format != "text" {
		return
	}
	writer.stderrMu.Lock()
	defer writer.stderrMu.Unlock()
	if writer.stderrNeedsNewline {
		message = "\n" + message
	}
	_ = writer.writeStderr(ctx, []byte(message+"\n"))
}

func (writer *logOutput) writeStderr(ctx context.Context, data []byte) error {
	_, err := output.WriteContext(ctx, writer.Err, data)
	if err == nil && len(data) > 0 {
		writer.stderrNeedsNewline = data[len(data)-1] != '\n'
	}
	return err
}
