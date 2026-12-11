package downloadfiles

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
)

const maxParallelJobDownloads = 3

type jobFileTransfer struct {
	relativePath string
	renamedFrom  string
	signedURL    *url.URL
	sizeBytes    int64
	sha256       string
	unpack       bool
}

func (resource Resource) saveJobDownloads(
	ctx context.Context,
	transport http.RoundTripper,
	request Request,
	transfers []jobFileTransfer,
) (downloadResult, error) {
	if err := context.Cause(ctx); err != nil {
		return downloadResult{}, err
	}
	outputDir := request.OutputDir
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return downloadResult{}, resource.jobDownloadFailure(outputDir, err.Error())
	}
	root, err := os.OpenRoot(outputDir)
	if err != nil {
		return downloadResult{}, resource.jobDownloadFailure(outputDir, err.Error())
	}
	defer root.Close()

	var restoration *jobRestoration
	if resource == Job {
		restoration = &jobRestoration{files: make(map[string]*restoredJobFile)}
	}
	savedPaths, err := resource.transferJobFiles(ctx, transport, root, transfers, restoration)
	if err != nil {
		return downloadResult{}, err
	}
	result := downloadResult{OutputDir: outputDir, Files: savedPaths}
	if restoration != nil {
		result.ConfigFile, err = restoration.saveConfiguration(ctx, root, request.YAMLConfig)
	}
	return result, err
}

func (resource Resource) transferJobFiles(
	ctx context.Context,
	transport http.RoundTripper,
	root *os.Root,
	transfers []jobFileTransfer,
	restoration *jobRestoration,
) ([]string, error) {
	client := lakehouse.NewObjectStorageClient(transport)
	transferContext, stopTransfers := context.WithCancelCause(ctx)
	defer stopTransfers(nil)
	pendingTransfers := make(chan int, len(transfers))
	for i := range transfers {
		pendingTransfers <- i
	}
	close(pendingTransfers)

	pathsByTransfer := make([][]string, len(transfers))
	var workers sync.WaitGroup
	for range min(maxParallelJobDownloads, len(transfers)) {
		workers.Go(func() {
			for i := range pendingTransfers {
				if transferContext.Err() != nil {
					return
				}
				paths, err := resource.saveJobDownload(transferContext, client, root, transfers[i], restoration)
				if err != nil {
					stopTransfers(err)
					return
				}
				pathsByTransfer[i] = paths
			}
		})
	}
	workers.Wait()
	if err := context.Cause(transferContext); err != nil {
		return nil, err
	}

	savedPaths := make([]string, 0, len(transfers))
	seen := make(map[string]bool)
	for _, paths := range pathsByTransfer {
		for _, name := range paths {
			if !seen[name] {
				savedPaths = append(savedPaths, filepath.ToSlash(name))
				seen[name] = true
			}
		}
	}
	return savedPaths, nil
}

func (resource Resource) saveJobDownload(
	ctx context.Context,
	client *http.Client,
	root *os.Root,
	transfer jobFileTransfer,
	restoration *jobRestoration,
) ([]string, error) {
	if err := root.MkdirAll(filepath.Dir(transfer.relativePath), 0755); err != nil {
		return nil, resource.jobDownloadFailure(transfer.relativePath, err.Error())
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, transfer.signedURL.String(), nil)
	if err != nil {
		return nil, resource.jobDownloadFailure(transfer.relativePath, "cannot build the Object Storage request")
	}
	request.Header.Set("Accept-Encoding", "identity")
	response, err := client.Do(request)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		return nil, resource.jobDownloadFailure(transfer.relativePath, "cannot reach Object Storage")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, resource.jobDownloadFailure(transfer.relativePath, fmt.Sprintf("Object Storage returned HTTP %d", response.StatusCode))
	}
	if transfer.unpack {
		return restoration.unpackModule(ctx, root, transfer, response.Body)
	}
	if restoration != nil {
		err = restoration.writeFile(ctx, root, transfer, response.Body)
	} else {
		err = resource.writeJobDownload(ctx, root, transfer, response.Body)
	}
	if err != nil {
		return nil, err
	}
	return []string{transfer.relativePath}, nil
}

func (resource Resource) writeJobDownload(
	ctx context.Context,
	root *os.Root,
	transfer jobFileTransfer,
	responseBody io.Reader,
) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	relativePath := transfer.relativePath
	// Hold the destination directory open so cleanup uses the same directory as creation.
	parent, err := root.OpenRoot(filepath.Dir(relativePath))
	if err != nil {
		return resource.jobDownloadFailure(relativePath, err.Error())
	}
	defer parent.Close()
	name := filepath.Base(relativePath)
	destinationFile, err := parent.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return resource.jobDownloadFailure(relativePath, err.Error())
	}
	copyErr := resource.copyAndVerifyJobFile(destinationFile, responseBody, transfer)
	closeErr := destinationFile.Close()
	if copyErr == nil && closeErr == nil {
		return nil
	}
	removeErr := parent.Remove(name)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if removeErr != nil {
		return resource.jobDownloadFailure(relativePath, "cannot remove the incomplete file. "+removeErr.Error())
	}
	if copyErr != nil {
		return resource.jobDownloadFailure(relativePath, copyErr.Error())
	}
	return resource.jobDownloadFailure(relativePath, closeErr.Error())
}

func (resource Resource) copyAndVerifyJobFile(destination io.Writer, source io.Reader, transfer jobFileTransfer) error {
	var digest hash.Hash
	if transfer.sha256 != "" {
		digest = sha256.New()
		destination = io.MultiWriter(destination, digest)
	}
	written, err := io.Copy(destination, io.LimitReader(source, transfer.sizeBytes))
	if err != nil {
		var pathError *os.PathError
		if errors.As(err, &pathError) && pathError.Op == "write" {
			return fmt.Errorf("cannot write the file: %w", pathError.Err)
		}
		return errors.New("cannot read the file from Object Storage")
	}
	if written != transfer.sizeBytes {
		return fmt.Errorf("file size does not match the %s file descriptor", resource)
	}
	if _, err := io.CopyN(io.Discard, source, 1); err != io.EOF {
		if err == nil {
			return fmt.Errorf("file size does not match the %s file descriptor", resource)
		}
		return errors.New("cannot read the file from Object Storage")
	}
	if digest != nil && !strings.EqualFold(hex.EncodeToString(digest.Sum(nil)), transfer.sha256) {
		return fmt.Errorf("file SHA-256 does not match the %s file descriptor", resource)
	}
	return nil
}
