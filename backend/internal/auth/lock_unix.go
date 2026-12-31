//go:build unix

package auth

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// lockUsers waits until no other process changes the users file. The system
// releases the lock if the process dies.
func lockUsers(dir string) (unlock func(), err error) {
	f, err := os.OpenFile(filepath.Join(dir, usersFile+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock users: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock users: %w", err)
	}
	return func() { f.Close() }, nil
}
