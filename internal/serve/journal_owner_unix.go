//go:build unix

package serve

import (
	"fmt"
	"io/fs"
	"math"
	"os"
	"syscall"
)

func validateJournalDirOwner(info fs.FileInfo) error {
	uid := os.Geteuid()
	if uid < 0 || uint64(uid) > math.MaxUint32 {
		return fmt.Errorf("effective uid %d out of range", uid)
	}
	return validateJournalDirOwnerAs(info, uint32(uid))
}

func validateJournalDirOwnerAs(info fs.FileInfo, want uint32) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot inspect owner")
	}
	if stat.Uid != want {
		return fmt.Errorf("owned by uid %d, want effective uid %d", stat.Uid, want)
	}
	return nil
}
