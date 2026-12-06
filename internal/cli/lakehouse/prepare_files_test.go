package lakehouse

import (
	"archive/zip"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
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
