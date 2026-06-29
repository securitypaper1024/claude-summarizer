package session

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// File describes a discovered session file on disk.
type File struct {
	Path       string    // absolute path to .jsonl
	SessionID  string    // derived from filename (without extension)
	ProjectDir string    // immediate parent directory name
	Mtime      time.Time // file modification time
	Size       int64
}

// Scan walks root and returns all *.jsonl session files. It does NOT filter by
// mtime; the caller should compare against state.
func Scan(root string) ([]File, error) {
	rootStat, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("stat session_root %s: %w", root, err)
	}
	if !rootStat.IsDir() {
		return nil, fmt.Errorf("session_root %s is not a directory", root)
	}

	var files []File
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl") {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		sessionID := strings.TrimSuffix(d.Name(), filepath.Ext(d.Name()))
		rel, _ := filepath.Rel(root, path)
		projectDir := filepath.Dir(rel)
		files = append(files, File{
			Path:       path,
			SessionID:  sessionID,
			ProjectDir: projectDir,
			Mtime:      info.ModTime(),
			Size:       info.Size(),
		})
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	return files, nil
}

// ReadModTime is a quick way to refresh mtime without re-parsing.
func ReadModTime(path string) (time.Time, error) {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}, err
	}
	return info.ModTime(), nil
}
