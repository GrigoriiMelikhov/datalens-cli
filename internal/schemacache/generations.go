package schemacache

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var generationSuffix = regexp.MustCompile(`^([0-9a-f]{16}-[a-zA-Z0-9]+)\.(shared|direct|mounted)\.json$`)

type generation struct {
	base, path, order, role string
	sequence                uint64
}

func (l schemaLocation) generations() ([]generation, error) {
	if !l.versioned {
		return nil, nil
	}
	dir := filepath.Dir(l.directPath)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("Cannot list the local API schemas.")
	}
	var files []generation
	for _, entry := range entries {
		stem, suffix, _ := strings.Cut(entry.Name(), ".")
		base := filepath.Join(dir, stem+".json")
		if !entry.Type().IsRegular() || (base != l.directPath && base != l.mountedPath) {
			continue
		}
		match := generationSuffix.FindStringSubmatch(suffix)
		if match == nil {
			continue
		}
		order, role := match[1], match[2]
		sequence, _ := strconv.ParseUint(order[:16], 16, 64)
		files = append(files, generation{base: base, path: filepath.Join(dir, entry.Name()), order: order, role: role, sequence: sequence})
	}
	slices.SortFunc(files, func(a, b generation) int { return cmp.Compare(a.order, b.order) })
	return files, nil
}

func (l schemaLocation) selectedPath() (string, error) {
	files, err := l.generations()
	if err != nil {
		return "", err
	}
	selected := l.directPath
	if l.mountedPath != "" {
		if _, err := os.Lstat(l.directPath + ".mounted"); err == nil {
			selected = l.mountedPath
		}
		for _, file := range slices.Backward(files) {
			if (file.base == l.directPath && file.role == "direct") || (file.base == l.mountedPath && file.role == "mounted") {
				selected = file.base
				break
			}
		}
	}
	for _, file := range slices.Backward(files) {
		if file.base == selected {
			return file.path, nil
		}
	}
	return selected, nil
}

func (l schemaLocation) commit(ctx context.Context, staged, source string) error {
	destination := l.directPath
	files, err := l.generations()
	if err != nil {
		return err
	}
	base, role := l.directPath, "shared"
	if l.versioned {
		if l.mountedPath != "" {
			if source == l.uiFallbackURL {
				base, role = l.mountedPath, "mounted"
			} else {
				role = "direct"
			}
		}
		var sequence uint64 = 1
		if len(files) > 0 {
			sequence = files[len(files)-1].sequence + 1
			if sequence == 0 {
				return errors.New("Cannot allocate a local API schema generation.")
			}
		}
		destination = fmt.Sprintf("%s.%016x-%s.%s.json", strings.TrimSuffix(base, ".json"), sequence, rand.Text(), role)
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err := os.Rename(staged, destination); err != nil {
		return errors.New("Cannot replace the local API schema.")
	}
	// Concurrent refreshes can publish after the directory scan; only retire files we superseded.
	for _, file := range files {
		if file.base == base && file.role == role {
			os.Remove(file.path)
		}
	}
	return nil
}
