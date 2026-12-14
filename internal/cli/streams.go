package cli

import (
	"context"
	"errors"
	"io"

	"github.com/datalens-tech/datalens-cli/internal/output"
)

type commandStream struct {
	ctx  context.Context
	dest io.Writer
	err  error
}

func (stream *commandStream) Write(data []byte) (int, error) {
	bytesWritten, err := stream.WriteContext(stream.ctx, data)
	stream.err = err
	return bytesWritten, err
}

// WriteContext lets a streaming command apply its deadline to a blocked write.
func (stream *commandStream) WriteContext(ctx context.Context, data []byte) (int, error) {
	if stream.err != nil {
		return 0, stream.err
	}
	bytesWritten, err := output.WriteContext(ctx, stream.dest, data)
	if closedOutputPipe(err) {
		// Expose the same error to commands on Unix and Windows.
		err = errors.Join(io.ErrClosedPipe, err)
	}
	if cause := context.Cause(ctx); bytesWritten == 0 && cause != nil && errors.Is(err, cause) {
		// A caller with another context can still finish writing an intact prefix.
		return bytesWritten, err
	}
	stream.err = err
	return bytesWritten, err
}
