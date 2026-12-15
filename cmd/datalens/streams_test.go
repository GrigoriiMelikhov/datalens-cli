package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/output"
)

func TestProcessWriterStopsOnFullPipe(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	defer reader.Close()
	release := time.AfterFunc(5*time.Second, func() { reader.Close() })
	defer release.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err = (processWriter{writer}).WriteContext(ctx, bytes.Repeat([]byte("x"), 4<<20))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("write to full pipe: %v", err)
	}
}

const pendingChunkSize = 4 << 20

func TestProcessWriterReportsFailedPendingChunk(t *testing.T) {
	reader, pending := pendingPipeChunk(t)
	reader.Close()
	wait, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if result := pending.Wait(wait); result == nil || result.Err == nil || result.BytesWritten >= pendingChunkSize {
		t.Fatalf("expected a failed pipe write, got %+v", result)
	}
}

func TestProcessWriterReportsCompletedPendingChunk(t *testing.T) {
	reader, pending := pendingPipeChunk(t)
	release := time.AfterFunc(5*time.Second, func() { reader.Close() })
	defer release.Stop()
	if _, err := io.CopyN(io.Discard, reader, pendingChunkSize); err != nil {
		t.Fatal(err)
	}
	wait, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if result := pending.Wait(wait); result == nil || result.Err != nil || result.BytesWritten != pendingChunkSize {
		t.Fatalf("expected a complete chunk, got %+v", result)
	}
}

func TestProcessWriterTransfersLargeOutput(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	want := bytes.Repeat([]byte("some text\n"), 30000)
	n, err := (processWriter{file}).WriteContext(context.Background(), want)
	if err != nil || n != len(want) {
		t.Fatalf("wrote %d bytes, want %d: %v", n, len(want), err)
	}
	got, err := os.ReadFile(file.Name())
	if err != nil || !bytes.Equal(want, got) {
		t.Fatalf("read back %d bytes, want original content: %v", len(got), err)
	}
}

func pendingPipeChunk(t *testing.T) (*os.File, *output.PendingWrite) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writer.Close() })
	t.Cleanup(func() { reader.Close() })

	// The pipe cannot accept the entire write until the reader drains it.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = (processWriter{writer}).writeChunk(ctx, make([]byte, pendingChunkSize))
	pending, ok := errors.AsType[*output.PendingWrite](err)
	if !ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected a pending write after cancellation, got %v", err)
	}
	return reader, pending
}
