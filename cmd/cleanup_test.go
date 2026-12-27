package cmd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pspenano/reel/internal/fault"
	"github.com/pspenano/reel/internal/lockfile"
	"github.com/pspenano/reel/internal/state"
	"github.com/pspenano/reel/internal/volume"
)

const chunk = 1 << 20

func artifacts(t *testing.T, dir, prefix string, n int) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, ".reel-"+prefix+"-*"))
	if err != nil || len(paths) != n {
		t.Fatalf("expected %d %s files, got %v (%v)", n, prefix, paths, err)
	}
	return paths
}

func faultOnce(t *testing.T, point string, action func() error) {
	t.Helper()
	fault.Hook = func(step string) error {
		if step == point {
			fault.Hook = nil
			return action()
		}
		return nil
	}
	t.Cleanup(func() { fault.Hook = nil })
}

func partialFixture(t *testing.T, route string) (*commandFixture, string, string, string) {
	t.Helper()
	f := commands(t)
	data := strings.Repeat("x", chunk) + "remaining bytes"
	src := filepath.Join(f.card, "clip.MP4")
	f.write(t, src, data)
	if route == "backup" {
		if err := RunImport(nil); err != nil {
			t.Fatal(err)
		}
	}
	faultOnce(t, "mid-copy", func() error { return errors.New("injected failure") })
	if code := Run([]string{route}, "test"); code != 1 {
		t.Fatalf("exit %d", code)
	}
	dir := hdManaged(f.cfg)
	if route == "import" {
		dirs, err := os.ReadDir(f.cfg.LaptopDir)
		if err != nil || len(dirs) != 1 {
			t.Fatalf("%v: %v", dirs, err)
		}
		dir = filepath.Join(f.cfg.LaptopDir, dirs[0].Name())
	}
	path := artifacts(t, dir, "stage", 1)[0]
	artifacts(t, dir, "transfer", 1)
	artifacts(t, f.local, "receipt", 1)
	requireBytes(t, path, data[:chunk])
	return f, dir, path, data
}

