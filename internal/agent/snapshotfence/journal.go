package snapshotfence

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sync/semaphore"
)

func Open(path, agentID string, backend Backend) (*Fence, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !validID(agentID) || backend == nil {
		return nil, ErrInvalid
	}

	process, err := lockFile(path + ".lock")
	if err != nil {
		return nil, err
	}

	current, err := readState(path, agentID)
	if err != nil {
		return nil, errors.Join(err, process.Close())
	}

	return &Fence{
		gate: semaphore.NewWeighted(
			slots,
		), path: path, agentID: agentID, process: process, backend: backend, current: current,
	}, nil
}

func lockFile(path string) (*os.File, error) {
	// The lock inode remains in place for the lifetime of this inventory.
	process, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open snapshot agent lock: %w", err)
	}

	st, err := process.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return nil, errors.Join(errors.New("snapshot agent lock must be a regular file"), err, process.Close())
	}

	if err := syscall.Flock(int(process.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("exclusive snapshot agent lock: %w", err), process.Close())
	}

	return process, nil
}

func readState(path, agentID string) (state, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return state{}, nil
	}

	if err != nil {
		return state{}, fmt.Errorf("read snapshot fence: %w", err)
	}

	defer func() { _ = file.Close() }()

	st, err := file.Stat()
	if err != nil {
		return state{}, err
	}

	const maxJournalSize = 1 << 20

	if !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 || st.Size() > maxJournalSize {
		return state{}, errors.New("invalid snapshot fence journal file")
	}

	var current state

	dec := json.NewDecoder(io.LimitReader(file, maxJournalSize))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&current); err != nil {
		return state{}, fmt.Errorf("decode snapshot fence: %w", err)
	}

	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return state{}, errors.New("trailing data in snapshot fence journal")
	}

	switch current.Phase {
	case Acquiring, Held, Releasing, Released, Resuming:
	default:
		return state{}, errors.New("invalid snapshot fence phase")
	}

	if current.AgentID != agentID || !current.Request.valid() {
		return state{}, errors.New("invalid snapshot fence journal identity")
	}

	if current.Resumed && current.Phase != Released {
		return state{}, errors.New("invalid snapshot resume journal")
	}

	return current, nil
}

func (f *Fence) save(current state) error {
	current.AgentID = f.agentID

	if err := writeState(f.path, current); err != nil {
		// Once a journal write fails, stop admission until the file can be
		// reopened. A rename may have completed before an fsync error.
		f.fault = err

		return err
	}

	f.current = current

	return nil
}

func writeState(path string, value state) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()

	temp, err := os.CreateTemp(filepath.Dir(path), ".snapshot-fence.*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temp.Name()) }()

	if err := json.NewEncoder(temp).Encode(value); err != nil {
		return errors.Join(err, temp.Close())
	}

	if err := errors.Join(temp.Sync(), temp.Close()); err != nil {
		return err
	}

	if err := os.Rename(temp.Name(), path); err != nil {
		return err
	}

	return dir.Sync()
}
