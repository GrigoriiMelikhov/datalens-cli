package downloadfiles

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
)

type jobRestoration struct {
	// Automatic downloads also check the whole archive before extracting any entries.
	checkArchive func(string, []*zip.File) error
	mu           sync.Mutex
	files        map[string]*restoredJobFile
}

type restoredJobFile struct {
	path   string
	size   int64
	done   chan struct{}
	digest string
	err    error
}

func (restoration *jobRestoration) writeFile(
	ctx context.Context,
	root *os.Root,
	transfer jobFileTransfer,
	source io.Reader,
) error {
	file, first := restoration.claimFile(transfer)
	if first {
		file.digest, file.err = restoreJobFile(ctx, root, transfer, source)
		close(file.done)
		return file.err
	}
	conflict := Job.jobDownloadFailure(transfer.relativePath, "multiple Job files conflict at this destination")
	if file.path != transfer.relativePath || file.size != transfer.sizeBytes {
		return conflict
	}
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-file.done:
	}
	if file.err != nil {
		return file.err
	}
	if transfer.sha256 != "" && !strings.EqualFold(transfer.sha256, file.digest) {
		return conflict
	}
	transfer.sha256 = file.digest
	if err := Job.copyAndVerifyJobFile(io.Discard, source, transfer); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return conflict
	}
	return nil
}

func (restoration *jobRestoration) claimFile(transfer jobFileTransfer) (*restoredJobFile, bool) {
	restoration.mu.Lock()
	defer restoration.mu.Unlock()
	key := strings.ToLower(transfer.relativePath)
	if file := restoration.files[key]; file != nil {
		return file, false
	}
	file := &restoredJobFile{path: transfer.relativePath, size: transfer.sizeBytes, done: make(chan struct{})}
	restoration.files[key] = file
	return file, true
}

func restoreJobFile(
	ctx context.Context,
	root *os.Root,
	transfer jobFileTransfer,
	source io.Reader,
) (string, error) {
	if err := root.MkdirAll(filepath.Dir(transfer.relativePath), 0755); err != nil {
		return "", Job.jobDownloadFailure(transfer.relativePath, err.Error())
	}
	if transfer.sha256 != "" {
		return transfer.sha256, Job.writeJobDownload(ctx, root, transfer, source)
	}
	hash := sha256.New()
	err := Job.writeJobDownload(ctx, root, transfer, io.TeeReader(source, hash))
	return hex.EncodeToString(hash.Sum(nil)), err
}

func (restoration *jobRestoration) unpackModule(
	ctx context.Context,
	root *os.Root,
	transfer jobFileTransfer,
	source io.Reader,
) ([]string, error) {
	staged, err := os.CreateTemp("", "datalens-job-module-*.zip")
	if err != nil {
		return nil, Job.jobDownloadFailure(transfer.relativePath, "cannot stage the ZIP archive")
	}
	defer os.Remove(staged.Name())
	defer staged.Close()
	if err := Job.copyAndVerifyJobFile(staged, source, transfer); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		return nil, Job.jobDownloadFailure(transfer.relativePath, err.Error())
	}

	archive, err := zip.NewReader(staged, transfer.sizeBytes)
	if err != nil {
		return nil, Job.jobDownloadFailure(transfer.relativePath, "invalid ZIP archive")
	}
	if restoration.checkArchive != nil {
		if err := restoration.checkArchive(transfer.relativePath, archive.File); err != nil {
			return nil, err
		}
	}
	if len(archive.File) == 0 {
		if err := root.MkdirAll(transfer.relativePath, 0755); err != nil {
			return nil, Job.jobDownloadFailure(transfer.relativePath, err.Error())
		}
	}
	files := make([]string, 0, len(archive.File))
	for _, entry := range archive.File {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		name, ok := moduleEntryPath(transfer.relativePath, entry)
		if !ok {
			return nil, Job.jobDownloadFailure(transfer.relativePath, "the ZIP archive contains an unsafe module entry")
		}
		if entry.FileInfo().IsDir() {
			if err := root.MkdirAll(name, 0755); err != nil {
				return nil, Job.jobDownloadFailure(name, err.Error())
			}
			continue
		}
		if err := restoration.restoreModuleEntry(ctx, root, name, entry); err != nil {
			return nil, err
		}
		files = append(files, name)
	}
	return files, nil
}

func moduleEntryPath(modulePath string, entry *zip.File) (string, bool) {
	info := entry.FileInfo()
	if mode := info.Mode().Type(); (mode != 0 && mode != os.ModeDir) || entry.UncompressedSize64 > math.MaxInt64 {
		return "", false
	}
	name := strings.TrimSuffix(entry.Name, "/")
	localName, err := filepath.Localize(name)
	if err != nil || localName == "." || strings.ContainsAny(name, "\\:") || strings.ContainsFunc(name, unicode.IsControl) {
		return "", false
	}
	if modulePath != "." {
		// Create roots the archive at the module's basename, including for a single-file module.
		base := filepath.Base(modulePath)
		if localName != base && !strings.HasPrefix(localName, base+string(filepath.Separator)) {
			return "", false
		}
	}
	return filepath.Join(filepath.Dir(modulePath), localName), true
}

func (restoration *jobRestoration) restoreModuleEntry(
	ctx context.Context,
	root *os.Root,
	name string,
	entry *zip.File,
) error {
	source, err := entry.Open()
	if err != nil {
		return Job.jobDownloadFailure(name, "cannot read the ZIP archive entry")
	}
	defer source.Close()
	transfer := jobFileTransfer{relativePath: name, sizeBytes: int64(entry.UncompressedSize64)}
	return restoration.writeFile(ctx, root, transfer, restoreReader{ctx: ctx, Reader: source})
}

type restoreReader struct {
	ctx context.Context
	io.Reader
}

func (reader restoreReader) Read(buffer []byte) (int, error) {
	if err := context.Cause(reader.ctx); err != nil {
		return 0, err
	}
	return reader.Reader.Read(buffer)
}

func (restoration *jobRestoration) saveConfiguration(
	ctx context.Context,
	root *os.Root,
	yamlConfig string,
) (string, error) {
	digest := sha256.Sum256([]byte(yamlConfig))
	hexDigest := hex.EncodeToString(digest[:])
	name := "job_config.yaml"
	for suffix := 2; ; suffix++ {
		_, err := root.Lstat(name)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", Job.jobDownloadFailure(name, err.Error())
		}
		if file := restoration.files[strings.ToLower(name)]; file != nil && strings.EqualFold(file.digest, hexDigest) {
			return file.path, nil
		}
		name = fmt.Sprintf("job_config-%d.yaml", suffix)
	}
	transfer := jobFileTransfer{relativePath: name, sizeBytes: int64(len(yamlConfig)), sha256: hexDigest}
	if err := Job.writeJobDownload(ctx, root, transfer, strings.NewReader(yamlConfig)); err != nil {
		return "", err
	}
	return name, nil
}
