//go:build unix

package kanbanbridge

import (
	"fmt"
	"os"
	"syscall"
)

// lockLedgerFile takes the cross-process advisory lock. It blocks until the
// lock is free; the OS releases it if the process dies, so a crashed adapter
// cannot strand its siblings.
func lockLedgerFile(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("flock: %w", err)
	}
	return nil
}

func unlockLedgerFile(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		return fmt.Errorf("funlock: %w", err)
	}
	return nil
}
