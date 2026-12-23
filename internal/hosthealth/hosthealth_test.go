package hosthealth

import (
	"strings"
	"testing"
)

func TestShortfall(t *testing.T) {
	for _, tc := range []struct {
		name            string
		maxLoad, minMem float64
		load, avail     float64
		unmeasurable    bool
		want            []string
	}{
		{name: "healthy", maxLoad: 10, minMem: 4, load: 3, avail: 8},
		{name: "exactly at both limits", maxLoad: 10, minMem: 4, load: 10, avail: 4},
		{name: "load high", maxLoad: 10, minMem: 4, load: 10.5, avail: 8, want: []string{"max_load1 10"}},
		{name: "memory low", maxLoad: 10, minMem: 4, load: 3, avail: 3.5, want: []string{"min_avail_mem_gib 4"}},
		{name: "both", maxLoad: 10, minMem: 4, load: 11, avail: 1, want: []string{"max_load1", "min_avail_mem_gib"}},
		{name: "load limit off", minMem: 4, load: 500, avail: 8},
		{name: "memory limit off", maxLoad: 10, load: 3, avail: 0.1},
		{name: "unmeasurable host has headroom", maxLoad: 10, minMem: 4, load: 500, unmeasurable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Shortfall(tc.maxLoad, tc.minMem, func() (float64, float64, bool) {
				return tc.load, tc.avail, !tc.unmeasurable
			})
			if (got == "") != (len(tc.want) == 0) {
				t.Fatalf("Shortfall = %q, want mentions of %q", got, tc.want)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Fatalf("Shortfall = %q, want it to contain %q", got, want)
				}
			}
		})
	}
}

func TestShortfallDisabledNeverReadsTheHost(t *testing.T) {
	if got := Shortfall(0, 0, func() (float64, float64, bool) {
		t.Fatal("host was read with both thresholds disabled")
		return 0, 0, false
	}); got != "" {
		t.Fatalf("Shortfall = %q, want none", got)
	}
}

func TestParseLoadAvg(t *testing.T) {
	if got, ok := parseLoadAvg("42.17 30.02 12.00 9/2100 12345\n"); !ok || got != 42.17 {
		t.Fatalf("parseLoadAvg = %v, %v", got, ok)
	}
	for _, bad := range []string{"", "high 1 1"} {
		if _, ok := parseLoadAvg(bad); ok {
			t.Fatalf("parseLoadAvg(%q) succeeded", bad)
		}
	}
}

func TestParseMemAvailable(t *testing.T) {
	const meminfo = "MemTotal:       65536000 kB\nMemFree:          100000 kB\nMemAvailable:    6291456 kB\nBuffers: 1 kB\n"
	if got, ok := parseMemAvailable(strings.NewReader(meminfo)); !ok || got != 6 {
		t.Fatalf("parseMemAvailable = %v, %v, want 6 GiB", got, ok)
	}
	for _, bad := range []string{"", "MemTotal: 1 kB\n", "MemAvailable: lots kB\n", "MemAvailable: 5 MB\n"} {
		if _, ok := parseMemAvailable(strings.NewReader(bad)); ok {
			t.Fatalf("parseMemAvailable(%q) succeeded", bad)
		}
	}
}
