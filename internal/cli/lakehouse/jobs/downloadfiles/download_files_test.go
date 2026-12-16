package downloadfiles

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

func TestStagedPathsDetectCaseConflictOnAnyFilesystem(t *testing.T) {
	downloads := automaticDownloader{saved: map[string]bool{filepath.Join("saved", "report", "data"): true}}
	paths := []string{filepath.Join("REPORT", "data")}
	if err := downloads.resolveStagedPaths("saved", paths); !errors.Is(err, errAlreadySaved) {
		t.Fatalf("expected a conflict with saved/report/data, got %v", err)
	}
}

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

	if err := Job.writeJobDownload(ctx, root, transfer, source); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, transfer.relativePath))
	if err != nil || string(data) != contents {
		t.Fatalf("completed file contents = %q, err = %v", data, err)
	}
}

func TestWriteJobDownloadPreservesCancellation(t *testing.T) {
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
			if err := Job.writeJobDownload(ctx, root, transfer, source); !errors.Is(err, cause) {
				t.Fatalf("download error = %v, want %v", err, cause)
			}
		})
	}
}

func TestWriteJobDownloadCleansUpInTheOriginalDirectory(t *testing.T) {
	dir := t.TempDir()
	original, other := filepath.Join(dir, "original"), filepath.Join(dir, "other")
	for _, subdir := range []string{original, other} {
		if err := os.Mkdir(subdir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(dir, "data")
	if err := os.Symlink("original", alias); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	existing := filepath.Join(other, "file.txt")
	if err := os.WriteFile(existing, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	source := jobDownloadTestReader(func([]byte) (int, error) {
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("other", alias); err != nil {
			t.Fatal(err)
		}
		return 0, io.ErrUnexpectedEOF
	})
	transfer := jobFileTransfer{relativePath: filepath.Join("data", "file.txt"), sizeBytes: 1}
	if err := Job.writeJobDownload(t.Context(), root, transfer, source); err == nil {
		t.Fatal("download succeeded after a read error")
	}
	if _, err := os.Stat(filepath.Join(original, "file.txt")); !os.IsNotExist(err) {
		t.Fatalf("incomplete file remains in the original directory: %v", err)
	}
	if data, err := os.ReadFile(existing); err != nil || string(data) != "existing" {
		t.Fatalf("existing file contents = %q, err = %v", data, err)
	}
}

func TestCopyAndVerifyJobFileDistinguishesReadAndWriteErrors(t *testing.T) {
	transfer := jobFileTransfer{sizeBytes: 1}
	readErr := Job.copyAndVerifyJobFile(io.Discard, iotest.ErrReader(errors.New("private URL")), transfer)
	if readErr == nil || readErr.Error() != "cannot read the file from Object Storage" {
		t.Fatalf("read error = %v", readErr)
	}

	diskFull := errors.New("disk full")
	destination := jobDownloadTestWriter(func([]byte) (int, error) {
		return 0, &os.PathError{Op: "write", Path: "file.txt", Err: diskFull}
	})
	writeErr := Job.copyAndVerifyJobFile(destination, strings.NewReader("a"), transfer)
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