func TestCleanupPreviewApply(t *testing.T) {
	for _, route := range []string{"direct_backup", "import", "backup"} {
		t.Run(route, func(t *testing.T) {
			f, dir, partial, data := partialFixture(t, route)
			unrelated := filepath.Join(dir, "holiday.tmp")
			f.write(t, unrelated, "unrelated")
			legacy := filepath.Join(dir, ".reel-stage-ffffffffffffffffffffffffffffffff")
			f.write(t, legacy, "legacy")
			f.write(t, filepath.Join(dir, ".reel-transfer-ffffffffffffffffffffffffffffffff"), `{"version":1}`)
			if code := Run([]string{"cleanup"}, "test"); code != 0 {
				t.Fatalf("preview exit %d", code)
			}
			requireBytes(t, partial, data[:chunk])
			artifacts(t, dir, "transfer", 2)
			for i := 0; i < 2; i++ {
				if code := Run([]string{"cleanup", "--apply"}, "test"); code != 0 {
					t.Fatalf("apply exit %d", code)
				}
				artifacts(t, dir, "stage", 1)
				artifacts(t, dir, "transfer", 1)
				artifacts(t, f.local, "receipt", 0)
				requireBytes(t, unrelated, "unrelated")
				requireBytes(t, legacy, "legacy")
				requireBytes(t, filepath.Join(f.card, "clip.MP4"), data)
			}
		})
	}
}
func TestCleanupPreservesUncertainMedia(t *testing.T) {
	for _, problem := range []string{"source missing", "wrong bytes", "prefix", "forged journal", "no receipt", "active", "camera busy", "archive busy", "directory busy", "volume", "camera", "symlink", "hardlink", "replaced", "changed during check"} {
		t.Run(problem, func(t *testing.T) {
			f, dir, path, data := partialFixture(t, "direct_backup")
			src := filepath.Join(f.card, "clip.MP4")
			want := data[:chunk]
			mustFail := false
			switch problem {
			case "source missing":
				if err := os.Remove(src); err != nil {
					t.Fatal(err)
				}
			case "wrong bytes":
				f.write(t, src, want+"DIFFERENT BYTES")
			case "prefix":
				want = "changed"
				f.write(t, path, want)
			case "forged journal":
				journal := artifacts(t, dir, "transfer", 1)[0]
				raw, err := os.ReadFile(journal)
				if err != nil {
					t.Fatal(err)
				}
				f.write(t, journal, strings.Replace(string(raw), "clip.MP4", "else.MP4", 1))
			case "no receipt":
				if err := os.Remove(artifacts(t, f.local, "receipt", 1)[0]); err != nil {
					t.Fatal(err)
				}
			case "camera busy", "archive busy", "directory busy", "active":
				name := map[string]string{"camera busy": filepath.Join(f.card, "reel.lock"), "active": filepath.Join(f.local, "reel.lock"), "archive busy": filepath.Join(dir, ".reel-archive.lock"), "directory busy": filepath.Join(dir, "reel.lock")}[problem]
				lock, err := lockfile.AcquireExclusive(name)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Release()
				mustFail = true
			case "volume":
				f.cfg.HDVolumeUUID = "different"
				mustFail = true
			case "camera":
				original := resolveVolume
				resolveVolume = func(p string) (volume.Identity, error) {
					v, e := original(p)
					if p == f.card {
						v.UUID = "different"
					}
					return v, e
				}
			case "replaced", "symlink", "hardlink":
				if err := os.Rename(path, path+"-original"); err != nil {
					t.Fatal(err)
				}
				if problem == "symlink" {
					if err := os.Symlink(path+"-original", path); err != nil {
						t.Fatal(err)
					}
				} else if problem == "hardlink" {
					if err := os.Link(path+"-original", path); err != nil {
						t.Fatal(err)
					}
				} else {
					f.write(t, path, want)
				}
				mustFail = true
			case "changed during check":
				checkVolume = func(volume.Identity) error {
					if err := os.Rename(path, path+".saved"); err != nil {
						return err
					}
					f.write(t, path, want)
					return nil
				}
				mustFail = true
			}
			err := RunCleanup([]string{"--apply"})
			if mustFail && err == nil {
				t.Fatal("unsafe condition accepted")
			}
			requireBytes(t, path, want)
			artifacts(t, dir, "transfer", 1)
		})
	}
}
func TestResumeOnlyAppendsVerifiedSuffix(t *testing.T) {
	f, dir, path, data := partialFixture(t, "direct_backup")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writes := 0
	fault.Hook = func(point string) error {
		if point == "mid-copy" {
			writes++
		}
		return nil
	}
	if code := Run([]string{"direct_backup", "--resume"}, "test"); code != 0 {
		t.Fatalf("resume exit %d", code)
	}
	if writes != 1 {
		t.Fatalf("wrote %d chunks instead of the suffix", writes)
	}
	final := filepath.Join(dir, "clip.MP4")
	after, err := os.Stat(final)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("stage not reused", err)
	}
	requireBytes(t, final, data)
	artifacts(t, dir, "stage", 0)
	artifacts(t, dir, "transfer", 0)
	artifacts(t, f.local, "receipt", 0)
	for _, db := range []string{filepath.Join(f.local, "state.jsonl"), hdState(f.cfg)} {
		st, err := state.Load(db)
		if err != nil || st.Len() != 1 || st.All()[0].HDVerifiedAt == nil {
			t.Fatal("missing committed verification", err)
		}
	}
}
func TestResumeRejectsChangedData(t *testing.T) {
	for _, problem := range []string{"source", "prefix", "collision", "replacement", "multiple"} {
		t.Run(problem, func(t *testing.T) {
			f, dir, path, data := partialFixture(t, "direct_backup")
			want := data[:chunk]
			switch problem {
			case "source":
				f.write(t, filepath.Join(f.card, "clip.MP4"), want+"different bytes")
			case "prefix":
				want = "wrong"
				f.write(t, path, want)
			case "collision":
				f.write(t, filepath.Join(dir, "clip.MP4"), "existing")
			case "replacement":
				if err := os.Rename(path, path+".saved"); err != nil {
					t.Fatal(err)
				}
				f.write(t, path, want)
			case "multiple":
				faultOnce(t, "mid-copy", func() error { return errors.New("second failure") })
				if err := RunDirectBackup(nil); err == nil {
					t.Fatal("missing second partial")
				}
			}
			if err := RunDirectBackup([]string{"--resume"}); err == nil {
				t.Fatal("unsafe resume")
			}
			requireBytes(t, path, want)
			if problem == "collision" {
				requireBytes(t, filepath.Join(dir, "clip.MP4"), "existing")
			}
		})
	}
}
func TestCompleteStageAndObsoleteJournal(t *testing.T) {
	for _, step := range []string{"publication", "state-file-sync"} {
		t.Run(step, func(t *testing.T) {
			f := commands(t)
			src := filepath.Join(f.card, "clip.MP4")
			f.write(t, src, "original")
			dir := hdManaged(f.cfg)
			faultOnce(t, step, func() error { return errors.New("interrupted") })
			if err := RunDirectBackup(nil); err == nil {
				t.Fatal("missed interruption")
			}
			if err := RunCleanup([]string{"--apply"}); err != nil {
				t.Fatal(err)
			}
			artifacts(t, dir, "transfer", 1)
			if step == "publication" {
				requireBytes(t, artifacts(t, dir, "stage", 1)[0], "original")
			}
			if err := RunDirectBackup([]string{"--resume"}); err != nil {
				t.Fatal(err)
			}
			if err := RunCleanup([]string{"--apply"}); err != nil {
				t.Fatal(err)
			}
			artifacts(t, dir, "stage", 0)
			artifacts(t, dir, "transfer", 0)
			artifacts(t, f.local, "receipt", 0)
			requireBytes(t, filepath.Join(dir, "clip.MP4"), "original")
		})
	}
}

