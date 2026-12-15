package output

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type Error struct {
	Code               string   `json:"code"`
	Message            string   `json:"message"`
	ExitCode           int      `json:"-"`
	HTTPStatus         int      `json:"httpStatus,omitempty"`
	APICode            string   `json:"apiCode,omitempty"`
	APIMessage         string   `json:"apiMessage,omitempty"`
	RequestID          string   `json:"requestId,omitempty"`
	OperationID        string   `json:"operationId,omitempty"`
	JobInstanceID      string   `json:"jobInstanceId,omitempty"`
	JobInstanceStatus  string   `json:"status,omitempty"`
	NextOffset         *int64   `json:"nextOffset,omitempty,string"`
	OperationErrorCode *int     `json:"operationErrorCode,omitempty"`
	IdempotencyKey     string   `json:"idempotencyKey,omitempty"`
	UnavailableFiles   []string `json:"unavailableFiles,omitempty"`

	RetryAfter              *time.Duration `json:"-"`
	PermanentTransportError bool           `json:"-"`
}

func (e *Error) Error() string {
	message := e.Message
	if detail := strings.TrimSpace(e.APICode + " " + e.APIMessage); detail != "" {
		message += " " + detail
	}
	if e.RequestID != "" {
		message += " (request ID: " + e.RequestID + ")"
	}
	if e.OperationErrorCode != nil {
		message += " (operation error code: " + strconv.Itoa(*e.OperationErrorCode) + ")"
	}
	if e.JobInstanceID != "" {
		message += " (JobInstance ID: " + strconv.Quote(e.JobInstanceID) + ")"
	}
	if e.OperationID != "" {
		message += " (operation ID: " + strconv.Quote(e.OperationID) + ")"
	}
	if e.IdempotencyKey != "" {
		message += " (idempotency key: " + strconv.Quote(e.IdempotencyKey) + ")"
	}
	if e.NextOffset != nil {
		message += " Continue with --offset=" + strconv.FormatInt(*e.NextOffset, 10) + "."
	}
	return message
}

type Diagnostics struct {
	Version        string `json:"version"`
	Operation      string `json:"operation"`
	NonInteractive bool   `json:"nonInteractive"`
}

