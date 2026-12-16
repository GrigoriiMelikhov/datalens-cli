package downloadfiles

import (
	"archive/zip"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

const automaticDownloadLimit int64 = 1 << 30
const automaticDownloadIdleTimeout = 30 * time.Second

var (
	errAlreadySaved      = errors.New("another output was already saved to this path")
	errUnsafeDestination = errors.New("destination is unsafe or conflicts with an existing directory or archive")
	errActiveOutput      = errors.New("destination is an active log file or redirected output")
)

type RunDownloads struct {
	output.DownloadSummary
}

type automaticDownloader struct {
	root               *os.Root
	client             *http.Client
	remaining          int64
	expansionRemaining int64
	results            *RunDownloads
	saved              map[string]bool
	isActiveOutput     func(os.FileInfo) bool
}

// Automatic downloads are best effort. A failed transfer must not prevent
// other outputs from being saved or change the program's exit status.
func (result *RunDownloads) Save(
	ctx context.Context,
	transport http.RoundTripper,
	links []api.JobFileDownloadLink,
	isActiveOutput func(os.FileInfo) bool,
) {
	if len(links) == 0 {
		return
	}
	root, err := os.OpenRoot(".")
	if err != nil {
		result.Warnings = append(result.Warnings, "Cannot open the working directory for downloads.")
		return
	}
	defer root.Close()
	slices.SortStableFunc(links, func(a, b api.JobFileDownloadLink) int {
		return cmp.Compare(a.File.SizeBytes, b.File.SizeBytes)
	})
	downloads := automaticDownloader{
		saved: make(map[string]bool), isActiveOutput: isActiveOutput,
		root: root, client: lakehouse.NewObjectStorageClient(transport),
		remaining: automaticDownloadLimit, expansionRemaining: automaticDownloadLimit, results: result,
	}
	for _, link := range links {
		if ctx.Err() != nil {
			return
		}
		downloads.saveOne(ctx, link)
	}
}

func (downloads *automaticDownloader) saveOne(ctx context.Context, link api.JobFileDownloadLink) {
	file := link.File
	if !validAutomaticFile(file) {
		downloads.results.warn(file, "invalid file metadata")
		return
	}
	transfer, ok := automaticTransfer(link)
	if !ok {
		downloads.results.warn(file, "invalid or unavailable download")
		return
	}
	if err := downloads.prepareTransfer(transfer); err != nil {
		downloads.results.warn(file, err.Error())
		return
	}
	downloads.saveTransfer(ctx, file, transfer)
}

func validAutomaticFile(file api.JobFile) bool {
	digest, err := hex.DecodeString(file.SHA256)
	return err == nil && len(digest) == sha256.Size && file.SizeBytes >= 0 &&
		strings.TrimSpace(file.FileDescriptor.Path) != "" && file.SupportsDownloadCompression()
}

func automaticTransfer(link api.JobFileDownloadLink) (jobFileTransfer, bool) {
	// An archive represents the declared output directory. Keep its original
	// name instead of generating a .zip destination as download-files does.
	unpack := link.File.CompressionType == "ZIP"
	link.File.CompressionType = "NONE"
	candidate, err := JobInstance.jobFileCandidate(link)
	if err != nil || candidate.signedURL == nil {
		return jobFileTransfer{}, false
	}
	return jobFileTransfer{
		relativePath: candidate.preferredPath, signedURL: candidate.signedURL,
		sizeBytes: link.File.SizeBytes, sha256: link.File.SHA256, unpack: unpack,
		idleTimeout: automaticDownloadIdleTimeout,
	}, true
}

func (downloads *automaticDownloader) prepareTransfer(transfer jobFileTransfer) error {
	if downloads.saved[strings.ToLower(transfer.relativePath)] {
		return errAlreadySaved
	}
	if err := downloads.checkDestination(downloads.root, transfer); err != nil {
		return err
	}
	if !downloads.reserve(transfer) {
		return errors.New("1 GiB automatic download limit exceeded")
	}
	return nil
}

// Unlike an explicit download, this runs in the caller's current directory.
// Do not populate hidden configuration directories or follow local symlinks.
func (downloads *automaticDownloader) checkDestination(root *os.Root, transfer jobFileTransfer) error {
	name := transfer.relativePath
	if hiddenPath(name) || !safeParents(root, name) {
		return errUnsafeDestination
	}
	info, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || transfer.unpack || !info.Mode().IsRegular() {
		return errUnsafeDestination
	}
	if downloads.isActiveOutput(info) {
		return errActiveOutput
	}
	return nil
}

func safeParents(root *os.Root, name string) bool {
	for path := filepath.Dir(name); path != "."; path = filepath.Dir(path) {
		info, err := root.Lstat(path)
		if (err == nil && !info.IsDir()) || (err != nil && !os.IsNotExist(err)) {
			return false
		}
	}
	return true
}

func hiddenPath(name string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(name), "/") {
		if strings.HasPrefix(part, ".") {
			return true
		}
	}
	return false
}

// Reserve only for transfers that will be attempted. A failed transfer
// can already have received the full response, so keep its reservation.
func (downloads *automaticDownloader) reserve(transfer jobFileTransfer) bool {
	if transfer.sizeBytes > downloads.remaining || (!transfer.unpack && transfer.sizeBytes > downloads.expansionRemaining) {
		return false
	}
	downloads.remaining -= transfer.sizeBytes
	if !transfer.unpack {
		downloads.expansionRemaining -= transfer.sizeBytes
	}
	return true
}

