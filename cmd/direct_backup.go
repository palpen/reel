package cmd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"time"

	"github.com/pspenano/reel/internal/camera"
	"github.com/pspenano/reel/internal/display"
	"github.com/pspenano/reel/internal/lockfile"
	"github.com/pspenano/reel/internal/state"
	"github.com/pspenano/reel/internal/transfer"
	"github.com/pspenano/reel/internal/volume"
)

// RunDirectBackup implements `reel direct_backup` (camera → HD, skipping laptop).
func RunDirectBackup(args []string) error { return runDirectBackup(context.Background(), args) }

func runDirectBackup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("direct_backup", flag.ContinueOnError)
	resume := fs.Bool("resume", false, "keep and resume verified partials")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unsupported arguments: %v", fs.Args())
	}

	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	hdIdentity, err := approvedHD(cfg)
	if err != nil {
		return err
	}
	cfgDir, err := configDir()
	if err != nil {
		return err
	}
	lk, err := lockfile.AcquireExclusive(filepath.Join(cfgDir, "reel.lock"))
	if err != nil {
		return err
	}
	defer lk.Release()

	archive, err := archiveLock(cfg)
	if err != nil {
		return err
	}
	defer archive.Release()

	st, err := state.Load(filepath.Join(cfgDir, "state.jsonl"))
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}

	cameras, err := detectCameras(cfg.Cameras)
	if err != nil {
		return fmt.Errorf("detect cameras: %w", err)
	}
	if len(cameras) == 0 {
		if err := mirrorStateToHD(cfg, st); err != nil {
			return fmt.Errorf("no camera; required mirror failed: %w", err)
		}
		display.Info("No camera found.")
		return nil
	}

	if len(cameras) != 1 {
		return fmt.Errorf("multiple cameras detected; connect exactly one camera")
	}
	dc := &cameras[0]
	display.Info("Camera: %s (%s)", dc.Profile.Name, dc.VolumePath)

	cameraIdentity, err := resolveVolume(dc.VolumePath)
	if err != nil {
		return err
	}
	cardLock, err := lockfile.AcquireExclusive(filepath.Join(dc.VolumePath, "reel.lock"))
	if err != nil {
		return err
	}
	defer cardLock.Release()
	files, err := dc.Walk()
	if err != nil {
		return fmt.Errorf("walk DCIM: %w", err)
	}

	for _, f := range files {
		if err := volume.Contains(dc.VolumePath, f.FullPath); err != nil {
			return err
		}
	}
	if err := validateCameraBatch(files); err != nil {
		return err
	}

	// Filter: only files without hd_path
	var toBackup []camera.File
	for _, f := range files {
		if !cfg.ShouldTransfer(f.Ext) {
			continue
		}
		existing := st.GetByParts(f.Profile.Name, f.BaseName, f.Ext)
		if existing != nil {
			if existing.CameraPath != "" && filepath.Clean(existing.CameraPath) != filepath.Clean(f.FullPath) {
				return fmt.Errorf("recording path conflicts with existing identity: %s", f.FullPath)
			}
			ok, err := validatedBackup(ctx, cfg, hdIdentity, f.FullPath, existing)
			if err != nil {
				return err
			}
			if ok {
				continue
			}
		}
		toBackup = append(toBackup, f)
	}
	if len(toBackup) == 0 {
		if err := mirrorStateToHD(cfg, st); err != nil {
			return fmt.Errorf("verified skips; required mirror failed: %w", err)
		}
		display.Info("No eligible files to back up (already backed up or excluded by transfer_extensions).")
		return nil
	}

	hdDir := hdManaged(cfg)
	options := transfer.Options{ReceiptDir: cfgDir, SourceUUID: cameraIdentity.UUID, DestinationUUID: hdIdentity.UUID, Resume: *resume, Validate: func() error {
		if err := checkVolume(cameraIdentity); err != nil {
			return err
		}
		return checkVolume(hdIdentity)
	}}

	for i, f := range toBackup {
		display.Progress("Preflight [%d/%d] %s.%s", i+1, len(toBackup), f.BaseName, f.Ext)
		if err := transfer.PreflightContext(ctx, f.FullPath, filepath.Join(hdDir, f.BaseName+"."+f.Ext), canonicalHash(st, f)); err != nil {
			return err
		}
	}
	display.ClearProgress()
	var totalBytes int64
	for _, f := range toBackup {
		totalBytes += f.Size
	}
	needed := totalBytes
	if *resume {
		needed = 0
		for _, f := range toBackup {
			n, err := options.Remaining(f.FullPath, filepath.Join(hdDir, f.BaseName+"."+f.Ext), f.Size)
			if err != nil {
				return err
			}
			needed += n
		}
	}
	if err := transfer.PreflightSpace(hdDir, needed); err != nil {
		return err
	}

	display.Info("Direct backup of %d files (%s) to %s", len(toBackup), display.Bytes(totalBytes), hdDir)

	var backed, failed int
	var interrupted error
	aborted := false
	remaining := 0
	for i, f := range toBackup {
		if ctx.Err() != nil {
			interrupted = ctx.Err()
			break
		}
		filename := f.BaseName + "." + f.Ext
		display.Progress("[%d/%d] %s", i+1, len(toBackup), filename)

		if err := checkVolume(hdIdentity); err != nil {
			return err
		}
		if err := checkVolume(cameraIdentity); err != nil {
			return err
		}
		result, err := options.Copy(ctx, f.FullPath, hdDir, filename, f.RecordedAt, canonicalHash(st, f))
		if err != nil {
			if errors.Is(err, context.Canceled) {
				interrupted = err
				break
			}
			if abort := handleTransferError(err, filename, filepath.Dir(f.FullPath), hdDir); abort {
				failed++
				aborted = true
				remaining = len(toBackup) - i - 1
				break
			}
			failed++
			continue
		}

		now := time.Now().UTC()
		row := st.GetByParts(f.Profile.Name, f.BaseName, f.Ext)
		if row == nil {
			row = &state.Row{
				CameraProfile: f.Profile.Name,
				BaseName:      f.BaseName,
				Ext:           f.Ext,
				RecordedAt:    f.RecordedAt,
				SizeBytes:     result.Bytes,
				SHA256:        result.SHA256,
				CameraPath:    f.FullPath,
				HDPath:        result.DestPath,
				BackedUpAt:    &now,
				HDVerifiedAt:  &now,
			}
		} else {
			row.HDPath = result.DestPath
			row.BackedUpAt = &now
			row.HDVerifiedAt = &now
			if row.SHA256 == "" {
				row.SHA256 = result.SHA256
			}
		}
		row.HDVolumeUUID = hdIdentity.UUID
		if err := st.Upsert(row); err != nil {
			return fmt.Errorf("stopped: %d committed, 1 published without state, %d not attempted; save %s: %w", backed, len(toBackup)-i-1, filename, err)
		}
		backed++
		if err := result.Commit(); err != nil {
			display.Warn("Verified %s; could not retire transfer records: %v", filename, err)
		}
	}
	display.ClearProgress()
	mirrorErr := mirrorStateToHD(cfg, st)
	if interrupted == nil && !aborted {
		interrupted = ctx.Err()
	}
	if interrupted != nil {
		return errors.Join(fmt.Errorf("%w; %d backed up, %d remaining", interrupted, backed, len(toBackup)-backed), mirrorErr)
	}
	if mirrorErr != nil {
		return mirrorErr
	}

	if aborted {
		return fmt.Errorf("aborted after %d backed up, %d failed, %d not attempted", backed, failed, remaining)
	}
	display.Print("Direct backup complete: %d backed up, %d failed.", backed, failed)
	return nil
}
