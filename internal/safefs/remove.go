package safefs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// CheckNamed verifies the retained file still has one link at its expected
// name, with the identity and metadata observed before a long operation.
func CheckNamed(f *os.File, before os.FileInfo) error {
	current, err := Open(f.Name())
	if err != nil {
		return err
	}
	defer current.Close()
	return checkInfo(current, before)
}

func checkInfo(f *os.File, before os.FileInfo) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, before) || info.Size() != before.Size() || !info.ModTime().Equal(before.ModTime()) {
		return fmt.Errorf("file changed: %s", f.Name())
	}
	return nil
}

// RemoveOwned is only for verified, disposable transfer artifacts. Claim the
// name with an exclusive rename, then recheck the moved file before unlinking.
// A replacement racing the rename is returned without overwriting anything.
func RemoveOwned(dir, f *os.File, before os.FileInfo) error {
	if filepath.Dir(f.Name()) != dir.Name() {
		return fmt.Errorf("wrong parent for %s", f.Name())
	}
	if err := CheckDir(dir); err != nil {
		return err
	}
	if err := CheckNamed(f, before); err != nil {
		return err
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return err
	}
	name := filepath.Base(f.Name())
	claimed := ".reel-removing-" + hex.EncodeToString(token[:])
	if err := RenameExclusive(dir, name, dir, claimed); err != nil {
		return err
	}
	restore := func(cause error) error {
		if err := RenameExclusive(dir, claimed, dir, name); err != nil {
			return errors.Join(cause, fmt.Errorf("inspect %s: %w", filepath.Join(dir.Name(), claimed), err))
		}
		return errors.Join(cause, dir.Sync())
	}
	moved, err := OpenAt(dir, claimed, unix.O_RDONLY, 0)
	if err != nil {
		return restore(err)
	}
	defer moved.Close()
	if err = checkInfo(moved, before); err != nil {
		return restore(err)
	}
	if err = unix.Unlinkat(int(dir.Fd()), claimed, 0); err != nil {
		return restore(err)
	}
	return dir.Sync()
}
