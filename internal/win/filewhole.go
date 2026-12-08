//go:build windows

package win

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// writeFileWhole replaces a file in one step, as internal/host's does for
// its own: the new content goes to a file of its own beside it, is flushed
// to the disk, and that file is renamed over the old one. A crash or power
// cut leaves the old file or the new one, never half of the new one, nor
// one of zeros (the rename can reach the disk before the data, which is why
// the flush comes first). os.WriteFile cut the old file short first, and
// what Windows had not written back by then was lost with it: a desktop.json
// of zeros has the icons' layout lost, a modes.json of zeros the driver
// reloaded for every phone size it offered.
func writeFileWhole(path string, b []byte) error {
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = renameInUse(tmp, path, renameTries, renamePause)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// A rename that finds either file in use is tried again, renameTries times
// in all, renamePause apart: a virus scanner may be reading the file just
// written, or someone the old one, without letting it be renamed meanwhile.
const (
	renameTries = 10
	renamePause = 50 * time.Millisecond
)

// renameInUse renames from to to, trying again while either is in use.
func renameInUse(from, to string, tries int, pause time.Duration) error {
	var err error
	for i := 0; i < tries; i++ {
		if i > 0 {
			time.Sleep(pause)
		}
		if err = os.Rename(from, to); err == nil || !inUse(err) {
			return err
		}
	}
	return err
}

// inUse reports whether a file operation failed because someone else has
// the file open (or it cannot be had for that at all: a folder in the way
// says the same).
func inUse(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
