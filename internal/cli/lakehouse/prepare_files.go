package lakehouse

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

const (
	maxJobFileSize  = 5<<30 - 1
	maxJobFilesSize = 10 << 30
)

type preparedJobFile struct {
	api.JobFileMetadata
	filename string
}

type preparedJobFiles struct {
	metadata api.JobFilesMetadata
	byHash   map[string]preparedJobFile
	dir      string
	size     int64
}

func (preparedFiles *preparedJobFiles) close() {
	if preparedFiles.dir != "" {
		_ = os.RemoveAll(preparedFiles.dir)
	}
}

func prepareJobFiles(
	ctx context.Context,
	rootPath string,
	declarations api.JobFileDeclarations,
) (*preparedJobFiles, error) {
	files := &preparedJobFiles{byHash: make(map[string]preparedJobFile)}
	if declarations.IsEmpty() {
		return files, nil
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, &output.Error{Code: "JOB_FILE_INVALID", Message: "Cannot open the YAML configuration directory.", ExitCode: 2}
	}
	defer root.Close()
	files.dir, err = os.MkdirTemp("", "datalens-job-")
	if err != nil {
		return nil, &output.Error{Code: "JOB_FILE_PREPARATION_FAILED", Message: "Cannot create a temporary directory for Job files.", ExitCode: 1}
	}
	files.metadata.InputFiles, err = files.prepare(ctx, root, declarations.InputFiles, false)
	if err == nil {
		files.metadata.LocalModules, err = files.prepare(ctx, root, declarations.LocalModules, true)
	}
	if err != nil {
		files.close()
		return nil, err
	}
	return files, nil
}

func (preparedFiles *preparedJobFiles) prepare(
	ctx context.Context,
	root *os.Root,
	declarations []api.FileDeclaration,
	module bool,
) ([]api.JobFileMetadata, error) {
	metadata := make([]api.JobFileMetadata, 0, len(declarations))
	seen := make(map[string]struct{}, len(declarations))
	for _, decl := range declarations {
		if _, ok := seen[decl.Path]; ok {
			continue
		}
		seen[decl.Path] = struct{}{}
		file, err := snapshotJobFile(ctx, root, preparedFiles.dir, decl.Path, module)
		if err != nil {
			return nil, &output.Error{
				Code: "JOB_FILE_INVALID", Message: fmt.Sprintf("Cannot prepare Job file %q: %v.", decl.Path, err), ExitCode: 2,
			}
		}
		metadata = append(metadata, file.JobFileMetadata)
		if _, ok := preparedFiles.byHash[file.SHA256]; ok {
			_ = os.Remove(file.filename)
			continue
		}
		preparedFiles.size += file.SizeBytes
		if preparedFiles.size > maxJobFilesSize {
			return nil, &output.Error{Code: "JOB_FILES_TOO_LARGE", Message: "Unique Job file content must fit within 10 GiB.", ExitCode: 2}
		}
		preparedFiles.byHash[file.SHA256] = file
	}
	return metadata, nil
}

func snapshotJobFile(
	ctx context.Context,
	root *os.Root,
	dir string,
	path string,
	module bool,
) (preparedJobFile, error) {
	if strings.TrimSpace(path) == "" || !filepath.IsLocal(path) {
		return preparedJobFile{}, fmt.Errorf("expected a path relative to the YAML directory")
	}
	name := filepath.Clean(path)
	info, err := root.Stat(name)
	if err != nil {
		return preparedJobFile{}, err
	}
	if !info.Mode().IsRegular() && !(module && info.IsDir()) {
		return preparedJobFile{}, fmt.Errorf("expected a regular file or, for a local module, a directory")
	}
	file, err := os.CreateTemp(dir, "file-")
	if err != nil {
		return preparedJobFile{}, err
	}
	defer file.Close()

	hash := sha256.New()
	writer := &jobFileWriter{ctx: ctx, target: io.MultiWriter(file, hash)}
	if module && (info.IsDir() || !strings.EqualFold(filepath.Ext(name), ".zip")) {
		err = writeModuleZip(root, name, writer)
	} else {
		err = copyJobFile(root, name, writer)
	}
	if err != nil {
		return preparedJobFile{}, err
	}
	if err := file.Close(); err != nil {
		return preparedJobFile{}, err
	}
	return preparedJobFile{
		JobFileMetadata: api.JobFileMetadata{Path: path, SHA256: hex.EncodeToString(hash.Sum(nil)), SizeBytes: writer.size},
		filename:        file.Name(),
	}, nil
}

type jobFileWriter struct {
	ctx    context.Context
	target io.Writer
	size   int64
}

func (w *jobFileWriter) Write(data []byte) (int, error) {
	if err := context.Cause(w.ctx); err != nil {
		return 0, err
	}
	if w.size+int64(len(data)) > maxJobFileSize {
		return 0, fmt.Errorf("the prepared file must be smaller than 5 GiB")
	}
	n, err := w.target.Write(data)
	w.size += int64(n)
	return n, err
}

func copyJobFile(root *os.Root, name string, writer io.Writer) error {
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q is not a regular file", name)
	}
	_, err = io.Copy(writer, file)
	return err
}

func writeModuleZip(root *os.Root, name string, target io.Writer) error {
	archive := zip.NewWriter(target)
	err := fs.WalkDir(root.FS(), filepath.ToSlash(name), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("non-regular module entry %q", path)
		}
		relative, err := filepath.Rel(name, filepath.FromSlash(path))
		if err != nil {
			return err
		}
		moduleName := filepath.Base(name)
		if name == "." {
			moduleName = filepath.Base(root.Name())
		}
		header := &zip.FileHeader{
			Name: filepath.ToSlash(filepath.Join(moduleName, relative)), Method: zip.Store,
			Modified: time.Date(1980, time.January, 1, 0, 0, 0, 0, time.UTC),
		}
		header.SetMode(0644)
		writer, err := archive.CreateHeader(header)
		if err != nil {
			return err
		}
		return copyJobFile(root, filepath.FromSlash(path), writer)
	})
	if err != nil {
		return err
	}
	return archive.Close()
}