func (downloads *automaticDownloader) saveTransfer(
	ctx context.Context,
	file api.JobFile,
	transfer jobFileTransfer,
) {
	paths, err := downloads.saveStaged(ctx, transfer)
	if err != nil && ctx.Err() != nil {
		downloads.results.warn(file, "download interrupted")
		return
	}
	if errors.Is(err, errAlreadySaved) || errors.Is(err, errActiveOutput) || errors.Is(err, errUnsafeDestination) {
		downloads.results.warn(file, err.Error())
		return
	}
	if errors.Is(err, errDownloadIdle) {
		downloads.results.warn(file, "no data from Object Storage for "+automaticDownloadIdleTimeout.String())
		return
	}
	if err != nil {
		downloads.results.warn(file, "transfer, verification or extraction failed")
		return
	}
	// Reserve paths only after publication, including files extracted from ZIPs.
	for _, name := range paths {
		key := strings.ToLower(name)
		if !downloads.saved[key] {
			downloads.saved[key] = true
			downloads.results.Files = append(downloads.results.Files, filepath.ToSlash(name))
		}
	}
}

// Stage under the nearest existing parent, on the destination filesystem.
// Missing directories are published with the file only after verification.
func (downloads *automaticDownloader) saveStaged(ctx context.Context, transfer jobFileTransfer) ([]string, error) {
	dir := filepath.Dir(transfer.relativePath)
	for {
		parent, err := downloads.root.OpenRoot(dir)
		if os.IsNotExist(err) && dir != "." {
			dir = filepath.Dir(dir)
			continue
		}
		if err != nil {
			return nil, err
		}
		defer parent.Close()
		transfer.relativePath, err = filepath.Rel(dir, transfer.relativePath)
		if err != nil {
			return nil, err
		}
		return downloads.downloadAndPublish(ctx, parent, dir, transfer)
	}
}

func (downloads *automaticDownloader) downloadAndPublish(
	ctx context.Context,
	parent *os.Root,
	dir string,
	transfer jobFileTransfer,
) ([]string, error) {
	temp := ".datalens-output-" + rand.Text()
	if err := parent.Mkdir(temp, 0700); err != nil {
		return nil, err
	}
	defer parent.RemoveAll(temp)
	paths, err := downloads.stageTransfer(ctx, parent, temp, transfer)
	if err != nil {
		return nil, err
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if err := downloads.resolveStagedPaths(dir, paths); err != nil {
		return nil, err
	}
	if err := downloads.checkDestination(parent, transfer); err != nil {
		return nil, err
	}
	return paths, transfer.publish(parent, temp)
}

// Compare extracted entries with previously published files in the working
// directory, including any parent directories outside the staging area.
func (downloads *automaticDownloader) resolveStagedPaths(dir string, paths []string) error {
	for index, name := range paths {
		fullPath := filepath.Join(dir, name)
		if downloads.saved[strings.ToLower(fullPath)] {
			return errAlreadySaved
		}
		paths[index] = fullPath
	}
	return nil
}

func (downloads *automaticDownloader) stageTransfer(
	ctx context.Context,
	parent *os.Root,
	temp string,
	transfer jobFileTransfer,
) ([]string, error) {
	stage, err := parent.OpenRoot(temp)
	if err != nil {
		return nil, err
	}
	defer stage.Close()
	var restoration *jobRestoration
	if transfer.unpack {
		restoration = &jobRestoration{files: make(map[string]*restoredJobFile), checkArchive: downloads.checkArchive}
	}
	return JobInstance.saveJobDownload(ctx, downloads.client, stage, transfer, restoration)
}

func (transfer jobFileTransfer) publish(parent *os.Root, temp string) error {
	name, _, nested := strings.Cut(transfer.relativePath, string(filepath.Separator))
	source := filepath.Join(temp, name)
	if nested {
		// Never replace a directory created by someone else during the transfer.
		if _, err := parent.Lstat(name); !os.IsNotExist(err) {
			return errUnsafeDestination
		}
		return parent.Rename(source, name)
	}
	if !transfer.unpack {
		return parent.Rename(source, name)
	}
	info, err := parent.Lstat(source)
	if err != nil {
		return err
	}
	// A single-file archive must not replace a file created during extraction.
	if !info.IsDir() {
		return parent.Link(source, name)
	}
	return parent.Rename(source, name)
}

// Bound the expanded data as well as the bytes received from storage.
func (downloads *automaticDownloader) checkArchive(name string, entries []*zip.File) error {
	var size int64
	for _, entry := range entries {
		path, ok := moduleEntryPath(name, entry)
		if !ok || hiddenPath(path) {
			return fmt.Errorf("unsafe archive entry in %q", name)
		}
		if entry.UncompressedSize64 > uint64(downloads.expansionRemaining-size) {
			return fmt.Errorf("expanded archive %q exceeds the download limit", name)
		}
		size += int64(entry.UncompressedSize64)
	}
	downloads.expansionRemaining -= size
	return nil
}

func (result *RunDownloads) warn(file api.JobFile, reason string) {
	result.Warnings = append(result.Warnings, fmt.Sprintf("Skipped %q: %s.", file.FileDescriptor.Path, reason))
}
