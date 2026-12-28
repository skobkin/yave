//go:build !(linux || darwin || dragonfly || freebsd || netbsd || openbsd)

package filelock

// Acquire locks nothing on this platform and always succeeds.
func Acquire(string) (release func(), err error) {
	return func() {}, nil
}
