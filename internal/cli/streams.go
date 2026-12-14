package cli

import (
	"context"
	"errors"
	"io"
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
	bytesWritten, err := stream.writeToDestination(ctx, data)
	if bytesWritten != len(data) && err == nil {
		err = io.ErrShortWrite
	}
	if cause := context.Cause(ctx); bytesWritten == 0 && cause != nil && errors.Is(err, cause) {
		// A caller with another context can still finish writing an intact prefix.
		return bytesWritten, err
	}
	stream.err = err
	return bytesWritten, err
}

func (stream *commandStream) writeToDestination(ctx context.Context, data []byte) (int, error) {
	if writer, ok := stream.dest.(interface {
		WriteContext(context.Context, []byte) (int, error)
	}); ok {
		return writer.WriteContext(ctx, data)
	}
	return stream.dest.Write(data)
}
