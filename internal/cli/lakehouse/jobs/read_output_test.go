package jobs

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/datalens-tech/datalens-cli/internal/output"
	"github.com/spf13/cobra"
)

func TestReadOutputCancelledDuringRender(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.json")
	if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := BindReadOutput(&cobra.Command{})
	cmd.SetContext(ctx)
	if err := cmd.Flags().Set("output", path); err != nil {
		t.Fatal(err)
	}
	err := writeReadOutput(cmd, &output.Writer{}, func(out *output.Writer) error {
		if _, err := io.WriteString(out.Out, "new result"); err != nil {
			t.Fatal(err)
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected cancellation, got %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "previous" {
		t.Errorf("previous result changed: %q, %v", data, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("temporary file left behind: %v, %v", entries, err)
	}
}
