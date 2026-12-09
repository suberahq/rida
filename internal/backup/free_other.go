//go:build !(darwin || linux || freebsd)

package backup

func freeSpace(string) (int64, bool) { return 0, false }
