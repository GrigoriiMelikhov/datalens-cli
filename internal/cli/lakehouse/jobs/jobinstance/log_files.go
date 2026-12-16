package jobinstance

import (
	"bytes"
	"fmt"
	"io"
	"os"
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
	dir    string
	files  map[string]*os.File
	active []os.FileInfo
	mu     sync.Mutex
	err    error
}

func openLogFiles(cmd *cobra.Command) (*logFiles, error) {
	dir, _ := cmd.Flags().GetString("log-dir")
	if isAsyncExecution(cmd) || (cmd.Name() == "logs" && dir == "") {
		return nil, nil
	}
	if dir == "" {
		temp, err := os.MkdirTemp("", "datalens-job-*")
		if err != nil {
			return nil, &output.Error{Code: "JOB_LOG_WRITE_FAILED", ExitCode: 1,
				Message: "Cannot create a temporary log directory. Specify a writable directory with --log-dir."}
		}
		dir = temp
	} else if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, lakehouse.UsageError(fmt.Sprintf("Cannot create log directory %q.", dir))
	}
	return openLogDirectory(cmd, dir)
}

func openLogDirectory(cmd *cobra.Command, dir string) (*logFiles, error) {
	// Resolve the supplied path once. Cleaning "link/.." can select a different directory.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, lakehouse.UsageError(fmt.Sprintf("Cannot open log directory %q.", dir))
	}
	defer root.Close()
	logs := &logFiles{dir: dir, files: make(map[string]*os.File)}
	logs.protectStream(cmd.OutOrStdout())
	logs.protectStream(cmd.ErrOrStderr())
	if err := logs.openFiles(root); err != nil {
		_ = logs.close()
		return nil, err
	}
	return logs, nil
}

func (logs *logFiles) protectStream(stream io.Writer) {
	if file, ok := streamDestination(stream).(interface{ Stat() (os.FileInfo, error) }); ok {
		if info, err := file.Stat(); err == nil && info.Mode().IsRegular() {
			logs.active = append(logs.active, info)
		}
	}
}

// Check existing files before creating any missing logs. A resumed attach
// may append to regular files, but never to a symlink or another stream.
func (logs *logFiles) openFiles(root *os.Root) error {
	var missing []string
	for _, name := range logFilenames {
		info, err := root.Lstat(name)
		if os.IsNotExist(err) {
			missing = append(missing, name)
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return logs.invalidFile(name)
		}
		if err := logs.openFile(root, name, info); err != nil {
			return err
		}
	}
	for _, name := range missing {
		if err := logs.openFile(root, name, nil); err != nil {
			return err
		}
	}
	return nil
}

func (logs *logFiles) openFile(
	root *os.Root,
	name string,
	existing os.FileInfo,
) error {
	flags := os.O_APPEND | os.O_WRONLY
	if existing == nil {
		flags |= os.O_CREATE | os.O_EXCL
	}
	file, err := root.OpenFile(name, flags, 0600)
	if err != nil {
		return logs.invalidFile(name)
	}
	logs.files[name] = file
	current, err := file.Stat()
	if err != nil || (existing != nil && !os.SameFile(existing, current)) {
		return logs.invalidFile(name)
	}
	if logs.isActiveOutput(current) {
		return lakehouse.UsageError(fmt.Sprintf("Log file %q in %q conflicts with another log, stdout or stderr.", name, logs.dir))
	}
	logs.active = append(logs.active, current)
	return nil
}

func (logs *logFiles) invalidFile(name string) error {
	return lakehouse.UsageError(fmt.Sprintf("Cannot append to %q in %q. Use a writable directory with regular log files.", name, logs.dir))
}

func (logs *logFiles) isActiveOutput(candidate os.FileInfo) bool {
	for _, info := range logs.active {
		if os.SameFile(info, candidate) {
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
