package inventory

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const schemaVersion = 4

var (
	ErrIdempotencyConflict = errors.New("inventory idempotency conflict")
	ErrOperationNotFound   = errors.New("inventory operation not found")
)

type OperationState string

const (
	OperationIntent    OperationState = "intent"
	OperationCompleted OperationState = "completed"
	OperationFailed    OperationState = "failed"
)

type Operation struct {
	InstallationID string
	OwnerUID       string
	NodeID         string
	Key            string
	Kind           string
	RequestHash    string
	Generation     uint64
	State          OperationState
	Result         string
	Failure        string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type VM struct {
	InstallationID string
	OwnerUID       string
	NodeID         string
	Unit           string
	Generation     uint64
	PID            int64
	Disk           string
	APISocket      string
	VhostSocket    string
	Network        string
	Port           string
	MAC            string
	IP             string
}

type NetworkResource struct {
	InstallationID string
	OwnerUID       string
	NodeID         string
	Network        string
	Port           string
	MAC            string
	IP             string
}

type PublishedPort struct {
	InstallationID string
	OwnerUID       string
	GuestPort      uint32
	HostPort       uint32
}

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("create inventory directory: %w", err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open inventory: %w", err)
	}

	store := &Store{db: db}
	if err := store.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}

	return store, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	if _, err := s.db.Exec("PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;"); err != nil {
		return fmt.Errorf("configure inventory SQLite: %w", err)
	}

	_, err := s.db.Exec(migrateQuery, schemaVersion)
	if err != nil {
		return fmt.Errorf("migrate inventory: %w", err)
	}

	return nil
}

func (s *Store) RecordOperation(installationID, ownerUID, key string, generation uint64) error {
	result, err := s.db.Exec(
		recordOperationQuery,
		installationID,
		ownerUID,
		key,
		generation,
		time.Now().Unix(),
	)
	if err != nil {
		return fmt.Errorf("record idempotency operation: %w", err)
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect idempotency operation: %w", err)
	}

	if rows == 1 {
		return nil
	}

	var existing uint64
	if err := s.db.QueryRow(operationGenerationQuery, installationID, ownerUID, key).Scan(&existing); err != nil {
		return fmt.Errorf("load idempotency operation: %w", err)
	}

	if existing != generation {
		return ErrIdempotencyConflict
	}

	return nil
}

func (s *Store) UpsertNetworkResource(resource NetworkResource) error {
	_, err := s.db.Exec(
		upsertNetworkResourceQuery,
		resource.InstallationID,
		resource.OwnerUID,
		resource.NodeID,
		resource.Network,
		resource.Port,
		resource.MAC,
		resource.IP,
		time.Now().Unix(),
	)
	if err != nil {
		return fmt.Errorf("upsert network resource: %w", err)
	}

	return nil
}

func (s *Store) GetNetworkResource(installationID, ownerUID string) (NetworkResource, error) {
	var resource NetworkResource

	err := s.db.QueryRow(getNetworkResourceQuery, installationID, ownerUID).
		Scan(&resource.InstallationID, &resource.OwnerUID, &resource.NodeID, &resource.Network, &resource.Port, &resource.MAC, &resource.IP)
	if err != nil {
		return NetworkResource{}, err
	}

	return resource, nil
}

func (s *Store) GetNetworkResourceByPort(installationID, port string) (NetworkResource, error) {
	var resource NetworkResource

	err := s.db.QueryRow(getNetworkResourceByPortQuery, installationID, port).
		Scan(&resource.InstallationID, &resource.OwnerUID, &resource.NodeID, &resource.Network, &resource.Port, &resource.MAC, &resource.IP)
	if err != nil {
		return NetworkResource{}, err
	}

	return resource, nil
}

func (s *Store) DeleteNetworkResource(installationID, ownerUID string) error {
	if _, err := s.db.Exec(deleteNetworkResourceQuery, installationID, ownerUID); err != nil {
		return fmt.Errorf("delete network resource: %w", err)
	}

	return nil
}

// AdoptNetworkResource re-keys the reservation recorded for fromUID onto
// resource.OwnerUID.
//
// A reservation belongs to one owner and a port name may exist only once, so
// adopting is a move rather than an insert: the row is removed under the old
// owner and written under the new one in a single transaction, which keeps the
// port name continuously reserved for the MAC it was reserved for.
func (s *Store) AdoptNetworkResource(installationID, fromUID string, resource NetworkResource) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("adopt network resource: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(deleteNetworkResourceQuery, installationID, fromUID); err != nil {
		return fmt.Errorf("adopt network resource: release %q: %w", fromUID, err)
	}

	if _, err := tx.Exec(
		upsertNetworkResourceQuery,
		resource.InstallationID,
		resource.OwnerUID,
		resource.NodeID,
		resource.Network,
		resource.Port,
		resource.MAC,
		resource.IP,
		time.Now().Unix(),
	); err != nil {
		return fmt.Errorf("adopt network resource: claim %q: %w", resource.OwnerUID, err)
	}

	return tx.Commit()
}

