package gitcopy

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// dropRefLocks removes the lock files of refs that a killed git left, or that
// were there at a power loss: with one of them the copy never follows the rows
// again. None can be in use. Every git that writes refs runs under the mutex of
// the repository, which the caller holds, and one of an earlier server has ended
// before this server got the lock of data_dir (servers.md, "Old git
// processes"). No ref name ends in ".lock".
func dropRefLocks(dir string) error {
	for _, name := range []string{"HEAD.lock", "packed-refs.lock", "packed-refs.new"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return filepath.WalkDir(filepath.Join(dir, "refs"), func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || !strings.HasSuffix(path, ".lock") {
			return err
		}
		return os.Remove(path)
	})
}
