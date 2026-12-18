package downloadfiles

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

func (resource Resource) localJobFilePath(file api.JobFile) (string, bool, error) {
	declaredPath := file.FileDescriptor.Path
	portablePath := strings.ReplaceAll(declaredPath, "\\", "/")
	aliased := strings.TrimSpace(file.FileDescriptor.Alias) != ""
	if (aliased || resource == JobInstance) && len(portablePath) >= 3 && portablePath[1:3] == ":/" &&
		strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ", rune(portablePath[0])) {
		portablePath = portablePath[2:]
	}
	// A declared source path can be rooted or, with an alias, refer above the job's working directory.
	// Resolve that path inside the output directory.
	hasParent := slices.Contains(strings.Split(portablePath, "/"), "..")
	if strings.ContainsRune(portablePath, ':') || strings.ContainsFunc(portablePath, unicode.IsControl) ||
		(hasParent && !aliased) || (path.IsAbs(portablePath) && !aliased && resource == Job) {
		return "", false, resource.unsafeJobDownloadPath(declaredPath)
	}
	relativePath := path.Clean(portablePath)
	if path.IsAbs(portablePath) || hasParent {
		relativePath = strings.TrimPrefix(path.Clean("/"+portablePath), "/")
	}
	if relativePath == "." && resource.unpacksModule(file, relativePath) {
		return relativePath, false, nil
	}
	generatedArchiveName := resource == JobInstance && file.CompressionType == "ZIP" &&
		!strings.EqualFold(path.Ext(relativePath), ".zip")
	switch {
	case relativePath == "." && generatedArchiveName:
		relativePath = "job-module.zip"
	case relativePath == ".", relativePath == "":
		return "", false, resource.unsafeJobDownloadPath(declaredPath)
	case generatedArchiveName:
		relativePath += ".zip"
	}
	localPath, err := filepath.Localize(relativePath)
	if err != nil {
		return "", false, resource.unsafeJobDownloadPath(declaredPath)
	}
	return localPath, generatedArchiveName, nil
}

// GeneratedArchivePath returns the default ZIP name used by JobInstance downloads.
func GeneratedArchivePath(file api.JobFile) (string, bool) {
	name, generated, err := JobInstance.localJobFilePath(file)
	return name, err == nil && generated
}

func (resource Resource) unpacksModule(file api.JobFile, relativePath string) bool {
	return resource == Job && file.CompressionType == "ZIP" && !strings.EqualFold(filepath.Ext(relativePath), ".zip")
}

func (resource Resource) assignJobFileDestinations(candidates []jobFileDownloadCandidate) ([]jobFileTransfer, error) {
	reservedPaths := make(map[string]bool, len(candidates))
	for _, candidate := range candidates {
		if !candidate.generatedArchiveName {
			reservedPaths[strings.ToLower(candidate.preferredPath)] = true
		}
		for dir := filepath.Dir(candidate.preferredPath); dir != "."; dir = filepath.Dir(dir) {
			reservedPaths[strings.ToLower(dir)] = true
		}
	}

	filePositions := make(map[jobFileIdentity]int, len(candidates))
	transfers := make([]jobFileTransfer, len(candidates))
	for index, candidate := range candidates {
		unpack := resource.unpacksModule(candidate.file, candidate.preferredPath)
		identity := jobFileIdentity{
			unpack:               unpack,
			preferredPath:        candidate.preferredPath,
			sha256:               strings.ToLower(candidate.file.SHA256),
			sizeBytes:            candidate.file.SizeBytes,
			generatedArchiveName: candidate.generatedArchiveName,
		}
		if previousIndex, seen := filePositions[identity]; seen {
			if transfers[previousIndex].signedURL == nil {
				transfers[previousIndex].signedURL = candidate.signedURL
			}
			continue
		}
		filePositions[identity] = index
		localPath := candidate.preferredPath
		if candidate.generatedArchiveName {
			localPath = availableArchivePath(localPath, reservedPaths)
			reservedPaths[strings.ToLower(localPath)] = true
		}
		var renamedFrom string
		if localPath != candidate.preferredPath {
			renamedFrom = candidate.preferredPath
		}
		transfers[index] = jobFileTransfer{
			relativePath: localPath,
			renamedFrom:  renamedFrom,
			signedURL:    candidate.signedURL,
			sizeBytes:    candidate.file.SizeBytes,
			sha256:       candidate.file.SHA256,
			unpack:       unpack,
		}
	}

	transfers = slices.DeleteFunc(transfers, func(transfer jobFileTransfer) bool { return transfer.signedURL == nil })
	if err := resource.validateJobFileDestinations(transfers); err != nil {
		return nil, err
	}
	return transfers, nil
}

type jobFileIdentity struct {
	unpack               bool
	preferredPath        string
	sha256               string
	sizeBytes            int64
	generatedArchiveName bool
}

func (resource Resource) validateJobFileDestinations(transfers []jobFileTransfer) error {
	filePaths := make(map[string]bool, len(transfers))
	for _, transfer := range transfers {
		if transfer.unpack {
			continue
		}
		key := strings.ToLower(transfer.relativePath)
		if filePaths[key] {
			return resource.jobDownloadFailure(transfer.relativePath, fmt.Sprintf("multiple %s paths use the same destination", resource))
		}
		filePaths[key] = true
	}
	for _, transfer := range transfers {
		if transfer.unpack {
			continue
		}
		for dir := filepath.Dir(transfer.relativePath); dir != "."; dir = filepath.Dir(dir) {
			if filePaths[strings.ToLower(dir)] {
				return resource.jobDownloadFailure(transfer.relativePath, fmt.Sprintf("a destination directory conflicts with a %s file", resource))
			}
		}
	}
	return nil
}

func availableArchivePath(preferredPath string, reservedArchivePaths map[string]bool) string {
	extension := filepath.Ext(preferredPath)
	stem := strings.TrimSuffix(preferredPath, extension)
	localPath := preferredPath
	for suffix := 2; reservedArchivePaths[strings.ToLower(localPath)]; suffix++ {
		localPath = fmt.Sprintf("%s-%d%s", stem, suffix, extension)
	}
	return localPath
}

func (resource Resource) unsafeJobDownloadPath(declaredPath string) error {
	return &output.Error{
		Code: "API_INVALID_RESPONSE", Message: fmt.Sprintf("Lakehouse returned an unsafe %s file path %q.", resource, declaredPath), ExitCode: 1,
	}
}