func (s *Store) UpsertPublishedPort(port PublishedPort) error {
	if _, err := s.db.Exec(
		upsertPublishedPortQuery,
		port.InstallationID,
		port.OwnerUID,
		port.GuestPort,
		port.HostPort,
		time.Now().Unix(),
	); err != nil {
		return fmt.Errorf("upsert published port: %w", err)
	}

	return nil
}

func (s *Store) GetPublishedPort(installationID, ownerUID string, guestPort uint32) (PublishedPort, error) {
	var port PublishedPort
	if err := s.db.QueryRow(getPublishedPortQuery, installationID, ownerUID, guestPort).Scan(
		&port.InstallationID,
		&port.OwnerUID,
		&port.GuestPort,
		&port.HostPort,
	); err != nil {
		return PublishedPort{}, err
	}

	return port, nil
}

func (s *Store) ListPublishedPorts(installationID, ownerUID string) ([]PublishedPort, error) {
	rows, err := s.db.Query(listPublishedPortsQuery, installationID, ownerUID)
	if err != nil {
		return nil, fmt.Errorf("list published ports: %w", err)
	}
	defer func() { _ = rows.Close() }()

	ports := []PublishedPort{}

	for rows.Next() {
		var port PublishedPort
		if err := rows.Scan(&port.InstallationID, &port.OwnerUID, &port.GuestPort, &port.HostPort); err != nil {
			return nil, fmt.Errorf("scan published port: %w", err)
		}

		ports = append(ports, port)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate published ports: %w", err)
	}

	return ports, nil
}

func (s *Store) DeletePublishedPort(installationID, ownerUID string, guestPort uint32) error {
	if _, err := s.db.Exec(deletePublishedPortQuery, installationID, ownerUID, guestPort); err != nil {
		return fmt.Errorf("delete published port: %w", err)
	}

	return nil
}

func (s *Store) UpsertVM(vm VM) error {
	_, err := s.db.Exec(
		upsertVMQuery,
		vm.InstallationID,
		vm.OwnerUID,
		vm.NodeID,
		vm.Unit,
		vm.Generation,
		vm.PID,
		vm.Disk,
		vm.APISocket,
		vm.VhostSocket,
		vm.Network,
		vm.Port,
		vm.MAC,
		vm.IP,
		time.Now().Unix(),
	)
	if err != nil {
		return fmt.Errorf("upsert VM inventory: %w", err)
	}

	return nil
}

func (s *Store) DeleteVM(installationID, ownerUID string) error {
	if _, err := s.db.Exec(`DELETE FROM vms WHERE installation_id=? AND owner_uid=?`, installationID, ownerUID); err != nil {
		return fmt.Errorf("delete VM inventory: %w", err)
	}

	return nil
}

func (s *Store) GetVM(installationID, ownerUID string) (VM, error) {
	var vm VM

	err := s.db.QueryRow(getVMQuery, installationID, ownerUID).
		Scan(&vm.InstallationID,
			&vm.OwnerUID,
			&vm.NodeID,
			&vm.Unit,
			&vm.Generation,
			&vm.PID,
			&vm.Disk,
			&vm.APISocket,
			&vm.VhostSocket,
			&vm.Network,
			&vm.Port,
			&vm.MAC,
			&vm.IP)
	if err != nil {
		return VM{}, err
	}

	return vm, nil
}

// ListVMs returns every VM recorded in this store, including foreign scopes.
func (s *Store) ListVMs() ([]VM, error) {
	rows, err := s.db.Query(
		`SELECT installation_id, owner_uid, node_id, unit, generation, pid, disk, api_socket, vhost_socket, network, port, mac, ip FROM vms ORDER BY installation_id, owner_uid`,
	)
	if err != nil {
		return nil, fmt.Errorf("list VM inventory: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var vms []VM

	for rows.Next() {
		var vm VM
		if err := rows.Scan(&vm.InstallationID, &vm.OwnerUID, &vm.NodeID, &vm.Unit, &vm.Generation, &vm.PID, &vm.Disk, &vm.APISocket, &vm.VhostSocket, &vm.Network, &vm.Port, &vm.MAC, &vm.IP); err != nil {
			return nil, fmt.Errorf("scan VM inventory: %w", err)
		}

		vms = append(vms, vm)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate VM inventory: %w", err)
	}

	return vms, nil
}
