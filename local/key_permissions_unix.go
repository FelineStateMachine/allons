//go:build !windows

package local

import (
	"fmt"
	"os"
)

// checkKeyPermissions refuses a world- or group-readable private key. This is
// a hard error rather than a warning: a readable replica key is a device
// identity anyone on the machine can assume, and silently continuing would
// make the signature on every future operation meaningless.
func checkKeyPermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("local: stat key %s: %w", path, err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return fmt.Errorf(
			"local: key file %s has mode %04o and is readable by other accounts. "+
				"Run: chmod 600 %s", path, mode, path)
	}
	return nil
}
