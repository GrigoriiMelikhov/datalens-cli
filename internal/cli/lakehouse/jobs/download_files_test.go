package jobs

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestWriteJobDownloadKeepsVerifiedFileAfterCancellation(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const contents = "complete"
	source := io.MultiReader(strings.NewReader(contents), jobDownloadTestReader(func([]byte) (int, error) {
		cancel()
		return 0, io.EOF
	}))
	transfer := jobFileTransfer{
		relativePath: "file.txt",
		sizeBytes:    int64(len(contents)),
		sha256:       fmt.Sprintf("%x", sha256.Sum256([]byte(contents))),
	}

	if err := writeJobDownload(ctx, root, transfer, source); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, transfer.relativePath))
	if err != nil || string(data) != contents {
		t.Fatalf("completed file contents = %q, err = %v", data, err)
	}
}

func TestWriteJobDownloadPreservesCancellationWhenCleanupFails(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			source := jobDownloadTestReader(func([]byte) (int, error) {
				cancel(cause)
				if err := root.Close(); err != nil {
					t.Fatal(err)
				}
				return 0, cause
			})
			transfer := jobFileTransfer{relativePath: "file.txt", sizeBytes: 1}
			if err := writeJobDownload(ctx, root, transfer, source); !errors.Is(err, cause) {
				t.Fatalf("download error = %v, want %v", err, cause)
			}
		})
	}
}

func TestCopyAndVerifyJobFileDistinguishesReadAndWriteErrors(t *testing.T) {
	transfer := jobFileTransfer{sizeBytes: 1}
	readErr := copyAndVerifyJobFile(io.Discard, iotest.ErrReader(errors.New("private URL")), transfer)
	if readErr == nil || readErr.Error() != "cannot read the file from Object Storage" {
		t.Fatalf("read error = %v", readErr)
	}

	diskFull := errors.New("disk full")
	destination := jobDownloadTestWriter(func([]byte) (int, error) {
		return 0, &os.PathError{Op: "write", Path: "file.txt", Err: diskFull}
	})
	writeErr := copyAndVerifyJobFile(destination, strings.NewReader("a"), transfer)
	if !errors.Is(writeErr, diskFull) || !strings.Contains(writeErr.Error(), "cannot write the file: disk full") {
		t.Fatalf("write error = %v", writeErr)
	}
}

type jobDownloadTestReader func([]byte) (int, error)

func (reader jobDownloadTestReader) Read(buffer []byte) (int, error) {
	return reader(buffer)
}

type jobDownloadTestWriter func([]byte) (int, error)

func (writer jobDownloadTestWriter) Write(buffer []byte) (int, error) {
	return writer(buffer)
}
