package executor

import (
	"context"
	"fmt"

	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/snapshotfence"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/ch"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/hostagent"
)

// ResumeSnapshotVMs must run under the fence's exclusive writer exclusion after release.
func (e *Executor) ResumeSnapshotVMs(ctx context.Context, req snapshotfence.Request, units []snapshotfence.Unit) error {
	if e.Store == nil || req.NodeID == "" || req.Token == "" || req.Generation == 0 {
		return hostagent.ErrInvalidRequest
	}

	type target struct {
		mutation hostagent.Mutation
		desired  hostagent.VMDesired
		unit     snapshotfence.Unit
	}

	targets := make([]target, 0, len(units))

	seen := make(map[string]bool)
	for _, unit := range units {
		if unit.OwnerUID == "" || seen[unit.OwnerUID] {
			return hostagent.ErrConflict
		}

		seen[unit.OwnerUID] = true

		vm, err := e.Store.GetVM(req.InstallationID, unit.OwnerUID)
		if err != nil {
			return fmt.Errorf("load resume VM: %w", err)
		}

		node, generation, desired, err := e.Store.GetVMDesired(req.InstallationID, unit.OwnerUID)
		if err != nil {
			return fmt.Errorf("load resume desired state: %w", err)
		}

		if vm.NodeID != req.NodeID || node != req.NodeID || vm.Generation != generation || vm.Unit != unit.Name ||
			vm.APISocket != unit.APISocket ||
			desired.Disk != vm.Disk ||
			desired.APISocket != vm.APISocket ||
			desired.VhostSocket != vm.VhostSocket ||
			desired.MAC != vm.MAC {
			return hostagent.ErrConflict
		}

		if e.Manifest != nil && (desired.Firmware != e.Manifest.Firmware.Path ||
			desired.FirmwareSHA256 != e.Manifest.Firmware.SHA256) {
			return fmt.Errorf("%w: resume firmware differs from the original VM", hostagent.ErrConflict)
		}

		targets = append(
			targets,
			target{
				hostagent.Mutation{
					ProtocolMajor:  hostagent.ProtocolMajor,
					Owner:          hostagent.Owner{InstallationID: req.InstallationID, NodeID: req.NodeID, UID: unit.OwnerUID},
					Generation:     vm.Generation,
					IdempotencyKey: "snapshot-resume/" + req.Token,
				},
				desired,
				unit,
			},
		)
	}

	for _, t := range targets {
		observed, err := e.EnsureVM(ctx, t.mutation, t.desired)
		if err != nil {
			return fmt.Errorf("resume VM %s: %w", t.unit.Name, err)
		}

		if !observed.Running || observed.Unit != t.unit.Name || observed.APISocket != t.unit.APISocket {
			return fmt.Errorf("resume VM %s: %w", t.unit.Name, hostagent.ErrUnavailable)
		}

		state, err := ch.NewClient(t.unit.APISocket).Info(ctx)
		if err != nil {
			return fmt.Errorf("verify resumed VM %s: %w", t.unit.Name, err)
		}

		if state != "Running" {
			return fmt.Errorf("resume VM %s: unexpected state %q", t.unit.Name, state)
		}
	}

	return nil
}
