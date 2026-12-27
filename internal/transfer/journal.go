package transfer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/pspenano/reel/internal/fault"
	"github.com/pspenano/reel/internal/lockfile"
	"github.com/pspenano/reel/internal/safefs"
	"golang.org/x/sys/unix"
)

const (
	stagePrefix   = ".reel-stage-"
	journalPrefix = ".reel-transfer-"
	receiptPrefix = ".reel-receipt-"
	maxJournal    = 64 << 10
)

var tokenPattern = regexp.MustCompile("^[0-9a-f]{32}$")

// Options binds an operation to the command's checked volumes. Empty UUIDs
// denote the local laptop. The local receipt authenticates the archive's
// otherwise untrusted journal without changing the tracking database.
type Options struct {
	ReceiptDir      string
	SourceUUID      string
	DestinationUUID string
	Resume          bool
	Validate        func() error
}

func (o Options) check() error {
	if o.Validate != nil {
		return o.Validate()
	}
	return nil
}

type intent struct {
	Version         int       `json:"version"`
	ID              string    `json:"id"`
	Created         time.Time `json:"created"`
	Source          string    `json:"source"`
	Destination     string    `json:"destination"`
	Stage           string    `json:"stage"`
	SourceUUID      string    `json:"source_uuid"`
	DestinationUUID string    `json:"destination_uuid"`
	StageInode      uint64    `json:"stage_inode"`
	JournalInode    uint64    `json:"journal_inode"`
	SHA256          string    `json:"sha256"`
	Size            int64     `json:"size"`
}

func inode(f *os.File) (uint64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Sys().(*syscall.Stat_t).Ino, nil
}

