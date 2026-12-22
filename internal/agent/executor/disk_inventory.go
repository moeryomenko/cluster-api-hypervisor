package executor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/inventory"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/hostagent"
)

// DiskInventory refuses to claim completeness when ownership cannot be proven.
func (e *Executor) DiskInventory(
	ctx context.Context,
	installationID, ownerNodeID string,
) (inventory.DiskInventory, error) {
	return e.diskInventory(ctx, installationID, ownerNodeID, true)
}

func (e *Executor) diskInventory(
	ctx context.Context,
	installationID, ownerNodeID string,
	verifyHeaders bool,
) (inventory.DiskInventory, error) {
	if e.Store == nil || e.NodeID == "" || installationID == "" || ownerNodeID == "" || !filepath.IsAbs(e.Artifacts.Root) {
		return inventory.DiskInventory{}, fmt.Errorf("disk inventory requires store, scope and absolute artifact root")
	}

	if err := e.verifyDiskCoverage(installationID, ownerNodeID); err != nil {
		return inventory.DiskInventory{}, err
	}

	disks, err := e.Store.ListDisks()
	if err != nil {
		return inventory.DiskInventory{}, err
	}

	known := make(map[string]bool, len(disks))

	for _, d := range disks {
		if err := ctx.Err(); err != nil {
			return inventory.DiskInventory{}, err
		}

		if d.InstallationID != installationID || d.NodeID != ownerNodeID {
			return inventory.DiskInventory{}, fmt.Errorf("foreign disk scope")
		}

		if err := inspectInventoryDisk(e.Artifacts.Root, d, verifyHeaders); err != nil {
			return inventory.DiskInventory{}, err
		}

		known[d.Path] = true
	}

	if err := scanArtifactRoot(ctx, e.Artifacts.Root, known); err != nil {
		return inventory.DiskInventory{}, err
	}

	return inventory.DiskInventory{Disks: disks}, nil
}

func (e *Executor) verifyDiskCoverage(installationID, ownerNodeID string) error {
	pending, err := e.Store.PendingOperations()
	if err != nil {
		return err
	}

	for _, op := range pending {
		switch op.Kind {
		case "EnsureVM", "PrepareRootDisk", "PrepareCIDATA", "PrepareConfext":
			return fmt.Errorf("pending disk operation %s", op.Kind)
		}
	}

	vms, err := e.Store.ListVMs()
	if err != nil {
		return err
	}

	for _, vm := range vms {
		if vm.InstallationID != installationID || vm.NodeID != ownerNodeID {
			return fmt.Errorf("foreign VM scope")
		}

		covered, err := e.Store.HasDiskCoverage(vm)
		if err != nil {
			return err
		}

		if !covered {
			return fmt.Errorf("unverified disk coverage for %s", vm.OwnerUID)
		}
	}

	return nil
}

func inspectInventoryDisk(root string, disk inventory.Disk, verifyHeader bool) error {
	rel, err := filepath.Rel(root, disk.Path)
	if err != nil || !filepath.IsLocal(rel) || !filepath.IsAbs(disk.Path) || filepath.Clean(disk.Path) != disk.Path {
		return fmt.Errorf("disk outside artifact root: %s", disk.Path)
	}

	info, err := os.Lstat(disk.Path)
	if err != nil {
		return fmt.Errorf("disk unavailable: %w", err)
	}

	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("disk is not a nonempty regular file: %s", disk.Path)
	}

	resolved, err := filepath.EvalSymlinks(disk.Path)
	if err != nil || resolved != disk.Path {
		return fmt.Errorf("disk path contains symlink: %s", disk.Path)
	}

	if verifyHeader && strings.EqualFold(filepath.Ext(disk.Path), ".qcow2") {
		if err := inspectStandaloneQCOW2(disk.Path); err != nil {
			return fmt.Errorf("inspect disk %s: %w", disk.Path, err)
		}
	}

	return nil
}

func (e *Executor) checkDiskAccess(owner hostagent.Owner, paths []string) error {
	for _, path := range paths {
		disk, err := e.Store.GetDisk(filepath.Clean(path))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}

		if err != nil {
			return err
		}

		if disk.InstallationID != owner.InstallationID || disk.OwnerUID != owner.UID || disk.NodeID != owner.NodeID {
			return fmt.Errorf("%w: disk %s", hostagent.ErrConflict, path)
		}
	}

	return nil
}

func scanArtifactRoot(ctx context.Context, root string, known map[string]bool) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		if entry.IsDir() || entry.Type()&os.ModeSocket != 0 {
			return nil
		}

		if !known[path] {
			return fmt.Errorf("untracked artifact: %s", path)
		}

		if !entry.Type().IsRegular() {
			return fmt.Errorf("non-regular disk: %s", path)
		}

		return nil
	})
}

func (e *Executor) reservePreparedDisk(owner hostagent.Owner, relative, kind string) error {
	if !filepath.IsLocal(relative) || !filepath.IsAbs(e.Artifacts.Root) {
		return hostagent.ErrInvalidRequest
	}

	path := filepath.Join(e.Artifacts.Root, relative)
	if _, err := os.Lstat(path); err == nil {
		if _, err := e.Store.GetDisk(path); errors.Is(err, sql.ErrNoRows) {
			// A pre-migration file has no evidence of exact ownership.
			// Its existing callers can continue, but capture stays gated.
			return nil
		} else if err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return e.Store.ReserveDisk(inventory.Disk{
		InstallationID: owner.InstallationID, OwnerUID: owner.UID, NodeID: owner.NodeID, Path: path, Kind: kind,
	})
}

func (e *Executor) reserveConfextDisks(owner hostagent.Owner, name string, tree map[string][]byte) error {
	seen := make(map[string]bool)

	for path := range tree {
		leaf, _, nested := strings.Cut(path, "/")
		if !nested || leaf == "." || leaf == ".." || !filepath.IsLocal(path) || seen[leaf] {
			continue
		}

		seen[leaf] = true
		if err := e.reservePreparedDisk(owner, filepath.Join(name+"-data", leaf+".raw"), "additional"); err != nil {
			return err
		}
	}

	return nil
}
