package executor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/artifact"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/inventory"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/hostagent"
)

func TestDiskInventoryRetainsDetachedDisksAfterRestart(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "inventory.db")

	store, err := inventory.Open(path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = store.Close() }()

	host := &Executor{Store: store, Artifacts: artifact.Builder{Root: root}, NodeID: "physical-agent"}
	owner := hostagent.Owner{InstallationID: "installation", NodeID: "node", UID: "machine"}

	const name = "prepared.raw"

	disk := filepath.Join(root, name)
	if err := host.reservePreparedDisk(owner, name, "additional"); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(disk, []byte("disk bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	foreign := owner
	foreign.UID = "other"

	if err := host.reservePreparedDisk(foreign, name, "additional"); err == nil {
		t.Fatal("foreign owner took over a prepared disk")
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	host.Store, err = inventory.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Store.Close() }()

	observed, err := host.DiskInventory(t.Context(), owner.InstallationID, owner.NodeID)
	if err != nil || len(observed.Disks) != 1 {
		t.Fatalf("want one detached disk, got %#v: %v", observed, err)
	}

	item := observed.Disks[0]
	if item.Path != disk || item.OwnerUID != owner.UID || item.Attached {
		t.Fatalf("unexpected detached disk %#v", item)
	}

	if err := os.Remove(disk); err != nil {
		t.Fatal(err)
	}

	if _, err := host.DiskInventory(t.Context(), owner.InstallationID, owner.NodeID); err == nil {
		t.Fatal("missing reserved disk accepted")
	}
}

func TestDiskInventoryRejectsLegacyAndUntrackedArtifacts(t *testing.T) {
	root := t.TempDir()

	store, err := inventory.Open(filepath.Join(t.TempDir(), "inventory.db"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = store.Close() }()

	host := &Executor{Store: store, Artifacts: artifact.Builder{Root: root}, NodeID: "physical-agent"}
	owner := hostagent.Owner{InstallationID: "installation", NodeID: "node", UID: "machine"}
	name := "old.raw"
	disk := filepath.Join(root, name)

	if err := os.WriteFile(disk, []byte("legacy"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := host.reservePreparedDisk(owner, name, "additional"); err != nil {
		t.Fatal(err)
	}

	if _, err := host.DiskInventory(t.Context(), owner.InstallationID, owner.NodeID); err == nil {
		t.Fatal("old untracked disk adopted without ownership proof")
	}

	if err := os.Remove(disk); err != nil {
		t.Fatal(err)
	}

	if err := store.UpsertVM(inventory.VM{
		InstallationID: owner.InstallationID, OwnerUID: owner.UID, NodeID: owner.NodeID, Disk: disk,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := host.DiskInventory(t.Context(), owner.InstallationID, owner.NodeID); err == nil {
		t.Fatal("legacy VM attachment coverage inferred from root path")
	}
}
