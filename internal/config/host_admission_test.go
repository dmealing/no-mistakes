package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadGlobal_HostAdmission(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	abs := filepath.Join(t.TempDir(), "slots")
	for _, tc := range []struct {
		name string
		yaml string
		want HostAdmission
	}{
		{name: "unset", yaml: "test_slots: 2\n"},
		{name: "explicit zero", yaml: "max_load1: 0\nmin_avail_mem_gib: 0\ntest_slot_lock_dir: \"\"\ntest_slot_lock_count: 0\n"},
		{name: "thresholds", yaml: "max_load1: 32.5\nmin_avail_mem_gib: 8\n", want: HostAdmission{MaxLoad1: 32.5, MinAvailMemGiB: 8}},
		{name: "lock dir defaults the count", yaml: "test_slot_lock_dir: '" + abs + "'\n", want: HostAdmission{TestSlotLockDir: abs, TestSlotLockCount: 3}},
		{name: "lock dir with count", yaml: "test_slot_lock_dir: '" + abs + "'\ntest_slot_lock_count: 5\n", want: HostAdmission{TestSlotLockDir: abs, TestSlotLockCount: 5}},
		{name: "explicit zero count is kept", yaml: "test_slot_lock_dir: '" + abs + "'\ntest_slot_lock_count: 0\n", want: HostAdmission{TestSlotLockDir: abs}},
		{name: "home-relative lock dir", yaml: "test_slot_lock_dir: ~/slots\n", want: HostAdmission{TestSlotLockDir: filepath.Join(home, "slots"), TestSlotLockCount: 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadGlobal(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.HostAdmission != tc.want {
				t.Fatalf("host admission = %+v, want %+v", cfg.HostAdmission, tc.want)
			}
		})
	}
}

func TestLoadGlobal_RejectsInvalidHostAdmission(t *testing.T) {
	for key, values := range map[string][]string{
		"max_load1":            {"-1", "-0.5", ".nan", ".inf"},
		"min_avail_mem_gib":    {"-1", ".nan"},
		"test_slot_lock_count": {"-1"},
		"test_slot_lock_dir":   {"relative/slots"},
	} {
		for _, value := range values {
			_, err := LoadGlobalFromBytes([]byte(key + ": " + value + "\n"))
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("%s: %s: error = %v, want one naming the key", key, value, err)
			}
		}
	}
}
