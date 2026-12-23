package testslots

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// errSlotHeld is what lockFile returns when another holder has the lock.
var errSlotHeld = errors.New("slot is held")

// slotMetadata is the content of a held slot file. The format is shared with
// other tools that use the same directory. It only informs a reader: the lock
// is what says whether a slot is held, so a free slot keeps its last holder's
// metadata.
type slotMetadata struct {
	Slot       int    `json:"slot"`
	PID        int    `json:"pid"`
	Label      string `json:"label"`
	CWD        string `json:"cwd"`
	Cmd        string `json:"cmd"`
	AcquiredAt string `json:"acquired_at"`
}

// FileSlot is a held slot in a lock directory shared with other processes on
// this host. The kernel drops the lock when the process dies.
type FileSlot struct {
	file *os.File
}

// Release frees the slot. It is idempotent and safe on a nil receiver.
func (s *FileSlot) Release() {
	if s == nil || s.file == nil {
		return
	}
	_ = unlockFile(s.file)
	_ = s.file.Close()
	s.file = nil
}

// TryAcquireFile takes the first free slot of slot-1.lock .. slot-<count>.lock
// in dir, creating the directory and files as needed. It never blocks: a nil
// slot with a nil error means every slot is held. A slot file that cannot be
// used is skipped, and is an error only when no slot could be tried at all.
// The files are never deleted, since removing a locked path would let a second
// holder lock its replacement.
func TryAcquireFile(dir string, count int, label, cwd string) (*FileSlot, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create test slot directory: %w", err)
	}
	var errs []error
	held := false
	for idx := 1; idx <= count; idx++ {
		file, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("slot-%d.lock", idx)), os.O_RDWR|os.O_CREATE, 0o666)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := lockFile(file); err != nil {
			_ = file.Close()
			if errors.Is(err, errSlotHeld) {
				held = true
			} else {
				errs = append(errs, fmt.Errorf("lock %s: %w", file.Name(), err))
			}
			continue
		}
		if err := writeMetadata(file, slotMetadata{
			Slot:       idx,
			PID:        os.Getpid(),
			Label:      label,
			CWD:        cwd,
			Cmd:        "no-mistakes test",
			AcquiredAt: time.Now().UTC().Format(time.RFC3339),
		}); err != nil {
			// The lock holds regardless; only the description is missing.
			slog.Warn("failed to write test slot metadata", "path", file.Name(), "error", err)
		}
		return &FileSlot{file: file}, nil
	}
	if held {
		return nil, nil
	}
	return nil, errors.Join(errs...)
}

func writeMetadata(file *os.File, meta slotMetadata) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := file.Truncate(0); err != nil {
		return err
	}
	_, err = file.WriteAt(append(data, '\n'), 0)
	return err
}
