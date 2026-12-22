package inventory

import (
	"path/filepath"
	"testing"
)

func TestReserveSnapshotDisksAtomicAndRetry(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "inventory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	d := Disk{InstallationID: "i", NodeID: "n", OwnerUID: "o", Path: "/tmp/root.qcow2", Kind: "root"}
	bad := d
	bad.Path = "/tmp/extra"
	bad.Kind = "additional"

	bad.OwnerUID = "other"
	if err := s.ReserveSnapshotDisks("i", "n", "digest", []Disk{d, bad}); err == nil {
		t.Fatal("accepted missing root")
	}

	got, err := s.ListDisks()
	if err != nil || len(got) != 0 {
		t.Fatalf("partial reservation: %v %v", got, err)
	}

	if err := s.ReserveSnapshotDisks("i", "n", "digest", []Disk{d}); err != nil {
		t.Fatal(err)
	}

	if err := s.ReserveSnapshotDisks("i", "n", "digest", []Disk{d}); err != nil {
		t.Fatal(err)
	}

	d.OwnerUID = "foreign"
	if err := s.ReserveSnapshotDisks("i", "n", "digest", []Disk{d}); err == nil {
		t.Fatal("accepted foreign owner")
	}
}