func TestCancelTransfer(t *testing.T) {
	for _, route := range []string{"direct_backup", "import", "backup", "resume"} {
		t.Run(route, func(t *testing.T) {
			f := commands(t)
			src := filepath.Join(f.card, "clip.MP4")
			data := strings.Repeat("z", chunk+1)
			f.write(t, src, data)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if route == "backup" {
				if err := RunImport(nil); err != nil {
					t.Fatal(err)
				}
			}
			faultOnce(t, "mid-copy", func() error { cancel(); return nil })
			var err error
			switch route {
			case "direct_backup":
				err = runDirectBackup(ctx, nil)
			case "import":
				err = runImport(ctx, nil)
			case "backup":
				err = runBackup(ctx, nil)
			case "resume":
				err = runDirectBackup(ctx, []string{"--resume"})
			}
			if commandExit(err) != 130 {
				t.Fatalf("cancellation error: %v", err)
			}
			dir := hdManaged(f.cfg)
			if route == "import" {
				entries, e := os.ReadDir(f.cfg.LaptopDir)
				if e != nil || len(entries) != 1 {
					t.Fatal(entries, e)
				}
				dir = filepath.Join(f.cfg.LaptopDir, entries[0].Name())
			}
			expected := 0
			if route == "resume" {
				expected = 1
			}
			artifacts(t, dir, "stage", expected)
			artifacts(t, dir, "transfer", expected)
			artifacts(t, f.local, "receipt", expected)
			requireBytes(t, src, data)
		})
	}
}

