package lakehouse

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/datalens-tech/datalens-cli/internal/api"
)

func TestSnapshotJobFileUsesFilesystemPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix symlink resolution for paths containing ..")
	}
	rootPath := t.TempDir()
	for name, contents := range map[string]string{
		"data.csv":      "root data",
		"sub/data.csv":  "nested data",
		"pkg/a.py":      "root package",
		"sub/pkg/a.py":  "nested package",
		"script.py":     "root script",
		"sub/script.py": "nested script",
	} {
		filename := filepath.Join(rootPath, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filename, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(rootPath, "sub", "child"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub/child", filepath.Join(rootPath, "link")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, test := range []struct {
		name     string
		path     string
		zipEntry string
		want     string
	}{
		{name: "input file", path: "link/../data.csv", want: "nested data"},
		{name: "module directory", path: "link/../pkg", zipEntry: "pkg/a.py", want: "nested package"},
		{name: "module file", path: "link/../script.py", zipEntry: "script.py", want: "nested script"},
	} {
		t.Run(test.name, func(t *testing.T) {
			prepared, err := snapshotJobFile(t.Context(), root, t.TempDir(), test.path, test.zipEntry != "")
			if err != nil {
				t.Fatal(err)
			}
			if prepared.Path != test.path {
				t.Errorf("path in metadata = %q, want %q", prepared.Path, test.path)
			}
			if contents := readJobSnapshot(t, prepared.filename, test.zipEntry); contents != test.want {
				t.Errorf("prepared content = %q, want %q", contents, test.want)
			}
		})
	}

	t.Run("symlink outside the root", func(t *testing.T) {
		if err := os.Symlink(t.TempDir(), filepath.Join(rootPath, "outside")); err != nil {
			t.Fatal(err)
		}
		if _, err := snapshotJobFile(t.Context(), root, t.TempDir(), "outside/../data.csv", false); err == nil {
			t.Fatal("accepted a path that follows a symlink outside the YAML directory")
		}
	})
}

func TestSnapshotJobModuleSkipsOnlyItsSnapshotDirectory(t *testing.T) {
	rootPath := filepath.Join(t.TempDir(), "project")
	tempPath := filepath.Join(rootPath, "temp")
	if err := os.MkdirAll(tempPath, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tempPath)
	t.Setenv("TMP", tempPath)
	if err := os.WriteFile(filepath.Join(rootPath, "data.csv"), []byte("input"), 0600); err != nil {
		t.Fatal(err)
	}
	prepared, err := prepareJobFiles(t.Context(), rootPath, api.JobFileDeclarations{
		InputFiles: []api.FileDeclaration{{Path: "data.csv"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.close()
	if filepath.Dir(prepared.dir) != tempPath {
		t.Fatalf("snapshot directory %q is outside the test temp directory %q", prepared.dir, tempPath)
	}

	snapshotName := filepath.Base(prepared.dir)
	otherDir := filepath.Join(rootPath, "other", snapshotName)
	if err := os.MkdirAll(otherDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherDir, "keep.py"), []byte("x = 1"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	module, err := snapshotJobFile(t.Context(), root, prepared.dir, ".", true)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.OpenReader(module.filename)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	var names []string
	for _, entry := range archive.File {
		names = append(names, entry.Name)
	}
	want := []string{"data.csv", "other/" + snapshotName + "/keep.py"}
	if !slices.Equal(names, want) {
		t.Errorf("ZIP entries = %v, want %v", names, want)
	}
}

func TestJobPreparationRejectsOversizeBeforeCopying(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sparse files created by os.Truncate")
	}
	rootPath := t.TempDir()
	const name = "large.csv"
	filename := filepath.Join(rootPath, name)
	if err := os.WriteFile(filename, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filename, maxJobFileSize+1); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	t.Run("direct file", func(t *testing.T) {
		snapshotDir := filepath.Join(t.TempDir(), "missing")
		_, err := snapshotJobFile(t.Context(), root, snapshotDir, name, false)
		if !errors.Is(err, errJobFileTooLarge) {
			t.Fatalf("snapshot error = %v, want the size limit error before creating a copy", err)
		}
	})

	t.Run("module directory member", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		// If preparation starts copying the member, the writer returns a cancellation error.
		archive := zip.NewWriter(&jobFileWriter{ctx: ctx, target: io.Discard})
		err := addModuleDirectoryToZip(root, ".", t.TempDir(), archive)
		if !errors.Is(err, errJobFileTooLarge) {
			t.Fatalf("archive error = %v, want the size limit error before copying the member", err)
		}
	})
}

func readJobSnapshot(t *testing.T, filename, zipEntry string) string {
	t.Helper()
	if zipEntry == "" {
		contents, err := os.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		return string(contents)
	}
	archive, err := zip.OpenReader(filename)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	contents, err := fs.ReadFile(archive, zipEntry)
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}
