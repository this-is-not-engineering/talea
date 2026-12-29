package gitcopy

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// limit sets from outside what a started git may use; its children inherit it.
func limit(pid int, data uint64) error {
	// Best effort: when memory is short, the kernel then ends git and not the server.
	os.WriteFile("/proc/"+strconv.Itoa(pid)+"/oom_score_adj", []byte("500"), 0)
	if data == 0 {
		return nil
	}
	err := unix.Prlimit(pid, unix.RLIMIT_DATA, &unix.Rlimit{Cur: data, Max: data}, nil)
	if err != nil && !errors.Is(err, unix.ESRCH) { // ESRCH: git has ended already
		return fmt.Errorf("limit the memory of git: %w", err)
	}
	return nil
}
