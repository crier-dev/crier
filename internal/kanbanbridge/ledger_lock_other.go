//go:build !unix

package kanbanbridge

import (
	"errors"
	"os"
)

// Non-unix platforms have no advisory-flock seam in this build; the bridge
// refuses to arm rather than run without the cross-process serialization the
// contract requires (§F6.2).
func lockLedgerFile(f *os.File) error {
	_ = f
	return errors.New("ledger cross-process lock unsupported on this platform")
}

func unlockLedgerFile(f *os.File) error {
	_ = f
	return nil
}
