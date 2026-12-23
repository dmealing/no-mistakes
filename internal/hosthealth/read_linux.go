package hosthealth

import (
	"bytes"
	"os"
)

// Read measures this host from /proc.
func Read() (load1 float64, availGiB float64, ok bool) {
	loadavg, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, 0, false
	}
	meminfo, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	load1, loadOK := parseLoadAvg(string(loadavg))
	availGiB, memOK := parseMemAvailable(bytes.NewReader(meminfo))
	return load1, availGiB, loadOK && memOK
}
