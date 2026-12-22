package inventory

import (
	"database/sql"
	"fmt"
	"path/filepath"
)

type Disk struct {
	InstallationID string
	NodeID         string
	OwnerUID       string
	Path           string
	Kind           string
	Attached       bool
}

type DiskInventory struct {
	Disks []Disk
}

func (s *Store) GetDisk(path string) (Disk, error) {
	var disk Disk

	err := s.db.QueryRow(`SELECT installation_id,node_id,owner_uid,path,kind,attached FROM disks WHERE path=?`, path).
		Scan(&disk.InstallationID, &disk.NodeID, &disk.OwnerUID, &disk.Path, &disk.Kind, &disk.Attached)

	return disk, err
}

// ReserveDisk records an owned path before artifact creation. A conflicting
// owner can never replace an existing reservation.
func (s *Store) ReserveDisk(d Disk) error {
	if d.InstallationID == "" || d.NodeID == "" || d.OwnerUID == "" || !filepath.IsAbs(d.Path) ||
		filepath.Clean(d.Path) != d.Path || (d.Kind != "root" && d.Kind != "additional") {
		return fmt.Errorf("invalid disk record")
	}

	const reserve = `INSERT INTO disks(installation_id,node_id,owner_uid,path,kind) VALUES(?,?,?,?,?)
		ON CONFLICT(path) DO UPDATE SET kind=excluded.kind
		WHERE installation_id=excluded.installation_id AND node_id=excluded.node_id
		AND owner_uid=excluded.owner_uid AND kind=excluded.kind`

	result, err := s.db.Exec(reserve, d.InstallationID, d.NodeID, d.OwnerUID, d.Path, d.Kind)
	if err != nil {
		return err
	}

	count, err := result.RowsAffected()
	if err != nil {
		return err
	}

	if count != 1 {
		return fmt.Errorf("disk ownership conflict: %s", d.Path)
	}

	return nil
}

