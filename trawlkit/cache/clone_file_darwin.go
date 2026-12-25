package cache

import "golang.org/x/sys/unix"

// cloneFile makes target a copy-on-write clone of source. It takes no time and
// writes no data, whatever the size, but works only inside one APFS volume.
func cloneFile(source, target string) error {
	return unix.Clonefile(source, target, unix.CLONE_NOOWNERCOPY)
}
