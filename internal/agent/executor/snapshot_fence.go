package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/inventory"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/snapshotfence"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/systemd"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/ch"
)

type snapshotSystemd interface {
	systemd.Client
	VerifySnapshotCondition(context.Context, string) error
	WaitUnitStopped(context.Context, string) error
}

type snapshotBackend struct {
	host    *Executor
	manager snapshotSystemd
}

// OpenSnapshotFence opens the durable node fence before serving HostAgent
// RPCs. The returned guard must cover every gRPC writer to this inventory.
func (e *Executor) OpenSnapshotFence(path string) (*snapshotfence.Fence, error) {
	manager, ok := e.Systemd.(snapshotSystemd)
	if !ok || e.Store == nil || e.UnitDir == "" {
		return nil, errors.New("snapshot fence requires inventory and persistent systemd")
	}

	return snapshotfence.Open(path, e.NodeID, &snapshotBackend{host: e, manager: manager})
}

func (b *snapshotBackend) Units(ctx context.Context, scope snapshotfence.Scope) ([]snapshotfence.Unit, error) {
	if _, err := b.host.diskInventory(ctx, scope.InstallationID, scope.NodeID, false); err != nil {
		return nil, err
	}

	vms, err := b.host.Store.ListVMs()
	if err != nil {
		return nil, err
	}

	units := make([]snapshotfence.Unit, 0, len(vms))
	known := make(map[string]bool, len(vms))

	for _, vm := range vms {
		if vm.NodeID != scope.NodeID || vm.InstallationID != scope.InstallationID || known[vm.Unit] {
			return nil, errors.New("snapshot fence cannot cover ambiguous or foreign VMs")
		}

		known[vm.Unit] = true
		units = append(units, snapshotfence.Unit{Name: vm.Unit, OwnerUID: vm.OwnerUID, APISocket: vm.APISocket})
	}

	if err := b.checkKnownUnits(ctx, known); err != nil {
		return nil, err
	}

	return units, nil
}

func (b *snapshotBackend) checkKnownUnits(ctx context.Context, known map[string]bool) error {
	files, err := os.ReadDir(b.host.UnitDir)
	if err != nil {
		return err
	}

	for _, file := range files {
		if isVMUnit(file.Name()) && !known[file.Name()] {
			return fmt.Errorf("snapshot fence found an untracked VM fragment: %s", file.Name())
		}
	}

	loaded, err := b.manager.ListUnits(ctx)
	if err != nil {
		return err
	}

	for _, unit := range loaded {
		if isVMUnit(unit.Name) && !known[unit.Name] {
			return fmt.Errorf("snapshot fence found an untracked loaded VM: %s", unit.Name)
		}
	}

	return nil
}

func isVMUnit(name string) bool {
	return strings.HasPrefix(name, "k8slab-vm-") && strings.HasSuffix(name, ".service")
}

func (b *snapshotBackend) Hold(ctx context.Context, req snapshotfence.Request, units []snapshotfence.Unit) error {
	for _, unit := range units {
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := systemd.InstallSnapshotGuard(b.host.UnitDir, unitIdentity(req, unit), req.Token); err != nil {
			return err
		}
	}

	if err := b.manager.Reload(ctx); err != nil {
		return err
	}

	for _, unit := range units {
		if err := b.manager.VerifySnapshotCondition(ctx, unit.Name); err != nil {
			return err
		}

		if err := shutdownForSnapshot(ctx, unit.APISocket); err != nil {
			return err
		}

		if err := b.manager.StopUnit(ctx, unit.Name); err != nil && !errors.Is(err, systemd.ErrUnitNotLoaded) {
			return err
		}
	}

	return nil
}

func shutdownForSnapshot(ctx context.Context, socket string) error {
	if socket == "" {
		return nil
	}

	if _, err := os.Stat(socket); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}

	// Flush through Cloud Hypervisor before stopping its systemd process.
	// A retry after the previous shutdown can find a VMM with no guest.
	if err := ch.NewClient(socket).Shutdown(ctx); err != nil {
		var reply *ch.StatusError
		if !errors.As(err, &reply) || !shutdownAlreadyComplete(reply.Body) {
			return fmt.Errorf("shut down VM before capture: %w", err)
		}
	}

	return nil
}

func shutdownAlreadyComplete(body string) bool {
	body = strings.ToLower(body)

	return strings.Contains(body, "vm is not created") || strings.Contains(body, "vm is not running")
}

func (b *snapshotBackend) Verify(ctx context.Context, req snapshotfence.Request, units []snapshotfence.Unit) error {
	known := make(map[string]bool, len(units))

	for _, unit := range units {
		known[unit.Name] = true

		if err := systemd.VerifySnapshotGuard(b.host.UnitDir, unitIdentity(req, unit), req.Token); err != nil {
			return err
		}

		if err := b.manager.VerifySnapshotCondition(ctx, unit.Name); err != nil {
			return err
		}

		if err := b.manager.WaitUnitStopped(ctx, unit.Name); err != nil {
			return err
		}
	}

	return b.checkKnownUnits(ctx, known)
}

func (b *snapshotBackend) Release(ctx context.Context, req snapshotfence.Request, units []snapshotfence.Unit) error {
	for _, unit := range units {
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := systemd.RemoveSnapshotGuard(b.host.UnitDir, unitIdentity(req, unit), req.Token); err != nil {
			return err
		}
	}

	return b.manager.Reload(ctx)
}

func unitIdentity(req snapshotfence.Request, unit snapshotfence.Unit) systemd.SnapshotUnit {
	return systemd.SnapshotUnit{
		Name: unit.Name, OwnerUID: unit.OwnerUID, InstallationID: req.InstallationID, NodeID: req.NodeID,
	}
}

func (e *Executor) retireVMUnit(ctx context.Context, vm inventory.VM) error {
	type unitRemover interface {
		RemoveOwnedVMUnit(context.Context, string, systemd.SnapshotUnit) error
	}

	if manager, ok := e.Systemd.(unitRemover); ok && e.UnitDir != "" {
		return manager.RemoveOwnedVMUnit(ctx, e.UnitDir, systemd.SnapshotUnit{
			Name: vm.Unit, OwnerUID: vm.OwnerUID, InstallationID: vm.InstallationID, NodeID: vm.NodeID,
		})
	}

	return nil
}