func TestInterruptDuringStateCommit(t *testing.T) {
	f := commands(t)
	f.write(t, filepath.Join(f.card, "clip.MP4"), "complete")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	faultOnce(t, "state-file-sync", func() error { cancel(); return nil })
	if err := runDirectBackup(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	requireBytes(t, filepath.Join(hdManaged(f.cfg), "clip.MP4"), "complete")
	for _, path := range []string{hdState(f.cfg), filepath.Join(f.local, "state.jsonl")} {
		s, err := state.Load(path)
		if err != nil || s.Len() != 1 {
			t.Fatal(err)
		}
	}
}

// Deliver a real interrupt only to an isolated fixture child.
func TestInterruptExitCode(t *testing.T) {
	if os.Getenv("REEL_SIGNAL_FIXTURE") == "1" {
		f := commands(t)
		f.write(t, filepath.Join(f.card, "clip.MP4"), strings.Repeat("z", chunk+1))
		faultOnce(t, "mid-copy", func() error {
			self, err := os.FindProcess(os.Getpid())
			if err != nil {
				return err
			}
			if err = self.Signal(os.Interrupt); err != nil {
				return err
			}
			time.Sleep(100 * time.Millisecond)
			return nil
		})
		code := Run([]string{"direct_backup"}, "test")
		artifacts(t, hdManaged(f.cfg), "stage", 0)
		if code != 130 {
			t.Fatalf("got %d", code)
		}
		return
	}
	child := exec.Command(os.Args[0], "-test.run=^TestInterruptExitCode$")
	child.Env = append(os.Environ(), "REEL_SIGNAL_FIXTURE=1")
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestCleanupUsesVerifiedFinalWithoutCamera(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(map[bool]string{false: "verified", true: "changed"}[corrupt], func(t *testing.T) {
			f, dir, path, data := partialFixture(t, "direct_backup")
			if err := RunDirectBackup(nil); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(f.card, "clip.MP4")); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(dir, "clip.MP4")
			if corrupt {
				f.write(t, dest, "changed")
			}
			if err := RunCleanup([]string{"--apply"}); err != nil {
				t.Fatal(err)
			}
			if corrupt {
				requireBytes(t, path, data[:chunk])
				requireBytes(t, dest, "changed")
			} else {
				artifacts(t, dir, "stage", 0)
				artifacts(t, dir, "transfer", 0)
				requireBytes(t, dest, data)
			}
		})
	}
}

func TestCancelRetainsChangedOrCompleteStage(t *testing.T) {
	for _, reason := range []string{"source removed", "stage replaced", "complete"} {
		t.Run(reason, func(t *testing.T) {
			f := commands(t)
			dir := hdManaged(f.cfg)
			src := filepath.Join(f.card, "clip.MP4")
			data := strings.Repeat("z", chunk+1)
			f.write(t, src, data)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			step := "mid-copy"
			if reason == "complete" {
				step = "publication"
			}
			faultOnce(t, step, func() error {
				cancel()
				switch reason {
				case "source removed":
					return os.Remove(src)
				case "stage replaced":
					p := artifacts(t, dir, "stage", 1)[0]
					if err := os.Rename(p, p+".retained"); err != nil {
						return err
					}
					f.write(t, p, "other file")
				}
				return nil
			})
			if err := runDirectBackup(ctx, nil); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			artifacts(t, dir, "transfer", 1)
			if reason == "stage replaced" {
				paths := artifacts(t, dir, "stage", 2)
				requireBytes(t, paths[0], "other file")
				requireBytes(t, paths[1], data[:chunk])
			} else {
				if reason != "complete" {
					data = data[:chunk]
				}
				requireBytes(t, artifacts(t, dir, "stage", 1)[0], data)
			}
		})
	}
}

func TestCleanupPreviewDoesNotInitialize(t *testing.T) {
	f := commands(t)
	for _, name := range []string{"", "reel.lock"} {
		if name != "" {
			f.write(t, filepath.Join(f.local, name), "")
		}
		if err := RunCleanup(nil); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{f.hd, f.card, f.cfg.LaptopDir, f.local} {
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if dir != f.local || entry.Name() != name {
					t.Fatalf("unexpected %s/%s", dir, entry.Name())
				}
			}
		}
	}
}
