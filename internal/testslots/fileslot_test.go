package testslots

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func mustAcquireFile(t *testing.T, dir string, count int) *FileSlot {
	t.Helper()
	slot, err := TryAcquireFile(dir, count, "no-mistakes/feature/x", "/work/tree")
	if err != nil {
		t.Fatal(err)
	}
	if slot == nil {
		t.Fatal("no free slot")
	}
	t.Cleanup(slot.Release)
	return slot
}

func readMetadata(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatalf("metadata %q: %v", data, err)
	}
	return meta
}

func TestTryAcquireFileWritesTheSharedMetadata(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "slots")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A longer record from an earlier holder must be replaced, not overlaid.
	first := filepath.Join(dir, "slot-1.lock")
	stale := make([]byte, 4096)
	for i := range stale {
		stale[i] = 'x'
	}
	if err := os.WriteFile(first, stale, 0o666); err != nil {
		t.Fatal(err)
	}
	mustAcquireFile(t, dir, 3)

	meta := readMetadata(t, first)
	at, err := time.Parse(time.RFC3339, meta["acquired_at"].(string))
	if err != nil || at.Location() != time.UTC {
		t.Fatalf("acquired_at = %v (%v), want RFC 3339 UTC", meta["acquired_at"], err)
	}
	delete(meta, "acquired_at")
	want := map[string]any{
		"slot": float64(1), "pid": float64(os.Getpid()), "label": "no-mistakes/feature/x",
		"cwd": "/work/tree", "cmd": "no-mistakes test",
	}
	if len(meta) != len(want) {
		t.Fatalf("metadata = %v, want keys of %v plus acquired_at", meta, want)
	}
	for key, value := range want {
		if meta[key] != value {
			t.Errorf("%s = %v, want %v", key, meta[key], value)
		}
	}
}

func TestTryAcquireFileContentionAndRelease(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "slots")
	one := mustAcquireFile(t, dir, 2)
	mustAcquireFile(t, dir, 2)
	if got := readMetadata(t, filepath.Join(dir, "slot-2.lock"))["slot"]; got != float64(2) {
		t.Fatalf("second holder's slot = %v, want 2", got)
	}
	if slot, err := TryAcquireFile(dir, 2, "", ""); slot != nil || err != nil {
		t.Fatalf("full directory: slot %v, err %v, want neither", slot, err)
	}
	one.Release()
	one.Release()
	mustAcquireFile(t, dir, 2)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("slot files = %v, err %v, want only slot-1.lock and slot-2.lock", entries, err)
	}
}

// Another tool holds slot-1.lock through its own descriptor.
func TestTryAcquireFileSkipsAnExternallyHeldSlot(t *testing.T) {
	dir := t.TempDir()
	external, err := os.OpenFile(filepath.Join(dir, "slot-1.lock"), os.O_RDWR|os.O_CREATE, 0o666)
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	if err := lockFile(external); err != nil {
		t.Fatal(err)
	}
	if slot, err := TryAcquireFile(dir, 1, "", ""); slot != nil || err != nil {
		t.Fatalf("slot %v, err %v, want the only slot reported held", slot, err)
	}
	slot := mustAcquireFile(t, dir, 2)
	if filepath.Base(slot.file.Name()) != "slot-2.lock" {
		t.Fatalf("acquired %s, want slot-2.lock", slot.file.Name())
	}
	// And the other tool sees our lock.
	probe, err := os.OpenFile(slot.file.Name(), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := lockFile(probe); !errors.Is(err, errSlotHeld) {
		t.Fatalf("external lock of our slot: %v, want it held", err)
	}
}

func TestTryAcquireFileUnusableSlots(t *testing.T) {
	dir := t.TempDir()
	// A directory in a slot's place cannot be opened for writing, even by root.
	if err := os.Mkdir(filepath.Join(dir, "slot-1.lock"), 0o755); err != nil {
		t.Fatal(err)
	}
	if slot, err := TryAcquireFile(dir, 1, "", ""); slot != nil || err == nil {
		t.Fatalf("slot %v, err %v, want an error when no slot is usable", slot, err)
	}
	mustAcquireFile(t, dir, 2)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := TryAcquireFile(file, 1, "", ""); err == nil {
		t.Fatal("a file as the slot directory was accepted")
	}
}
