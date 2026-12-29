//go:build !linux

package pid1

// ReexecIfNeeded only applies to Linux PID namespaces.
func ReexecIfNeeded() {}
