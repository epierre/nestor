// Package prompt loads and validates Nestor's base system prompt from disk.
package prompt

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// MaxBytes is the maximum permitted raw size of a system prompt file.
const MaxBytes = 4096

// Loaded holds a validated, whitespace-trimmed prompt along with file metadata.
type Loaded struct {
	Path   string
	Text   string
	Bytes  int
	SHA256 string
}

// BriefingPrompts holds the validated morning and afternoon briefing prompts.
type BriefingPrompts struct {
	Morning   Loaded
	Afternoon Loaded
}

// LoadFile reads, validates, and hashes the regular UTF-8 system prompt file at path.
func LoadFile(path string) (Loaded, error) {
	return LoadNamedFile("SYSTEM_PROMPT_FILE", path)
}

// LoadNamedFile reads, validates, and hashes the regular UTF-8 prompt file at path, prefixing any
// validation error with label so callers can identify the offending setting or file.
func LoadNamedFile(label, path string) (Loaded, error) {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return Loaded{}, fmt.Errorf("%s is required", label)
	}

	f, err := os.Open(trimmedPath)
	if err != nil {
		return Loaded{}, fmt.Errorf("%s: open %q: %w", label, trimmedPath, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return Loaded{}, fmt.Errorf("%s: stat %q: %w", label, trimmedPath, err)
	}
	if !info.Mode().IsRegular() {
		return Loaded{}, fmt.Errorf("%s %q must be a regular file", label, trimmedPath)
	}
	if info.Size() > MaxBytes {
		return Loaded{}, fmt.Errorf("%s %q exceeds %d bytes", label, trimmedPath, MaxBytes)
	}

	raw, err := io.ReadAll(io.LimitReader(f, MaxBytes+1))
	if err != nil {
		return Loaded{}, fmt.Errorf("%s: read %q: %w", label, trimmedPath, err)
	}
	if len(raw) > MaxBytes {
		return Loaded{}, fmt.Errorf("%s %q exceeds %d bytes", label, trimmedPath, MaxBytes)
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return Loaded{}, fmt.Errorf("%s %q contains a NUL byte", label, trimmedPath)
	}
	if !utf8.Valid(raw) {
		return Loaded{}, fmt.Errorf("%s %q is not valid UTF-8", label, trimmedPath)
	}

	text := strings.TrimSpace(string(raw))
	if text == "" {
		return Loaded{}, fmt.Errorf("%s %q is empty", label, trimmedPath)
	}

	sum := sha256.Sum256(raw)
	return Loaded{
		Path:   trimmedPath,
		Text:   text,
		Bytes:  len(raw),
		SHA256: "sha256:" + hex.EncodeToString(sum[:]),
	}, nil
}

// LoadBriefingPrompts reads and validates morning.md and afternoon.md from dir.
func LoadBriefingPrompts(dir string) (BriefingPrompts, error) {
	trimmedDir := strings.TrimSpace(dir)
	if trimmedDir == "" {
		return BriefingPrompts{}, errors.New("BRIEFINGS_DIR is required")
	}
	morning, err := LoadNamedFile("BRIEFINGS_DIR", filepath.Join(trimmedDir, "morning.md"))
	if err != nil {
		return BriefingPrompts{}, err
	}
	afternoon, err := LoadNamedFile("BRIEFINGS_DIR", filepath.Join(trimmedDir, "afternoon.md"))
	if err != nil {
		return BriefingPrompts{}, err
	}
	return BriefingPrompts{
		Morning:   morning,
		Afternoon: afternoon,
	}, nil
}

// RepoBriefingsDir locates config/briefings by walking upward from the working directory to go.mod.
func RepoBriefingsDir() (string, error) {
	sysPath, err := RepoFile()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(sysPath), "briefings"), nil
}

// RepoFile locates config/system_prompt.md by walking upward from the working directory to go.mod.
func RepoFile() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("locate repo root: %w", err)
	}
	for {
		info, err := os.Stat(filepath.Join(dir, "go.mod"))
		if err == nil && info.Mode().IsRegular() {
			return filepath.Join(dir, "config", "system_prompt.md"), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("locate repo root: go.mod not found")
		}
		dir = parent
	}
}

// LoadForEval loads the prompt from SYSTEM_PROMPT_FILE when set, otherwise from RepoFile().
func LoadForEval(getenv func(string) string) (Loaded, error) {
	path := strings.TrimSpace(getenv("SYSTEM_PROMPT_FILE"))
	if path == "" {
		var err error
		path, err = RepoFile()
		if err != nil {
			return Loaded{}, err
		}
	}
	return LoadFile(path)
}