type DownloadSummary struct {
	Files    []string `json:"files,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

func (summary DownloadSummary) Text() string {
	var text strings.Builder
	for _, path := range summary.Files {
		text.WriteString("Downloaded " + strconv.Quote(path) + "\n")
	}
	for _, warning := range summary.Warnings {
		text.WriteString("Warning: " + warning + "\n")
	}
	return text.String()
}

type Writer struct {
	Out                 io.Writer
	Err                 io.Writer
	Format              string
	Diagnostics         *Diagnostics
	ErrorNextOffset     *int64
	ErrorOperationID    string
	ErrorJobInstanceID  string
	ResumeCommand       string
	ExecutionError      *Error
	ErrorIdempotencyKey string
	ErrorWarning        string
	PartialDownloads    *DownloadSummary
}

func (w Writer) APIResult(result json.RawMessage) error {
	if !utf8.Valid(result) {
		return errors.New("invalid UTF-8 in JSON result")
	}
	switch w.Format {
	case "", "text":
		if err := writeIndented(w.Out, result); err != nil {
			return err
		}
	case "json":
		var data bytes.Buffer
		if err := json.Compact(&data, result); err != nil {
			return err
		}
		data.WriteByte('\n')
		if err := write(w.Out, data.Bytes()); err != nil {
			return err
		}
	default:
		return errors.New("output format must be text or json")
	}
	return w.WriteDiagnostics()
}

func writeIndented(dst io.Writer, data []byte) error {
	if !json.Valid(data) {
		return errors.New("invalid JSON result")
	}
	// Preserve escaped surrogate code units in the original JSON string literals.
	decoder := jsontext.NewDecoder(bytes.NewBuffer(data), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	out := bufio.NewWriter(checkedWriter{dst})
	indent := []byte{'\n'}
	for {
		kind := decoder.PeekKind()
		container, count := decoder.StackIndex(decoder.StackDepth())
		switch {
		case kind == '}' || kind == ']':
			indent = indent[:len(indent)-2]
			if count > 0 {
				out.Write(indent)
			}
		case container == '{' && count%2 == 1:
			out.WriteString(": ")
		case container == '{' || container == '[':
			if count > 0 {
				out.WriteByte(',')
			}
			out.Write(indent)
		}
		switch kind {
		case '{', '[', '}', ']':
			if _, err := decoder.ReadToken(); err != nil {
				return err
			}
			if err := out.WriteByte(byte(kind)); err != nil {
				return err
			}
			if kind == '{' || kind == '[' {
				indent = append(indent, ' ', ' ')
			}
		default:
			raw, err := decoder.ReadValue()
			if err != nil {
				return err
			}
			if _, err := out.Write(raw); err != nil {
				return err
			}
		}
		if decoder.StackDepth() == 0 {
			out.WriteByte('\n')
			return out.Flush()
		}
	}
}

func (w Writer) Result(value any, text string) error {
	switch w.Format {
	case "", "text":
		if err := write(w.Out, []byte(text)); err != nil {
			return err
		}
		return w.WriteDiagnostics()
	case "json":
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if data[0] != '{' {
			return errors.New("JSON result must be an object")
		}
		if w.Diagnostics != nil {
			var result map[string]json.RawMessage
			if err := json.Unmarshal(data, &result); err != nil {
				return err
			}
			result["diagnostics"], err = json.Marshal(w.Diagnostics)
			if err != nil {
				return err
			}
			data, err = json.Marshal(result)
			if err != nil {
				return err
			}
		}
		return write(w.Out, append(data, '\n'))
	default:
		return errors.New("output format must be text or json")
	}
}

func (w Writer) Failure(failure *Error) error {
	if failure == nil {
		return errors.New("failure must not be nil")
	}
	failure = w.withFailureContext(failure)
	if w.Format == "" || w.Format == "text" {
		return w.writeTextFailure(failure)
	}
	if w.Format == "json" {
		return w.writeJSONFailure(failure)
	}
	return errors.New("output format must be text or json")
}

// FailureMessage includes the same identifiers and retry guidance as stderr.
func (w Writer) FailureMessage(err error) string {
	failure, ok := errors.AsType[*Error](err)
	if !ok {
		failure = &Error{Message: err.Error()}
	}
	return w.withFailureContext(failure).Error()
}

func (w Writer) withFailureContext(failure *Error) *Error {
	if w.ErrorOperationID == "" && w.ErrorJobInstanceID == "" && w.ErrorIdempotencyKey == "" && w.ErrorNextOffset == nil {
		return failure
	}
	withContext := *failure
	withContext.NextOffset = cmp.Or(w.ErrorNextOffset, failure.NextOffset)
	withContext.OperationID = cmp.Or(w.ErrorOperationID, failure.OperationID)
	withContext.JobInstanceID = cmp.Or(w.ErrorJobInstanceID, failure.JobInstanceID)
	if w.ErrorIdempotencyKey != "" {
		withContext.IdempotencyKey = w.ErrorIdempotencyKey
		withContext.Message = "Could not confirm whether the request was accepted. " +
			"To retry the same request, pass the reported key with --idempotency-key. " + failure.Message
	}
	return &withContext
}

func (w Writer) writeTextFailure(failure *Error) error {
	if w.ExecutionError != nil {
		w.ErrorWarning = w.ExecutionError.Error()
	}
	if w.ErrorWarning != "" {
		if err := write(w.Err, []byte("Warning: "+w.ErrorWarning+"\n")); err != nil {
			return err
		}
	}
	if err := write(w.Err, []byte("Error: "+failure.Error()+"\n")); err != nil {
		return err
	}
	if w.ResumeCommand != "" {
		if err := write(w.Err, []byte("Resume with:\n"+w.ResumeCommand+"\n")); err != nil {
			return err
		}
	}
	if w.PartialDownloads != nil {
		if err := write(w.Err, []byte(w.PartialDownloads.Text())); err != nil {
			return err
		}
	}
	return w.WriteDiagnostics()
}

func (w Writer) writeJSONFailure(failure *Error) error {
	result := struct {
		Error          *Error           `json:"error"`
		Diagnostics    *Diagnostics     `json:"diagnostics,omitempty"`
		Warning        string           `json:"warning,omitempty"`
		ResumeCommand  string           `json:"resumeCommand,omitempty"`
		ExecutionError *Error           `json:"executionError,omitempty"`
		Downloads      *DownloadSummary `json:"downloads,omitempty"`
	}{
		Error: failure, Diagnostics: w.Diagnostics, Warning: w.ErrorWarning,
		ResumeCommand: w.ResumeCommand, ExecutionError: w.ExecutionError,
		Downloads: w.PartialDownloads,
	}
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return write(w.Err, append(data, '\n'))
}

func (w Writer) WriteDiagnostics() error {
	if w.Diagnostics == nil {
		return nil
	}
	data, err := json.Marshal(w.Diagnostics)
	if err != nil {
		return err
	}
	return write(w.Err, append(append([]byte("Diagnostics: "), data...), '\n'))
}

func write(destination io.Writer, data []byte) error {
	_, err := (checkedWriter{destination}).Write(data)
	return err
}

// PendingWrite means cancellation interrupted the wait for a system write.
// The write can still complete, so callers must not send the same bytes again.
type PendingWrite struct {
	Cause  error
	Done   <-chan struct{}
	Result *WriteResult // Optional. Only safe to read after Done closes.
}

type WriteResult struct {
	BytesWritten int
	Err          error
}

// Wait returns the result of the pending chunk, or nil if its extent is unknown.
func (w *PendingWrite) Wait(ctx context.Context) *WriteResult {
	select {
	case <-w.Done:
		return w.Result
	case <-ctx.Done():
		return nil
	}
}

func (w *PendingWrite) Error() string { return w.Cause.Error() }
func (w *PendingWrite) Unwrap() error { return w.Cause }

type contextWriter interface {
	WriteContext(context.Context, []byte) (int, error)
}

// WriteContext checks cancellation before writing. Only destinations supporting
// WriteContext can interrupt a write that is already in progress.
func WriteContext(
	ctx context.Context,
	destination io.Writer,
	data []byte,
) (int, error) {
	if err := context.Cause(ctx); err != nil {
		return 0, err
	}
	if writer, ok := destination.(contextWriter); ok {
		bytesWritten, err := writer.WriteContext(ctx, data)
		return bytesWritten, writeError(bytesWritten, len(data), err)
	}
	return checkedWriter{destination}.Write(data)
}

type checkedWriter struct{ io.Writer }

func (w checkedWriter) Write(data []byte) (int, error) {
	if w.Writer == nil {
		return 0, errors.New("output stream is not configured")
	}
	bytesWritten, err := w.Writer.Write(data)
	return bytesWritten, writeError(bytesWritten, len(data), err)
}

func writeError(
	bytesWritten int,
	expected int,
	err error,
) error {
	if err == nil && bytesWritten != expected {
		return io.ErrShortWrite
	}
	return err
}
