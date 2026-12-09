package threads

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/therealshek/enma-harness/config"
)

// SaveToolResult writes a private, immutable result before its path is published in the log.
func (s *Store) SaveToolResult(id string, sequence int64, output string) (string, error) {
	root, err := s.openResultThread(id)
	if err != nil {
		return "", err
	}
	defer root.Close()

	if err := root.Mkdir(config.ToolResultsDirName, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}

	path := fmt.Sprintf("%s/%06d.log", config.ToolResultsDirName, sequence)

	file, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		if _, err := s.ReadToolResult(id, path, output); err != nil {
			return "", err
		}

		return path, nil
	}

	if err != nil {
		return "", err
	}

	_, writeErr := io.WriteString(file, output)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", errors.Join(err, root.Remove(path))
	}

	return path, nil
}

// ReadToolResult reads a recorded path and verifies it still matches the event.
func (s *Store) ReadToolResult(id, path, expected string) (string, error) {
	name, ok := strings.CutPrefix(path, config.ToolResultsDirName+"/")
	number, suffix := strings.CutSuffix(name, ".log")

	sequence, err := strconv.ParseInt(number, 10, 64)
	if !ok || !suffix || err != nil || sequence <= 0 || fmt.Sprintf("%06d.log", sequence) != name {
		return "", errors.New("invalid saved result path")
	}

	root, err := s.openResultThread(id)
	if err != nil {
		return "", err
	}
	defer root.Close()

	// Lstat rejects special files and refuses symlink aliases for result files.
	info, err := root.Lstat(path)
	if err != nil {
		return "", err
	}

	if !info.Mode().IsRegular() || info.Size() != int64(len(expected)) {
		return "", errors.New("saved result does not match the recorded tool output")
	}

	file, err := root.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	body, err := io.ReadAll(io.LimitReader(file, int64(len(expected))+1))
	if err != nil {
		return "", err
	}

	if string(body) != expected {
		return "", errors.New("saved result does not match the recorded tool output")
	}

	return string(body), nil
}

// openResultThread keeps archive operations beneath the configured store.
func (s *Store) openResultThread(id string) (*os.Root, error) {
	if !filepath.IsLocal(id) || filepath.Base(id) != id || id == "." {
		return nil, errors.New("invalid thread ID for saved results")
	}

	base, err := os.OpenRoot(s.BaseDir)
	if err != nil {
		return nil, err
	}
	defer base.Close()

	return base.OpenRoot(id)
}
