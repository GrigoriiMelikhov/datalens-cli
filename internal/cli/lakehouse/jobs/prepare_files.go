package jobs

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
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

var errJobFileTooLarge = errors.New("the prepared file must be smaller than 5 GiB")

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
		preparedFiles.dir = ""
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
	if err := files.ensureSnapshotDir(); err != nil {
		return nil, err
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

func (files *preparedJobFiles) ensureSnapshotDir() error {
	if files.dir != "" {
		return nil
	}
	dir, err := os.MkdirTemp("", "datalens-job-")
	if err != nil {
		return &output.Error{Code: "JOB_FILE_PREPARATION_FAILED", Message: "Cannot create a temporary directory for Job files.", ExitCode: 1}
	}
	files.dir = dir
	return nil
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
		if err := preparedFiles.addSnapshot(file); err != nil {
			return nil, err
		}
	}
	return metadata, nil
}

func (files *preparedJobFiles) addSnapshot(file preparedJobFile) error {
	if files.size+file.SizeBytes > maxJobFilesSize {
		return &output.Error{Code: "JOB_FILES_TOO_LARGE", Message: "Unique Job file content must fit within 10 GiB.", ExitCode: 2}
	}
	files.size += file.SizeBytes
	files.byHash[file.SHA256] = file
	return nil
}

func snapshotJobFile(
	ctx context.Context,
	root *os.Root,
	snapshotDir string,
	path string,
	module bool,
) (preparedJobFile, error) {
	if isInvalidJobFilePath(path) {
		return preparedJobFile{}, fmt.Errorf("expected a path relative to the YAML directory")
	}
	sourcePath, info, err := resolveJobFileSource(root, path)
	if err != nil {
		return preparedJobFile{}, err
	}
	if isUnsupportedJobFileType(info, module) {
		return preparedJobFile{}, fmt.Errorf("expected a regular file or, for a local module, a directory")
	}
	if isOversizedJobFile(info) {
		return preparedJobFile{}, errJobFileTooLarge
	}
	file, err := os.CreateTemp(snapshotDir, "file-")
	if err != nil {
		return preparedJobFile{}, err
	}
	defer file.Close()

	hash := sha256.New()
	writer := &jobFileWriter{ctx: ctx, target: io.MultiWriter(file, hash)}
	if needsModuleZip(sourcePath, info, module) {
		err = writeModuleZip(root, sourcePath, snapshotDir, info.IsDir(), writer)
	} else {
		err = copyJobFile(root, sourcePath, writer)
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

func resolveJobFileSource(root *os.Root, path string) (string, fs.FileInfo, error) {
	info, err := root.Stat(path)
	if !os.IsNotExist(err) {
		return path, info, err
	}
	// Download saves relative Windows paths using local separators.
	localPath := strings.ReplaceAll(path, "\\", string(filepath.Separator))
	if localPath == path || isInvalidJobFilePath(localPath) || strings.ContainsRune(localPath, ':') {
		return path, info, err
	}
	info, err = root.Stat(localPath)
	return localPath, info, err
}

func isInvalidJobFilePath(path string) bool {
	return strings.TrimSpace(path) == "" || !filepath.IsLocal(path)
}

func isUnsupportedJobFileType(info fs.FileInfo, module bool) bool {
	return !info.Mode().IsRegular() && !(module && info.IsDir())
}

func isOversizedJobFile(info fs.FileInfo) bool {
	return info.Mode().IsRegular() && info.Size() > maxJobFileSize
}

func needsModuleZip(
	path string,
	info fs.FileInfo,
	module bool,
) bool {
	return module && (info.IsDir() || !strings.EqualFold(filepath.Ext(path), ".zip"))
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
		return 0, errJobFileTooLarge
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
	if isOversizedJobFile(info) {
		return fmt.Errorf("%q: %w", name, errJobFileTooLarge)
	}
	_, err = io.Copy(writer, file)
	return err
}

func writeModuleZip(
	root *os.Root,
	modulePath string,
	snapshotDir string,
	directory bool,
	target io.Writer,
) error {
	archive := zip.NewWriter(target)
	var err error
	if directory {
		err = addModuleDirectoryToZip(root, modulePath, snapshotDir, archive)
	} else {
		err = addModuleFileToZip(root, modulePath, filepath.Base(modulePath), archive)
	}
	if err != nil {
		return err
	}
	return archive.Close()
}

func addModuleDirectoryToZip(
	root *os.Root,
	modulePath string,
	snapshotDir string,
	archive *zip.Writer,
) error {
	moduleRoot, err := root.OpenRoot(modulePath)
	if err != nil {
		return err
	}
	defer moduleRoot.Close()
	snapshotInfo, err := os.Stat(snapshotDir)
	if err != nil {
		return err
	}

	// Use the declaration to name ZIP entries. A module named "." uses the archive root.
	moduleName := filepath.Base(filepath.Clean(modulePath))
	return fs.WalkDir(moduleRoot.FS(), ".", func(relativePath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return skipJobSnapshotDirectory(entry, snapshotInfo)
		}
		entryName := path.Join(moduleName, relativePath)
		if !entry.Type().IsRegular() {
			return fmt.Errorf("non-regular module entry %q", entryName)
		}
		return addModuleFileToZip(moduleRoot, filepath.FromSlash(relativePath), entryName, archive)
	})
}

func skipJobSnapshotDirectory(entry fs.DirEntry, snapshotInfo fs.FileInfo) error {
	if entry.Name() != snapshotInfo.Name() {
		return nil
	}
	info, err := entry.Info()
	if err != nil {
		return err
	}
	if os.SameFile(info, snapshotInfo) {
		return fs.SkipDir
	}
	return nil
}

func addModuleFileToZip(
	root *os.Root,
	filePath string,
	entryName string,
	archive *zip.Writer,
) error {
	header := &zip.FileHeader{
		Name:     entryName,
		Method:   zip.Deflate,
		Modified: time.Date(1980, time.January, 1, 0, 0, 0, 0, time.UTC),
	}
	header.SetMode(0644)
	writer, err := archive.CreateHeader(header)
	if err != nil {
		return err
	}
	return copyJobFile(root, filePath, writer)
}
