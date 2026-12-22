// Package snapshotfence coordinates disk maintenance with HostAgent writers.
package snapshotfence

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sync/semaphore"
)

var (
	ErrInvalid = errors.New("invalid snapshot fence request")
	ErrBusy    = errors.New("HostAgent snapshot fence is active")
	ErrStale   = errors.New("snapshot fence identity or generation does not match")
)

type Scope struct {
	InstallationID string
	NodeID         string
}

// Request identifies an attempt. Generation increases for every new fence on
// the node and Token remains stable across retries of that attempt.
type Request struct {
	Scope
	Token      string
	Generation uint64
}

type Phase string

const (
	Acquiring Phase = "acquiring"
	Held      Phase = "held"
	Releasing Phase = "releasing"
	Released  Phase = "released"
	Resuming  Phase = "resuming"
)

type Unit struct {
	Name      string
	OwnerUID  string
	APISocket string
}

type Backend interface {
	Units(context.Context, Scope) ([]Unit, error)
	Hold(context.Context, Request, []Unit) error
	Verify(context.Context, Request, []Unit) error
	Release(context.Context, Request, []Unit) error
}

type state struct {
	AgentID string
	Request Request
	Units   []Unit
	Phase   Phase
	Resumed bool
}

type Status struct {
	Generation uint64
	Phase      Phase
}

// An exclusive operation takes all slots and thus drains existing writers
// before recording an intent. Normal writers remain concurrent.
const slots = 1 << 20

type Fence struct {
	gate    *semaphore.Weighted
	path    string
	agentID string
	process *os.File
	backend Backend
	current state
	fault   error
}

func (f *Fence) Close() error {
	return f.process.Close()
}

// EnterWriter keeps the request in flight until the caller invokes the
// returned release function. The caller must acquire before making effects.
func (f *Fence) EnterWriter(ctx context.Context) (func(), error) {
	if err := f.gate.Acquire(ctx, 1); err != nil {
		return nil, err
	}

	if f.fault != nil || f.active() {
		f.gate.Release(1)
		return nil, ErrBusy
	}

	return func() { f.gate.Release(1) }, nil
}

func (f *Fence) Status(ctx context.Context) (Status, error) {
	if err := f.lock(ctx); err != nil {
		return Status{}, err
	}
	defer f.gate.Release(slots)

	return Status{Generation: f.current.Request.Generation, Phase: f.current.Phase}, nil
}

func (f *Fence) Acquire(ctx context.Context, req Request) error {
	if err := f.lockRequest(ctx, req); err != nil {
		return err
	}
	defer f.gate.Release(slots)

	switch {
	case req == f.current.Request && f.current.Phase == Held:
		return f.backend.Verify(ctx, req, f.current.Units)
	case req == f.current.Request && f.current.Phase == Acquiring:
		// Replay an interrupted acquisition using the durable unit set.
	case f.active():
		return ErrBusy
	case req.Generation-1 != f.current.Request.Generation:
		return ErrStale
	default:
		units, err := f.backend.Units(ctx, req.Scope)
		if err != nil {
			return err
		}

		if err := f.save(state{Request: req, Phase: Acquiring, Units: units}); err != nil {
			return err
		}
	}

	if err := f.backend.Hold(ctx, req, f.current.Units); err != nil {
		return err
	}

	if err := f.backend.Verify(ctx, req, f.current.Units); err != nil {
		return err
	}

	next := f.current
	next.Phase = Held

	return f.save(next)
}

func (f *Fence) WithHeld(ctx context.Context, req Request, fn func(context.Context) error) error {
	if err := f.lockRequest(ctx, req); err != nil {
		return err
	}
	defer f.gate.Release(slots)

	if f.current.Request != req || f.current.Phase != Held {
		return ErrStale
	}

	if err := f.backend.Verify(ctx, req, f.current.Units); err != nil {
		return err
	}

	return fn(ctx)
}

func (f *Fence) Release(ctx context.Context, req Request) error {
	if err := f.lockRequest(ctx, req); err != nil {
		return err
	}
	defer f.gate.Release(slots)

	if f.current.Request != req {
		return ErrStale
	}

	if f.current.Phase == Released {
		return nil
	}

	if f.current.Phase == Resuming {
		return ErrBusy
	}

	if f.current.Phase != Releasing {
		// Commit the release before changing any systemd guards. A client
		// must finish capture before asking to release the held state.
		next := f.current

		next.Phase = Releasing
		if err := f.save(next); err != nil {
			return err
		}
	}

	if err := f.backend.Release(ctx, req, f.current.Units); err != nil {
		return err
	}

	return f.save(state{Request: req, Phase: Released})
}

// Resume reopens the start guards of the exact fenced set and boots those
// guests while ordinary writers remain excluded. Release never boots guests.
func (f *Fence) Resume(
	ctx context.Context,
	req Request,
	boot func(context.Context, Request, []Unit) error,
) error {
	if boot == nil {
		return ErrInvalid
	}

	if err := f.lockRequest(ctx, req); err != nil {
		return err
	}

	defer f.gate.Release(slots)

	if f.current.Request != req {
		return ErrStale
	}

	switch f.current.Phase {
	case Released:
		if f.current.Resumed {
			return nil
		}

		return ErrStale
	case Held, Acquiring:
		next := f.current
		next.Phase = Resuming

		if err := f.save(next); err != nil {
			return err
		}
	case Resuming:
		// Replay using the original fenced units and token.
	default:
		return ErrBusy
	}

	if err := f.backend.Release(ctx, req, f.current.Units); err != nil {
		return err
	}

	if err := boot(ctx, req, f.current.Units); err != nil {
		return err
	}

	return f.save(state{Request: req, Phase: Released, Resumed: true})
}

func (f *Fence) lockRequest(ctx context.Context, req Request) error {
	if !req.valid() {
		return ErrInvalid
	}

	return f.lock(ctx)
}

func (f *Fence) lock(ctx context.Context) error {
	if err := f.gate.Acquire(ctx, slots); err != nil {
		return err
	}

	if f.fault != nil {
		f.gate.Release(slots)
		return fmt.Errorf("snapshot fence journal unavailable: %w", f.fault)
	}

	return nil
}

func (f *Fence) active() bool {
	return f.current.Phase != "" && f.current.Phase != Released
}

func (r Request) valid() bool {
	decoded, err := hex.DecodeString(r.Token)

	return validID(r.NodeID) && validID(r.InstallationID) &&
		r.Generation > 0 && err == nil && len(decoded) == 32 && strings.ToLower(r.Token) == r.Token
}

func validID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}

	return strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.' || r == ':')
	}) < 0
}
