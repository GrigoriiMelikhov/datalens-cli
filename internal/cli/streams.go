package cli

import (
	"context"
	"errors"
	"io"

	"github.com/datalens-tech/datalens-cli/internal/output"
)

type commandStream struct {
	ctx        context.Context
	dest       io.Writer
	err        error
	wroteBytes bool
}

func (stream *commandStream) Unwrap() io.Writer {
	return stream.dest
}

func (stream *commandStream) Write(data []byte) (int, error) {
	bytesWritten, err := stream.WriteContext(stream.ctx, data)
	stream.err = err
	stream.wroteBytes = bytesWritten > 0
	return bytesWritten, err
}

// Never append a second JSON document when the first may still reach stderr.
func (stream *commandStream) interruptedWriteMayHaveOutput(ctx context.Context) bool {
	pending, ok := errors.AsType[*output.PendingWrite](stream.err)
	if !ok {
		return stream.err != nil && stream.wroteBytes
	}
	result := pending.Wait(ctx)
	return stream.wroteBytes || result == nil || result.BytesWritten > 0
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
	if cause := context.Cause(ctx); cause != nil && errors.Is(err, cause) {
		// A pending chunk may finish a multi-chunk record. Let the caller
		// check its result before deciding whether cleanup can write again.
		if _, pending := errors.AsType[*output.PendingWrite](err); bytesWritten == 0 || pending {
			return bytesWritten, err
		}
	}
	stream.err = err
	return bytesWritten, err
}
