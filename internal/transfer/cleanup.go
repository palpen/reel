package transfer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pspenano/reel/internal/safefs"
	"golang.org/x/sys/unix"
)

// CleanupPolicy supplies the configuration and committed state checks. Neither
// a journal path nor a filename extension authorizes reading arbitrary media.
type CleanupPolicy struct {
	Apply       bool
	CheckSource func(path, uuid string) error
	Committed   func(path, hash string, size int64) bool
}

type Finding struct {
	Path     string
	Bytes    int64
	Eligible bool
	Reason   string
}

// Inspect scans just the locked transfer directory. No recovery folders,
// user subtrees, or legacy .tmp files are traversed.
func (o Options) Inspect(dir *os.File, policy CleanupPolicy) ([]Finding, error) {
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var findings []Finding
	seen := map[string]bool{}
	for _, entry := range entries {
		id, ok := strings.CutPrefix(entry.Name(), journalPrefix)
		if !ok {
			continue
		}
		j, err := o.readIntent(dir, id)
		if err != nil {
			findings = append(findings, Finding{Path: filepath.Join(dir.Name(), entry.Name()), Reason: err.Error()})
			continue
		}
		seen[stagePrefix+id] = true
		f, err := o.inspectOne(dir, j, policy)
		if err != nil {
			return findings, fmt.Errorf("%s: %w", j.Destination, err)
		}
		findings = append(findings, f)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".reel-removing-") {
			findings = append(findings, Finding{Path: filepath.Join(dir.Name(), entry.Name()), Reason: "interrupted removal, inspect manually"})
		}
		if strings.HasPrefix(entry.Name(), stagePrefix) && !seen[entry.Name()] {
			findings = append(findings, Finding{Path: filepath.Join(dir.Name(), entry.Name()), Reason: "no matching trusted journal"})
		}
	}
	return findings, nil
}

func (o Options) inspectOne(dir *os.File, j intent, p CleanupPolicy) (Finding, error) {
	f := Finding{Path: filepath.Join(dir.Name(), journalPrefix+j.ID)}
	stage, err := j.openStage(dir, unix.O_RDONLY)
	var stageInfo os.FileInfo
	if err == nil {
		defer stage.Close()
		stageInfo, err = stage.Stat()
		if err != nil {
			return f, err
		}
		f.Path = j.Stage
		f.Bytes = stageInfo.Size()
		if f.Bytes > j.Size {
			return f, fmt.Errorf("oversized stage")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return f, err
	}

	// Prefer a verified, committed final file. A complete stage without
	// one may be the last usable copy, even if the camera is mounted.
	reference := j.Destination
	check := func() error { return nil }
	if !p.Committed(reference, j.SHA256, j.Size) {
		if stage == nil {
			f.Reason = "no committed destination"
			return f, nil
		}
		if f.Bytes == j.Size {
			f.Reason = "complete stage awaiting recovery for " + filepath.Base(j.Destination)
			return f, nil
		}
		reference = j.Source
		check = func() error { return p.CheckSource(reference, j.SourceUUID) }
	}
	if err = o.check(); err != nil {
		return f, err
	}
	if err = check(); err != nil {
		f.Reason = err.Error()
		return f, nil
	}
	full, err := safefs.Open(reference)
	if errors.Is(err, os.ErrNotExist) {
		f.Reason = "verified copy unavailable"
		return f, nil
	}
	if err != nil {
		return f, err
	}
	defer full.Close()
	before, err := full.Stat()
	if err != nil {
		return f, err
	}
	if stage != nil && os.SameFile(before, stageInfo) {
		return f, fmt.Errorf("stage aliases reference")
	}
	hash, n, err := hashHandle(context.Background(), full)
	if err != nil {
		return f, err
	}
	if hash != j.SHA256 || n != j.Size {
		f.Reason = "reference size or checksum mismatch"
		return f, nil
	}
	if stage != nil {
		if err = comparePrefix(context.Background(), full, stage, f.Bytes); err != nil {
			f.Reason = err.Error()
			return f, nil
		}
	}
	if err = check(); err != nil {
		return f, err
	}
	if err = o.check(); err != nil {
		return f, err
	}
	if err = safefs.CheckDir(dir); err != nil {
		return f, err
	}
	current, err := o.readIntent(dir, j.ID)
	if err != nil {
		return f, err
	}
	if current != j {
		return f, fmt.Errorf("changed transfer intent")
	}
	if err = safefs.CheckNamed(full, before); err != nil {
		return f, err
	}
	if stage != nil {
		if err = safefs.CheckNamed(stage, stageInfo); err != nil {
			return f, err
		}
		if p.Apply {
			if err = safefs.RemoveOwned(dir, stage, stageInfo); err != nil {
				return f, err
			}
		}
	}
	if p.Apply {
		if err = o.retire(dir, j); err != nil {
			return f, err
		}
	}
	f.Eligible = true
	f.Reason = "verified redundant stage and records for " + filepath.Base(j.Destination)
	if stage == nil {
		f.Reason = "obsolete transfer records for " + filepath.Base(j.Destination)
	}
	return f, nil
}
