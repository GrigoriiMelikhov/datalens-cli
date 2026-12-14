package api

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"strconv"
)

const readLogsAction = "readLakehouseJobInstanceLogs"

type JobLogBatch struct {
	Records    []JobLogRecord
	LastOffset int64
	Finished   bool
}

type JobLogRecord struct {
	Content []byte
	Stream  string
	JSON    json.RawMessage
}

// ParseJobLogOffset parses the decimal nonnegative int64 used by the log RPC.
func ParseJobLogOffset(value string) (int64, error) {
	offset, err := strconv.ParseUint(value, 10, 63)
	return int64(offset), err
}

func (client LakehouseClient) ReadJobInstanceLogs(
	ctx context.Context,
	id string,
	offset int64,
) (JobLogBatch, error) {
	request := struct {
		JobInstanceID string `json:"jobInstanceId"`
		Offset        int64  `json:"offset,omitempty,string"`
	}{JobInstanceID: id, Offset: offset}
	raw, err := client.call(ctx, readLogsAction, request)
	if err != nil {
		return JobLogBatch{}, err
	}
	return decodeJobLogBatch(raw, offset)
}

func decodeJobLogBatch(raw json.RawMessage, offset int64) (JobLogBatch, error) {
	var page struct {
		Logs     []JobLogRecord `json:"logs"`
		Offset   *string        `json:"offset"`
		Finished *bool          `json:"finished"`
	}
	if err := jsonv2.Unmarshal(raw, &page); err != nil {
		return JobLogBatch{}, invalidLakehouseResponse(readLogsAction)
	}
	if page.Offset == nil || page.Logs == nil || page.Finished == nil {
		return JobLogBatch{}, invalidLakehouseResponse(readLogsAction)
	}
	batch := JobLogBatch{Records: page.Logs, Finished: *page.Finished}
	if len(page.Logs) == 0 {
		return batch, nil
	}
	// Only nonempty batches have a last record. Its offset is inclusive.
	lastOffset, err := ParseJobLogOffset(*page.Offset)
	if err != nil || lastOffset < offset || (lastOffset == math.MaxInt64 && !batch.Finished) {
		return JobLogBatch{}, invalidLakehouseResponse(readLogsAction)
	}
	batch.LastOffset = lastOffset
	return batch, nil
}

// UnmarshalJSON keeps the original record for JSON output and decodes its bytes for text output.
func (record *JobLogRecord) UnmarshalJSON(raw []byte) error {
	var wire struct {
		Content *struct {
			Type string     `json:"type"`
			Data *logOctets `json:"data"`
		} `json:"content"`
		Source    string         `json:"source"`
		Stream    string         `json:"standardStream"`
		FilePath  *string        `json:"filePath"`
		CreatedAt jsontext.Value `json:"createdAt"`
		Level     string         `json:"level"`
	}
	if err := jsonv2.Unmarshal(raw, &wire); err != nil {
		return err
	}
	if wire.Content == nil || wire.Content.Type != "Buffer" || wire.Content.Data == nil ||
		!validLogTimestamp(wire.CreatedAt) || wire.Level == "" {
		return errors.New("invalid JobInstance log record")
	}
	stream := ""
	switch wire.Source {
	case "standardStream":
		if wire.Stream == "" || wire.FilePath != nil {
			return errors.New("invalid JobInstance log stream")
		}
		stream = wire.Stream
	case "filePath":
		if wire.FilePath == nil || wire.Stream != "" {
			return errors.New("invalid JobInstance log file source")
		}
	}
	*record = JobLogRecord{Content: *wire.Content.Data, Stream: stream, JSON: append(json.RawMessage(nil), raw...)}
	return nil
}

func validLogTimestamp(raw jsontext.Value) bool {
	if raw.Kind() == 'n' {
		return true
	}
	var timestamp struct {
		Seconds *string  `json:"seconds"`
		Nanos   *float64 `json:"nanos"`
	}
	return jsonv2.Unmarshal(raw, &timestamp) == nil && timestamp.Seconds != nil
}

type logOctets []byte

// The gateway uses a Node Buffer object. Decode its integers directly into bytes.
func (octets *logOctets) UnmarshalJSONFrom(decoder *jsontext.Decoder) error {
	token, err := decoder.ReadToken()
	if err != nil || token.Kind() != '[' {
		return errors.New("expected a log byte array")
	}
	for decoder.PeekKind() != ']' {
		token, err := decoder.ReadToken()
		if err != nil || token.Kind() != '0' {
			return errors.New("expected a log byte")
		}
		value, err := strconv.ParseUint(token.String(), 10, 8)
		if err != nil {
			return err
		}
		*octets = append(*octets, byte(value))
	}
	_, err = decoder.ReadToken()
	return err
}