// RecordAttachments records the exact disk set supplied to a successful VM
// creation. Untracked inputs can still be used by legacy callers, but cannot
// establish full coverage.
func (s *Store) RecordAttachments(installationID, ownerUID, nodeID string, paths []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := forgetAttachments(tx, installationID, ownerUID, nodeID); err != nil {
		return err
	}

	covered, err := activateDisks(tx, installationID, ownerUID, nodeID, paths)
	if err != nil {
		return err
	}

	if covered {
		if _, err := tx.Exec(`INSERT INTO disk_coverage VALUES(?,?,?)`, installationID, ownerUID, nodeID); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func activateDisks(tx *sql.Tx, installationID, ownerUID, nodeID string, paths []string) (bool, error) {
	seen := make(map[string]bool, len(paths))
	covered := len(paths) > 0

	for i, path := range paths {
		kind := "additional"
		if i == 0 {
			kind = "root"
		}

		const query = `UPDATE disks SET attached=1
			WHERE installation_id=? AND owner_uid=? AND node_id=? AND path=? AND kind=?`

		result, err := tx.Exec(query, installationID, ownerUID, nodeID, path, kind)
		if err != nil {
			return false, err
		}

		count, err := result.RowsAffected()
		if err != nil {
			return false, err
		}

		covered = covered && count == 1 && !seen[path]
		seen[path] = true
	}

	return covered, nil
}

func (s *Store) ListDisks() ([]Disk, error) {
	rows, err := s.db.Query(`SELECT installation_id,node_id,owner_uid,path,kind,attached FROM disks ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []Disk

	for rows.Next() {
		var d Disk
		if err := rows.Scan(&d.InstallationID, &d.NodeID, &d.OwnerUID, &d.Path, &d.Kind, &d.Attached); err != nil {
			return nil, err
		}

		out = append(out, d)
	}

	return out, rows.Err()
}

func (s *Store) HasDiskCoverage(vm VM) (bool, error) {
	const query = `SELECT EXISTS(
		SELECT 1 FROM disk_coverage AS c JOIN disks AS d USING (installation_id, owner_uid, node_id)
		WHERE c.installation_id=? AND c.owner_uid=? AND c.node_id=? AND d.path=? AND d.kind='root' AND d.attached=1
	)`

	var covered bool

	err := s.db.QueryRow(query, vm.InstallationID, vm.OwnerUID, vm.NodeID, vm.Disk).Scan(&covered)

	return covered, err
}

func (s *Store) DetachDisks(installationID, ownerUID, nodeID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := forgetAttachments(tx, installationID, ownerUID, nodeID); err != nil {
		return err
	}

	return tx.Commit()
}

func forgetAttachments(tx *sql.Tx, installationID, ownerUID, nodeID string) error {
	if _, err := tx.Exec(`DELETE FROM disk_coverage WHERE installation_id=? AND owner_uid=? AND node_id=?`,
		installationID, ownerUID, nodeID); err != nil {
		return err
	}

	_, err := tx.Exec(`UPDATE disks SET attached=0 WHERE installation_id=? AND owner_uid=? AND node_id=?`,
		installationID, ownerUID, nodeID)

	return err
}

func (s *Store) DeleteDisk(d Disk) error {
	_, err := s.db.Exec(
		`DELETE FROM disks WHERE installation_id=? AND owner_uid=? AND node_id=? AND path=? AND attached=0`,
		d.InstallationID,
		d.OwnerUID,
		d.NodeID,
		d.Path,
	)

	return err
}

// SnapshotDiskImport describes one disk copied under the snapshot fence.
type SnapshotDiskImport struct {
	OwnerUID, Path, SHA256 string
	Root                   bool
}

// ReserveSnapshotDisks atomically reserves the complete supplied inventory.
func (s *Store) ReserveSnapshotDisks(installationID, nodeID, digest string, disks []Disk) error {
	if installationID == "" || nodeID == "" || digest == "" || len(disks) == 0 {
		return fmt.Errorf("invalid snapshot disk scope")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}

	defer func() { _ = tx.Rollback() }()

	var busy bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM vms UNION ALL SELECT 1 FROM operation_journal WHERE state='intent' AND operation_kind IN ('EnsureVM','PrepareRootDisk','PrepareCIDATA','PrepareConfext'))`).Scan(&busy); err != nil {
		return err
	}

	if busy {
		return fmt.Errorf("live VM or pending disk operation")
	}

	rows, err := tx.Query(`SELECT installation_id,node_id,owner_uid,path,kind,attached FROM disks`)
	if err != nil {
		return err
	}

	existing := map[string]Disk{}

	for rows.Next() {
		var d Disk
		if err = rows.Scan(&d.InstallationID, &d.NodeID, &d.OwnerUID, &d.Path, &d.Kind, &d.Attached); err != nil {
			_ = rows.Close()
			return err
		}

		existing[d.Path] = d
	}

	err = rows.Err()
	_ = rows.Close()

	if err != nil {
		return err
	}

	seen := map[string]bool{}
	roots := map[string]int{}
	owners := map[string]bool{}

	for _, d := range disks {
		if d.InstallationID != installationID || d.NodeID != nodeID || d.OwnerUID == "" || !filepath.IsAbs(d.Path) ||
			filepath.Clean(d.Path) != d.Path ||
			(d.Kind != "root" && d.Kind != "additional") ||
			seen[d.Path] {
			return fmt.Errorf("invalid snapshot disk record")
		}

		seen[d.Path] = true

		owners[d.OwnerUID] = true
		if d.Kind == "root" {
			roots[d.OwnerUID]++
		}

		if old, ok := existing[d.Path]; ok &&
			(old.InstallationID != d.InstallationID || old.NodeID != d.NodeID || old.OwnerUID != d.OwnerUID || old.Kind != d.Kind || old.Attached) {
			return fmt.Errorf("disk ownership conflict: %s", d.Path)
		}
	}

	for owner := range owners {
		if roots[owner] != 1 {
			return fmt.Errorf("owner requires one root disk")
		}
	}

	for path := range existing {
		if !seen[path] {
			return fmt.Errorf("unexpected existing disk: %s", path)
		}
	}

	if len(existing) != 0 {
		var before string
		if err := tx.QueryRow(`SELECT digest FROM snapshot_disk_import WHERE id=1`).Scan(&before); err != nil {
			return fmt.Errorf("snapshot disk import cannot replace existing reservations: %w", err)
		}

		if before != digest {
			return fmt.Errorf("snapshot disk import differs from the original intent")
		}
	}

	for _, d := range disks {
		if _, err = tx.Exec(`INSERT OR IGNORE INTO disks(installation_id,node_id,owner_uid,path,kind) VALUES(?,?,?,?,?)`, d.InstallationID, d.NodeID, d.OwnerUID, d.Path, d.Kind); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(`INSERT INTO snapshot_disk_import(id,digest) VALUES(1,?)
		ON CONFLICT(id) DO UPDATE SET digest=excluded.digest`, digest); err != nil {
		return err
	}

	return tx.Commit()
}
