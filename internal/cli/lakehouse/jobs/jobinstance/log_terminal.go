package jobinstance

import (
	"bytes"
	"io"
	"time"

	"golang.org/x/term"
)

type logTerminal struct {
	stdout bool
	stderr bool
	color  bool
}

func isTerminal(stream io.Writer) bool {
	file, ok := streamDestination(stream).(interface{ Fd() uintptr })
	return ok && term.IsTerminal(int(file.Fd()))
}

func (terminal logTerminal) format(stream string, data []byte) []byte {
	if !terminal.displays(stream) {
		return data
	}
	red := stream == "ERR" && terminal.color
	var formatted bytes.Buffer
	for line := range bytes.Lines(data) {
		writeTerminalLine(&formatted, line, red)
	}
	return formatted.Bytes()
}

func (terminal logTerminal) displays(stream string) bool {
	return stream == "OUT" && terminal.stdout || stream == "ERR" && terminal.stderr
}

func writeTerminalLine(
	formatted *bytes.Buffer,
	line []byte,
	red bool,
) {
	if red {
		formatted.WriteString("\x1b[31m")
	}
	// Match DataSphere's local display time, including when replaying old logs.
	formatted.WriteString(time.Now().Format("2006-01-02 15:04:05,000 - "))
	message := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
	formatted.Write(message)
	if red {
		formatted.WriteString("\x1b[0m")
	}
	formatted.Write(line[len(message):])
}
