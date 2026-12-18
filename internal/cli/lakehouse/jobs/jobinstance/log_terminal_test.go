package jobinstance

import (
	"bytes"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datalens-tech/datalens-cli/internal/api"
	"github.com/datalens-tech/datalens-cli/internal/output"
)

func TestTerminalProgramLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(123 * time.Millisecond)
		prefix := time.Now().Format("2006-01-02 15:04:05") + ",123 - "
		console := logTerminal{stdout: true, stderr: true, color: true}
		for _, test := range []struct {
			name     string
			terminal logTerminal
			stream   string
			wantOut  string
			wantErr  string
		}{
			{"stdout", console, "OUT", prefix + " one \r\n" + prefix + "two\n", ""},
			{"stderr", console, "ERR", "", "\x1b[31m" + prefix + " one \x1b[0m\r\n\x1b[31m" + prefix + "two\x1b[0m\n"},
			{"no color", logTerminal{stderr: true}, "ERR", "", prefix + " one \r\n" + prefix + "two\n"},
			{"redirected stdout", logTerminal{stderr: true, color: true}, "OUT", " one \r\ntwo\n", ""},
			{"redirected stderr", logTerminal{stdout: true, color: true}, "ERR", "", " one \r\ntwo\n"},
			{"unknown stream", console, "UNKNOWN", "", " one \r\ntwo\n"},
		} {
			var out, errOut bytes.Buffer
			writer := logOutput{Writer: output.Writer{Out: &out, Err: &errOut, Format: "text"}, terminal: test.terminal}
			record := api.JobLogRecord{Stream: test.stream, Content: []byte(" one \r\ntwo"), CreatedAt: time.Unix(1, 0)}
			if err := writer.write(t.Context(), record); err != nil {
				t.Fatal(err)
			}
			if out.String() != test.wantOut || errOut.String() != test.wantErr {
				t.Errorf("%s: stdout = %q, stderr = %q", test.name, out.String(), errOut.String())
			}
		}
	})
}

// The executable wraps each output file in a processWriter.
func TestTerminalThroughWrappedFile(t *testing.T) {
	terminal, err := os.OpenFile("/dev/tty", os.O_WRONLY, 0)
	if err != nil {
		t.Skipf("no controlling terminal available: %v", err)
	}
	defer terminal.Close()
	type processWriter struct{ *os.File }
	if !isTerminal(processWriter{terminal}) {
		t.Fatal("wrapped terminal treated as redirected output")
	}
}
