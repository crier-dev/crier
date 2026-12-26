//go:build unix

package kanbanbridge

import (
	"errors"
	"os"
	"syscall"
)

// checkPolicyOwner rejects a policy file not owned by the invoking user or
// root: an administrator policy writable/readable through another account's
// ownership is not a trusted configuration source.
func checkPolicyOwner(path string, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if st.Uid != uint32(os.Geteuid()) && st.Uid != 0 {
		return errors.New("policy file must be owned by the invoking user or root")
	}
	return nil
}
