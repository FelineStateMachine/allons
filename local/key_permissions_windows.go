//go:build windows

package local

// Windows access control is expressed through ACLs, not Unix permission bits.
// os.FileMode therefore reports regular files as 0666 even when access is
// restricted, and chmod cannot turn that synthetic value into 0600.
func checkKeyPermissions(string) error {
	return nil
}
