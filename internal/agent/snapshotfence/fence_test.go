package snapshotfence

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeBackend struct {
	unitReads  int
	held       bool
	holdErr    error
	releaseErr error
}

func (b *fakeBackend) Units(context.Context, Scope) ([]Unit, error) {
	b.unitReads++

	return []Unit{{Name: "vm", OwnerUID: "owner"}}, nil
}

func (b *fakeBackend) Hold(_ context.Context, _ Request, units []Unit) error {
	if len(units) != 1 || units[0].Name != "vm" {
		return errors.New("unexpected unit set")
	}

	b.held = true

	return b.holdErr
}

func (b *fakeBackend) Verify(context.Context, Request, []Unit) error {
	if !b.held {
		return errors.New("guest is not stopped")
	}

	return nil
}

func (b *fakeBackend) Release(context.Context, Request, []Unit) error {
	b.held = false

	return b.releaseErr
}

func request(generation uint64) Request {
	return Request{
		Scope: Scope{InstallationID: "installation", NodeID: "node"}, Token: strings.Repeat("a", 64),
		Generation: generation,
	}
}

func openFence(t *testing.T, path string, backend Backend) *Fence {
	t.Helper()

	fence, err := Open(path, "physical-agent", backend)
	if err != nil {
		t.Fatal(err)
	}

	return fence
}

func TestFenceDrainsWriters(t *testing.T) {
	backend := new(fakeBackend)
	path := filepath.Join(t.TempDir(), "fence")

	fence := openFence(t, path, backend)
	defer func() { _ = fence.Close() }()

	writer, err := fence.EnterWriter(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	if err := fence.Acquire(ctx, request(1)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire with in-flight writer: %v", err)
	}

	writer()

	if backend.unitReads != 0 {
		t.Fatal("snapshot observed units before writers drained")
	}

	if err := fence.Acquire(t.Context(), request(1)); err != nil {
		t.Fatal(err)
	}

	if release, err := fence.EnterWriter(t.Context()); !errors.Is(err, ErrBusy) {
		if release != nil {
			release()
		}

		t.Fatalf("writer admitted during hold: %v", err)
	}
}

func TestFenceResumesAfterRestart(t *testing.T) {
	interrupted := errors.New("lost reply")
	backend := &fakeBackend{holdErr: interrupted, releaseErr: interrupted}
	path := filepath.Join(t.TempDir(), "fence")
	req := request(1)
	first := openFence(t, path, backend)

	if second, err := Open(path, "physical-agent", backend); err == nil {
		_ = second.Close()

		t.Fatal("second agent acquired the same state directory")
	}

	if err := first.Acquire(t.Context(), req); !errors.Is(err, interrupted) {
		t.Fatal(err)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	if moved, err := Open(path, "different-agent", backend); err == nil {
		_ = moved.Close()

		t.Fatal("an active journal was accepted for another physical agent")
	}

	resumed := openFence(t, path, backend)
	defer func() { _ = resumed.Close() }()

	backend.holdErr = nil
	if err := resumed.Acquire(t.Context(), req); err != nil || backend.unitReads != 1 {
		t.Fatalf("acquisition re-enumerated units or failed: %v, reads %d", err, backend.unitReads)
	}

	wrong := req

	wrong.InstallationID = "another-installation"
	if err := resumed.Release(t.Context(), wrong); !errors.Is(err, ErrStale) {
		t.Fatalf("wrong owner released the fence: %v", err)
	}

	if err := resumed.Release(t.Context(), req); !errors.Is(err, interrupted) {
		t.Fatal(err)
	}

	backend.releaseErr = nil

	if err := resumed.Release(t.Context(), req); err != nil {
		t.Fatal(err)
	}

	if err := resumed.Acquire(t.Context(), req); !errors.Is(err, ErrStale) {
		t.Fatalf("released operation reacquired the fence: %v", err)
	}

	if err := resumed.Acquire(t.Context(), request(2)); err != nil {
		t.Fatal(err)
	}
}

func TestResumeVMsRecoversWithWritersExcluded(t *testing.T) {
	backend := new(fakeBackend)
	path := filepath.Join(t.TempDir(), "fence")
	first := openFence(t, path, backend)
	req := request(1)

	if err := first.Acquire(t.Context(), req); err != nil {
		t.Fatal(err)
	}

	interrupted := errors.New("agent interrupted during boot")
	if err := first.Resume(t.Context(), req, func(context.Context, Request, []Unit) error {
		return interrupted
	}); !errors.Is(err, interrupted) {
		t.Fatalf("resume interruption: %v", err)
	}

	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	restarted := openFence(t, path, backend)
	defer func() { _ = restarted.Close() }()

	if release, err := restarted.EnterWriter(t.Context()); !errors.Is(err, ErrBusy) {
		if release != nil {
			release()
		}

		t.Fatalf("writer admitted during reboot recovery: %v", err)
	}

	calls := 0
	boot := func(_ context.Context, recovered Request, units []Unit) error {
		calls++

		if recovered != req || len(units) != 1 || units[0].OwnerUID != "owner" {
			t.Fatalf("recovered scope or units differ: %+v", units)
		}

		return nil
	}

	for range 2 {
		if err := restarted.Resume(t.Context(), req, boot); err != nil {
			t.Fatal(err)
		}
	}

	if calls != 1 {
		t.Fatalf("boot called %d times", calls)
	}

	release, err := restarted.EnterWriter(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	release()
}
