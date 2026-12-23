// Package hosthealth reads the host's load and available memory and decides
// whether they leave headroom to start more work.
package hosthealth

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Reader reports the 1-minute load average and the available memory in GiB.
// ok is false when the host cannot be measured.
type Reader func() (load1 float64, availGiB float64, ok bool)

// Shortfall describes why the host has no headroom, or returns "" when it
// does. A threshold of 0 is disabled, and the reader is not called when both
// are. A host that cannot be measured counts as having headroom: an unreadable
// metric must never hold work back forever.
func Shortfall(maxLoad1, minAvailMemGiB float64, read Reader) string {
	if maxLoad1 <= 0 && minAvailMemGiB <= 0 {
		return ""
	}
	load1, availGiB, ok := read()
	if !ok {
		return ""
	}
	var reasons []string
	if maxLoad1 > 0 && load1 > maxLoad1 {
		reasons = append(reasons, fmt.Sprintf("1-minute load %.2f is above max_load1 %g", load1, maxLoad1))
	}
	if minAvailMemGiB > 0 && availGiB < minAvailMemGiB {
		reasons = append(reasons, fmt.Sprintf("available memory %.2f GiB is below min_avail_mem_gib %g", availGiB, minAvailMemGiB))
	}
	return strings.Join(reasons, "; ")
}

// parseLoadAvg returns the 1-minute load from /proc/loadavg content.
func parseLoadAvg(content string) (float64, bool) {
	fields := strings.Fields(content)
	if len(fields) == 0 {
		return 0, false
	}
	load1, err := strconv.ParseFloat(fields[0], 64)
	return load1, err == nil
}

// parseMemAvailable returns MemAvailable in GiB from /proc/meminfo content.
func parseMemAvailable(r io.Reader) (float64, bool) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		value, found := strings.CutPrefix(scanner.Text(), "MemAvailable:")
		if !found {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, false
		}
		kib, err := strconv.ParseUint(fields[0], 10, 64)
		return float64(kib) / (1 << 20), err == nil
	}
	return 0, false
}
