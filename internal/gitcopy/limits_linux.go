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

// memoryLimit is RLIMIT_DATA of the git programs of one import: a quarter of the
// machine, because two can run at once.
func memoryLimit() uint64 {
	var s unix.Sysinfo_t
	if err := unix.Sysinfo(&s); err != nil {
		return 0
	}
	return uint64(s.Totalram) * uint64(s.Unit) / 4
}
