package downloadfiles

import (
	"archive/zip"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
)

const automaticDownloadLimit int64 = 1 << 30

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
	if file.SizeBytes > downloads.remaining || (file.CompressionType != "ZIP" && file.SizeBytes > downloads.expansionRemaining) {
		downloads.results.warn(file, "1 GiB automatic download limit exceeded")
		return
	}
	downloads.remaining -= file.SizeBytes
	if file.CompressionType != "ZIP" {
		downloads.expansionRemaining -= file.SizeBytes
	}
	transfer, ok := automaticTransfer(link)
	if !ok {
		downloads.results.warn(file, "invalid or unavailable download")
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
	}, true
}

func (downloads *automaticDownloader) saveTransfer(
	ctx context.Context,
	file api.JobFile,
	transfer jobFileTransfer,
) {
	if !automaticDestination(downloads.root, transfer.relativePath) {
		downloads.results.warn(file, "destination already exists or is unsafe")
		return
	}
	var restoration *jobRestoration
	if transfer.unpack {
		restoration = &jobRestoration{files: make(map[string]*restoredJobFile), checkArchive: downloads.checkArchive}
	}
	paths, err := JobInstance.saveJobDownload(ctx, downloads.client, downloads.root, transfer, restoration)
	if err != nil {
		downloads.results.warn(file, "transfer, verification or extraction failed")
		return
	}
	for _, name := range paths {
		downloads.results.Files = append(downloads.results.Files, filepath.ToSlash(name))
	}
}

// Bound the expanded data as well as the bytes received from storage.
func (downloads *automaticDownloader) checkArchive(name string, entries []*zip.File) error {
	var size int64
	for _, entry := range entries {
		path, ok := moduleEntryPath(name, entry)
		if !ok || !automaticDestination(downloads.root, path) {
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

// Unlike an explicit download, this runs in the caller's current directory.
// Do not populate hidden configuration directories or follow local symlinks.
func automaticDestination(root *os.Root, name string) bool {
	parts := strings.Split(filepath.ToSlash(name), "/")
	for _, part := range parts {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	for path := filepath.Dir(name); path != "."; path = filepath.Dir(path) {
		info, err := root.Lstat(path)
		if (err == nil && !info.IsDir()) || (err != nil && !os.IsNotExist(err)) {
			return false
		}
	}
	_, err := root.Lstat(name)
	return os.IsNotExist(err)
}

func (result *RunDownloads) warn(file api.JobFile, reason string) {
	result.Warnings = append(result.Warnings, fmt.Sprintf("Skipped %q: %s.", file.FileDescriptor.Path, reason))
}
