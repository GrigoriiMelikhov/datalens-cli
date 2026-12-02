package cli_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/datalens-tech/datalens-cli/internal/config"
)

func TestProfileTokenCommandRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config")
	options := testOptions(map[string]string{"DATALENS_CONFIG_DIR": dir})
	command := `"C:\Program Files\yc.exe" iam create-token --profile='work cloud' "" '$HOME' | \\host\share`
	result := execute(t.Context(), options, "profiles", "create", "work", "--token-cmd="+command)
	if result.code != 0 {
		t.Fatalf("create: %#v", result)
	}
	doc, err := (config.Store{Dir: dir}).Load()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{`C:\Program Files\yc.exe`, "iam", "create-token", "--profile=work cloud", "", "$HOME", "|", `\\host\share`}
	if got := doc.Profiles["work"].TokenCommand; !slices.Equal(got, want) {
		t.Fatalf("saved command = %#v, want %#v", got, want)
	}
}

func TestRelativeTokenCommandSavedFromCreationDirectory(t *testing.T) {
	helper := filepath.FromSlash("./tools/my helper")
	command := `"` + helper + `" ./argument`
	for _, args := range [][]string{{"profiles", "create", "work", "--token-cmd=" + command}, {"setup"}} {
		t.Run(args[0], func(t *testing.T) {
			t.Chdir(t.TempDir())
			executable, err := filepath.Abs(helper)
			if err != nil {
				t.Fatal(err)
			}
			options, store := setupOptions(t, "2\n2\n"+command+"\nwork\nyes\n")
			if result := execute(t.Context(), options, args...); result.code != 0 {
				t.Fatalf("create: %#v", result)
			}
			t.Chdir(t.TempDir())
			doc, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if got := doc.Profiles["work"].TokenCommand; !slices.Equal(got, []string{executable, "./argument"}) {
				t.Fatalf("saved command = %#v", got)
			}
		})
	}
}

func TestInvalidTokenCommandLeavesConfigUntouched(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config")
	options := testOptions(map[string]string{"DATALENS_CONFIG_DIR": dir})
	for _, command := range []string{"", " \t ", `'' --test`, `yc "private-value`, "yc private-value\nextra"} {
		result := execute(t.Context(), options, "profiles", "create", "work", "--token-cmd="+command, "--debug", "--format=json")
		if result.code != 2 || strings.Contains(result.stdout+result.stderr, "private-value") {
			t.Fatalf("invalid token command: %#v", result)
		}
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("configuration directory after failure: %v", err)
	}
}

func TestRelativeTokenCommandPreservesSymlinkTraversal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix path resolution")
	}
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("install/bin", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("install/bin", "link"); err != nil {
		t.Fatal(err)
	}
	options, store := setupOptions(t, "")
	result := execute(t.Context(), options, "profiles", "create", "work", "--token-cmd=link/../helper")
	if result.code != 0 {
		t.Fatalf("create: %#v", result)
	}
	if err := os.WriteFile("install/helper", []byte("intended"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	doc, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	path := doc.Profiles["work"].TokenCommand[0]
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "intended" {
		t.Fatalf("saved helper %q: %q, %v", path, data, err)
	}
}

func TestRelativeTokenCommandRejectsInvalidCreationDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix directory names")
	}
	for _, tc := range []struct{ name, dir string }{{"control", "invalid\nname"}, {"UTF-8", "invalid\xffname"}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), tc.dir)
			if err := os.Mkdir(dir, 0700); err != nil {
				if runtime.GOOS == "darwin" && tc.name == "UTF-8" {
					t.Skipf("filesystem declined non-UTF-8 directory name: %v", err)
				}
				t.Fatal(err)
			}
			t.Chdir(dir)
			options, store := setupOptions(t, "")
			result := execute(t.Context(), options, "profiles", "create", "work", "--token-cmd=./helper", "--format=json")
			assertFailure(t, result, 2, "PROFILE_INVALID")
			if _, err := os.Stat(store.Dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("configuration directory after failure: %v", err)
			}
		})
	}
}
