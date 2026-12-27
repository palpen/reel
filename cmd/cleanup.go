package cmd

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pspenano/reel/internal/config"
	"github.com/pspenano/reel/internal/display"
	"github.com/pspenano/reel/internal/lockfile"
	"github.com/pspenano/reel/internal/safefs"
	"github.com/pspenano/reel/internal/state"
	"github.com/pspenano/reel/internal/transfer"
	"github.com/pspenano/reel/internal/volume"
)

func RunCleanup(args []string) error {
	fs := flag.NewFlagSet("cleanup", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "remove only verified redundant transfer artifacts")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unsupported arguments: %v", fs.Args())
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	local, err := configDir()
	if err != nil {
		return err
	}
	// The preview must not initialize any locks, archive markers or folders.
	lk, err := lockfile.TryExisting(filepath.Join(local, "reel.lock"))
	if errors.Is(err, os.ErrNotExist) {
		display.Info("No local transfer lock. Nothing can be safely reclaimed.")
		return nil
	}
	if err != nil {
		return err
	}
	defer lk.Release()
	st, err := state.Load(filepath.Join(local, "state.jsonl"))
	if err != nil {
		return err
	}
	c := cleanup{cfg: cfg, local: local, apply: *apply, rows: st.All()}
	if err = c.scanArchive(); err != nil {
		return err
	}
	if err = c.scanImports(); err != nil {
		return err
	}
	if *apply {
		display.Print("Removed %d redundant transfers (%s). Retained %d entries.", c.count, display.Bytes(c.bytes), c.kept)
	} else {
		display.Print("Preview: %d removable transfers (%s), %d retained entries. No changes made.", c.count, display.Bytes(c.bytes), c.kept)
		if c.count > 0 {
			display.Print("Run reel cleanup --apply to recheck and remove them.")
		}
	}
	return nil
}

type cleanup struct {
	cfg         *config.Config
	local       string
	rows        []*state.Row
	apply       bool
	count, kept int
	bytes       int64
}

func (c *cleanup) scanArchive() error {
	root := hdRoot(c.cfg)
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		display.Info("Backup drive offline. Checking laptop imports only.")
		return nil
	}
	id, err := approvedHD(c.cfg)
	if err != nil {
		return err
	}
	hd, err := safefs.OpenDir(root, false)
	if err != nil {
		return err
	}
	defer hd.Close()
	dir, err := safefs.OpenBeneath(hd, c.cfg.HDDir, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	lk, err := lockfile.TryExisting(filepath.Join(dir.Name(), ".reel-archive.lock"))
	if errors.Is(err, os.ErrNotExist) {
		return checkUnlocked(dir)
	}
	if err != nil {
		return err
	}
	defer lk.Release()
	marker, err := safefs.Open(filepath.Join(dir.Name(), ".reel-protocol.json"))
	if err != nil {
		return err
	}
	defer marker.Close()
	data, err := io.ReadAll(io.LimitReader(marker, int64(len(safefs.Protocol)+1)))
	if err != nil {
		return err
	}
	if string(data) != safefs.Protocol {
		return fmt.Errorf("unrecognized archive protocol")
	}
	return c.scan(dir, transfer.Options{ReceiptDir: c.local, DestinationUUID: id.UUID, Validate: func() error { return checkVolume(id) }})
}

func (c *cleanup) scanImports() error {
	root, err := safefs.OpenDir(c.cfg.LaptopDir, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := root.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := time.Parse("2006-01-02_150405", entry.Name()); err != nil {
			continue
		}
		dir, err := safefs.OpenBeneath(root, entry.Name(), false)
		if err != nil {
			return err
		}
		err = c.scan(dir, transfer.Options{ReceiptDir: c.local, Validate: func() error { return safefs.CheckDir(root) }})
		dir.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// Folders without Reel artifacts need no initialization. If artifacts exist
// but the permanent lock is missing, surface the problem instead of skipping.
func checkUnlocked(dir *os.File) error {
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".reel-stage-") || strings.HasPrefix(e.Name(), ".reel-transfer-") {
			return fmt.Errorf("missing transfer lock in %s; preserving artifacts", dir.Name())
		}
	}
	return nil
}

func (c *cleanup) scan(dir *os.File, options transfer.Options) error {
	// Match transfer lock order. A source can also be in use by Reel on
	// another configuration, even when the local and archive locks are free.
	cameras, err := detectCameras(c.cfg.Cameras)
	if err != nil {
		return err
	}
	locked := make(map[string]bool)
	for _, cam := range cameras {
		if locked[cam.VolumePath] {
			continue
		}
		card, err := lockfile.TryExisting(filepath.Join(cam.VolumePath, "reel.lock"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		defer card.Release()
		locked[cam.VolumePath] = true
	}
	lk, err := lockfile.TryExisting(filepath.Join(dir.Name(), "reel.lock"))
	if errors.Is(err, os.ErrNotExist) {
		return checkUnlocked(dir)
	}
	if err != nil {
		return err
	}
	defer lk.Release()
	committed := func(path, hash string, size int64) bool {
		for _, r := range c.rows {
			if r.SHA256 != hash || r.SizeBytes != size {
				continue
			}
			if options.DestinationUUID == "" && r.LaptopPath == path && r.ImportedAt != nil {
				return true
			}
			if options.DestinationUUID != "" && r.HDPath == path && r.HDVolumeUUID == options.DestinationUUID && r.HDVerifiedAt != nil {
				return true
			}
		}
		return false
	}
	checkSource := func(path, uuid string) error {
		if uuid == "" {
			return volume.Contains(c.cfg.LaptopDir, path)
		}
		for _, camera := range cameras {
			if !locked[camera.VolumePath] {
				continue
			}
			if err := volume.Contains(camera.DCIMPath, path); err != nil {
				continue
			}
			id, err := resolveVolume(camera.VolumePath)
			if err != nil {
				return err
			}
			if id.UUID == uuid {
				return volume.Contains(camera.VolumePath, path)
			}
		}
		return fmt.Errorf("original camera unavailable or changed")
	}
	findings, err := options.Inspect(dir, transfer.CleanupPolicy{Apply: c.apply, CheckSource: checkSource, Committed: committed})
	for _, f := range findings {
		action := "Keep"
		if f.Eligible {
			c.count++
			c.bytes += f.Bytes
			action = "Would remove"
			if c.apply {
				action = "Removed"
			}
		} else {
			c.kept++
		}
		display.Print("%s: %s (%s) — %s", action, f.Path, display.Bytes(f.Bytes), f.Reason)
	}
	return err
}