func writeRecord(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

func (o Options) begin(dir, out *os.File, src string, result *Result) (intent, error) {
	var j intent
	if err := fault.Check("transfer-intent"); err != nil {
		return j, err
	}
	id := strings.TrimPrefix(filepath.Base(out.Name()), stagePrefix)
	journal, err := safefs.OpenAt(dir, journalPrefix+id, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
	if err != nil {
		return j, err
	}
	defer journal.Close()
	stageInode, err := inode(out)
	if err != nil {
		return j, err
	}
	journalInode, err := inode(journal)
	if err != nil {
		return j, err
	}
	j = intent{
		Version: 2, ID: id, Created: time.Now().UTC(),
		Source: src, Destination: result.DestPath, Stage: out.Name(),
		SourceUUID: o.SourceUUID, DestinationUUID: o.DestinationUUID,
		StageInode: stageInode, JournalInode: journalInode,
		SHA256: result.SHA256, Size: result.Bytes,
	}
	data, err := json.Marshal(j)
	if err != nil {
		return j, err
	}
	data = append(data, '\n')
	if err = writeRecord(journal, data); err != nil {
		return j, err
	}
	if err = journal.Close(); err != nil {
		return j, err
	}
	if err = dir.Sync(); err != nil {
		return j, err
	}
	if o.ReceiptDir != "" {
		local, err := safefs.OpenDir(o.ReceiptDir, false)
		if err != nil {
			return j, err
		}
		defer local.Close()
		receipt, err := safefs.OpenAt(local, receiptPrefix+id, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0600)
		if err != nil {
			return j, err
		}
		defer receipt.Close()
		if err = writeRecord(receipt, data); err != nil {
			return j, err
		}
		if err = receipt.Close(); err != nil {
			return j, err
		}
		if err = local.Sync(); err != nil {
			return j, err
		}
	}
	return j, nil
}

// readIntent never follows a path supplied by a journal. Both records must
// match byte for byte, including the random token and original file IDs.
func (o Options) readIntent(dir *os.File, id string) (intent, error) {
	var j intent
	if !tokenPattern.MatchString(id) || o.ReceiptDir == "" {
		return j, fmt.Errorf("missing ownership information")
	}
	f, err := safefs.OpenAt(dir, journalPrefix+id, unix.O_RDONLY, 0)
	if err != nil {
		return j, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxJournal+1))
	if err != nil {
		return j, err
	}
	if len(data) > maxJournal || json.Unmarshal(data, &j) != nil || j.Version != 2 || j.ID != id || j.Size < 0 || len(j.SHA256) != 64 ||
		j.Stage != filepath.Join(dir.Name(), stagePrefix+id) || filepath.Dir(j.Destination) != dir.Name() ||
		j.Destination != filepath.Clean(j.Destination) || !filepath.IsAbs(j.Source) || j.Source != filepath.Clean(j.Source) ||
		strings.HasPrefix(strings.ToLower(filepath.Base(j.Destination)), ".reel-") || j.DestinationUUID != o.DestinationUUID {
		return j, fmt.Errorf("legacy, invalid or wrong-volume journal")
	}
	ino, err := inode(f)
	if err != nil || ino != j.JournalInode {
		return j, fmt.Errorf("journal identity changed")
	}
	receipt, err := safefs.Open(filepath.Join(o.ReceiptDir, receiptPrefix+id))
	if err != nil {
		return j, fmt.Errorf("local receipt unavailable: %w", err)
	}
	defer receipt.Close()
	local, err := io.ReadAll(io.LimitReader(receipt, maxJournal+1))
	canonical, marshalErr := json.Marshal(j)
	if err != nil || marshalErr != nil || !bytes.Equal(data, local) || !bytes.Equal(data, append(canonical, '\n')) {
		return j, fmt.Errorf("journal differs from local receipt")
	}
	return j, nil
}

func (j intent) openStage(dir *os.File, flags int) (*os.File, error) {
	stage, err := safefs.OpenAt(dir, stagePrefix+j.ID, flags, 0)
	if err != nil {
		return nil, err
	}
	ino, err := inode(stage)
	if err != nil || ino != j.StageInode {
		stage.Close()
		return nil, fmt.Errorf("staging file identity changed")
	}
	return stage, nil
}

func removeRecord(dir *os.File, name string, j intent) error {
	f, err := safefs.OpenAt(dir, name, unix.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	expected, err := json.Marshal(j)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxJournal+1))
	if err != nil || !bytes.Equal(data, append(expected, '\n')) {
		return fmt.Errorf("changed transfer record: %s", name)
	}
	if name == journalPrefix+j.ID && info.Sys().(*syscall.Stat_t).Ino != j.JournalInode {
		return fmt.Errorf("replaced transfer journal")
	}
	return safefs.RemoveOwned(dir, f, info)
}

func (o Options) retire(dir *os.File, j intent) error {
	if err := o.check(); err != nil {
		return err
	}
	current, err := o.readIntent(dir, j.ID)
	if err != nil {
		return err
	}
	if current != j {
		return fmt.Errorf("transfer journal changed")
	}
	stage, err := safefs.OpenAt(dir, stagePrefix+j.ID, unix.O_RDONLY, 0)
	if err == nil {
		stage.Close()
		return fmt.Errorf("stage still present")
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	local, err := safefs.OpenDir(o.ReceiptDir, false)
	if err != nil {
		return err
	}
	defer local.Close()
	if err = removeRecord(dir, journalPrefix+j.ID, j); err != nil {
		return err
	}
	return removeRecord(local, receiptPrefix+j.ID, j)
}

// Commit is called only after the verified publication has durable local state.
func (r *Result) Commit() error {
	if r.journal.ID == "" || r.options.ReceiptDir == "" {
		return nil
	}
	dir, err := safefs.OpenDir(filepath.Dir(r.DestPath), false)
	if err != nil {
		return err
	}
	defer dir.Close()
	lock, err := lockfile.TryExisting(filepath.Join(dir.Name(), "reel.lock"))
	if err != nil {
		return err
	}
	defer lock.Release()
	return r.options.retire(dir, r.journal)
}
