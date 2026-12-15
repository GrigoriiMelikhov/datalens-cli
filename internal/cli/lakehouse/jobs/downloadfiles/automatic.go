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
)

const automaticDownloadLimit int64 = 1 << 30
const automaticDownloadIdleTimeout = 30 * time.Second

type RunDownloads struct {
	Files    []string `json:"files,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

type automaticDownloader struct {
	root               *os.Root
	client             *http.Client
	remaining          int64
	expansionRemaining int64
	results            *RunDownloads
}

// Automatic downloads are best effort. A failed transfer must not prevent
// other outputs from being saved or change the program's exit status.
func (result *RunDownloads) Save(
	ctx context.Context,
	transport http.RoundTripper,
	links []api.JobFileDownloadLink,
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
	if !transfer.allowedDestination(downloads.root) {
		downloads.results.warn(file, "destination is unsafe or conflicts with an existing directory or archive")
		return
	}
	if !downloads.reserve(transfer) {
		downloads.results.warn(file, "1 GiB automatic download limit exceeded")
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

// Unlike an explicit download, this runs in the caller's current directory.
// Do not populate hidden configuration directories or follow local symlinks.
func (transfer jobFileTransfer) allowedDestination(root *os.Root) bool {
	name := transfer.relativePath
	if hiddenPath(name) {
		return false
	}
	for path := filepath.Dir(name); path != "."; path = filepath.Dir(path) {
		info, err := root.Lstat(path)
		if (err == nil && !info.IsDir()) || (err != nil && !os.IsNotExist(err)) {
			return false
		}
	}
	info, err := root.Lstat(name)
	return os.IsNotExist(err) || (err == nil && !transfer.unpack && info.Mode().IsRegular())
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
	if errors.Is(err, errDownloadIdle) {
		downloads.results.warn(file, "no data from Object Storage for "+automaticDownloadIdleTimeout.String())
		return
	}
	if err != nil {
		downloads.results.warn(file, "transfer, verification or extraction failed")
		return
	}
	for _, name := range paths {
		downloads.results.Files = append(downloads.results.Files, filepath.ToSlash(name))
	}
}

// Keep the destination intact until the download and any extraction succeed.
// A sibling staging directory keeps publication on the same filesystem.
func (downloads *automaticDownloader) saveStaged(ctx context.Context, transfer jobFileTransfer) ([]string, error) {
	dir := filepath.Dir(transfer.relativePath)
	parent, err := downloads.destinationParent(dir)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	transfer.relativePath = filepath.Base(transfer.relativePath)
	paths, err := downloads.downloadAndPublish(ctx, parent, transfer)
	if err != nil {
		return nil, err
	}
	for index, path := range paths {
		paths[index] = filepath.Join(dir, path)
	}
	return paths, nil
}

func (downloads *automaticDownloader) destinationParent(dir string) (*os.Root, error) {
	if err := downloads.root.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	return downloads.root.OpenRoot(dir)
}

func (downloads *automaticDownloader) downloadAndPublish(
	ctx context.Context,
	parent *os.Root,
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
	return paths, transfer.publish(parent, temp)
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
	name := transfer.relativePath
	source := filepath.Join(temp, name)
	if !transfer.allowedDestination(parent) {
		return os.ErrExist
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
