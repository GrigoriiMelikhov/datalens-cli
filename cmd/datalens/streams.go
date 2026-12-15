package main

import (
	"context"
	"os"

	"github.com/datalens-tech/datalens-cli/internal/output"
)

type processWriter struct {
	*os.File
}

func (w processWriter) WriteContext(ctx context.Context, data []byte) (int, error) {
	// An inherited pipe can block until process exit, so a pending write must own its bytes.
	buf := make([]byte, min(len(data), 64<<10))
	var written int
	for written < len(data) {
		if err := context.Cause(ctx); err != nil {
			return written, err
		}
		chunkSize := copy(buf, data[written:])
		bytesWritten, err := w.writeChunk(ctx, buf[:chunkSize])
		written += bytesWritten
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func (w processWriter) writeChunk(ctx context.Context, data []byte) (int, error) {
	done := make(chan struct{})
	var result output.WriteResult
	go func() {
		defer close(done)
		result.BytesWritten, result.Err = w.File.Write(data)
	}()
	select {
	case <-done:
		return result.BytesWritten, result.Err
	case <-ctx.Done():
		return 0, &output.PendingWrite{Cause: context.Cause(ctx), Done: done, Result: &result}
	}
}
