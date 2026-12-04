// Package legacy carries state over from the time the service was called
// diapason-uploader.
package legacy

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Rename moves dir/old to dir/new, unless there is nothing to move or the new
// file already exists.
func Rename(dir, old, new string) error {
	target := filepath.Join(dir, new)
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	err := os.Rename(filepath.Join(dir, old), target)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("carry over %s: %w", old, err)
	}
	return nil
}
