package jobinstance

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/cli/lakehouse"
	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func bindLogDirectory(cmd *cobra.Command) {
	help := "Append logs to `DIR` (default: a new temporary directory)"
	if cmd.Name() == "logs" {
		help = "Also append the requested log records to `DIR`"
	}
	cmd.Flags().String("log-dir", "", help)
	cmd.PreRunE = validateLogDirectory
}

func validateLogDirectory(cmd *cobra.Command, _ []string) error {
	if !cmd.Flags().Changed("log-dir") {
		return nil
	}
	dir, _ := cmd.Flags().GetString("log-dir")
	if strings.TrimSpace(dir) == "" || strings.ContainsRune(dir, 0) {
		return lakehouse.UsageError("Provide a directory with --log-dir.")
	}
	if isAsyncExecution(cmd) {
		return lakehouse.UsageError("--log-dir cannot be combined with --async.")
	}
	return nil
}

// The API's filePath selects a known stream. Never use a remote path as a local filename.
var logFilenames = []string{"log.txt", "stdout.txt", "stderr.txt", "system.log", "docker_stats.tsv", "gpu_stats.tsv"}

type logFiles struct {
	dir   string
	files map[string]*os.File
	mu    sync.Mutex
	err   error
}

func openLogFiles(cmd *cobra.Command) (*logFiles, error) {
	dir, _ := cmd.Flags().GetString("log-dir")
	if isAsyncExecution(cmd) || (cmd.Name() == "logs" && dir == "") {
		return nil, nil
	}
	var err error
	if dir == "" {
		dir, err = os.MkdirTemp("", "datalens-job-*")
	} else {
		err = os.MkdirAll(dir, 0700)
	}
	if err != nil {
		return nil, lakehouse.UsageError(fmt.Sprintf("Cannot create log directory %q.", dir))
	}
	return openLogDirectory(dir)
}

func openLogDirectory(dir string) (*logFiles, error) {
	logs := &logFiles{dir: dir, files: make(map[string]*os.File)}
	for _, name := range logFilenames {
		path := filepath.Join(dir, name)
		file, err := openLogFile(path)
		if err != nil {
			_ = logs.close()
			return nil, lakehouse.UsageError(fmt.Sprintf("Cannot append to %q. Use a writable directory with regular log files.", path))
		}
		logs.files[name] = file
	}
	return logs, nil
}

// A resumed attach can reuse the same directory. Check the opened file before
// appending so a symlink or a replacement cannot redirect the log stream.
func openLogFile(path string) (*os.File, error) {
	const flags = os.O_APPEND | os.O_WRONLY
	existing, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return os.OpenFile(path, flags|os.O_CREATE|os.O_EXCL, 0600)
	}
	if err != nil || !existing.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	file, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, err
	}
	if current, err := file.Stat(); err != nil || !os.SameFile(existing, current) {
		_ = file.Close()
		return nil, os.ErrInvalid
	}
	return file, nil
}

// Compare open files because --log-dir can also be absolute or a symlink.
func (logs *logFiles) isLogFile(candidate os.FileInfo) bool {
	if logs == nil {
		return false
	}
	for _, file := range logs.files {
		if info, err := file.Stat(); err == nil && os.SameFile(info, candidate) {
			return true
		}
	}
	return false
}

// Polling notices and live records can arrive concurrently.
func (logs *logFiles) message(text string) error {
	if logs == nil {
		return nil
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	logs.writeLines("log.txt", "[CLI] ", time.Now(), []byte(text))
	if logs.err != nil {
		return logs.failure()
	}
	return nil
}

func (logs *logFiles) writeLines(
	name string,
	label string,
	at time.Time,
	data []byte,
) {
	prefix := label + at.UTC().Format(time.RFC3339Nano) + " - "
	for len(data) > 0 && logs.err == nil {
		line, rest, _ := bytes.Cut(data, []byte("\n"))
		_, logs.err = fmt.Fprintf(logs.files[name], "%s%s\n", prefix, line)
		data = rest
	}
}

func (logs *logFiles) record(record api.JobLogRecord, line []byte) (bool, error) {
	if logs == nil {
		return false, nil
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	at := record.CreatedAt
	if at.IsZero() {
		at = time.Now()
	}
	name, label := logDestination(record)
	if name != "" && logs.err == nil {
		logs.write(name, label, at, line)
	}
	if logs.err != nil {
		return false, logs.failure()
	}
	return name != "" && record.FilePath != "", nil
}

func logDestination(record api.JobLogRecord) (string, string) {
	switch record.Stream {
	case "OUT":
		return "stdout.txt", "OUT"
	case "ERR":
		return "stderr.txt", "ERR"
	}
	switch record.FilePath {
	case ".system.log":
		return "system.log", "SYS"
	case ".docker_stats.tsv":
		return "docker_stats.tsv", ""
	case ".gpu_stats.tsv":
		return "gpu_stats.tsv", ""
	}
	return "", ""
}

func (logs *logFiles) write(
	name string,
	label string,
	at time.Time,
	line []byte,
) {
	if label == "SYS" {
		logs.writeLines(name, "", at, line)
	} else {
		_, logs.err = logs.files[name].Write(line)
	}
	if label != "" {
		logs.writeLines("log.txt", "["+label+"] ", at, line)
	}
}

func (logs *logFiles) failure() error {
	return &output.Error{Code: "JOB_LOG_WRITE_FAILED", ExitCode: 1,
		Message: fmt.Sprintf("Cannot save logs in %q.", logs.dir)}
}

func (logs *logFiles) close() error {
	if logs == nil {
		return nil
	}
	for _, file := range logs.files {
		if err := file.Close(); err != nil {
			logs.err = err
		}
	}
	if logs.err != nil {
		return logs.failure()
	}
	return nil
}
