//go:build !linux

package hosthealth

// Read reports the host as unmeasurable: only Linux is supported.
func Read() (load1 float64, availGiB float64, ok bool) {
	return 0, 0, false
}
