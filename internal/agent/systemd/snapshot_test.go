package systemd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSnapshotGuardExactIdentityAndReplay(t *testing.T) {
	dir := t.TempDir()
	unit := SnapshotUnit{
		Name: "k8slab-vm-owned.service", InstallationID: "installation", OwnerUID: "owned", NodeID: "node",
	}

	fragment, err := (PersistentUnit{
		Name: unit.Name, InstallationID: unit.InstallationID, OwnerUID: unit.OwnerUID, NodeID: unit.NodeID,
		ExecStart: []string{"/usr/bin/true"},
	}).Render()
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, unit.Name), []byte(fragment), 0o600); err != nil {
		t.Fatal(err)
	}

	fence := strings.Repeat("a", 64)
	foreign := unit
	foreign.InstallationID = "another-installation"

	if err := InstallSnapshotGuard(dir, foreign, fence); !errors.Is(err, ErrInvalidUnit) {
		t.Fatalf("fenced foreign unit: %v", err)
	}

	for range 2 {
		if err := InstallSnapshotGuard(dir, unit, fence); err != nil {
			t.Fatal(err)
		}

		if err := VerifySnapshotGuard(dir, unit, fence); err != nil {
			t.Fatal(err)
		}
	}

	if err := RemoveSnapshotGuard(dir, unit, strings.Repeat("b", 64)); !errors.Is(err, ErrInvalidUnit) {
		t.Fatalf("removed another fence: %v", err)
	}

	for range 2 {
		if err := RemoveSnapshotGuard(dir, unit, fence); err != nil {
			t.Fatal(err)
		}
	}

	drop := filepath.Join(dir, unit.Name+".d")
	if err := os.Remove(drop); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(t.TempDir(), drop); err != nil {
		t.Fatal(err)
	}

	if err := InstallSnapshotGuard(dir, unit, fence); !errors.Is(err, ErrInvalidUnit) {
		t.Fatalf("followed symlinked drop-in path: %v", err)
	}
}
