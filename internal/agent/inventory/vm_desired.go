package inventory

import (
	"encoding/json"
	"fmt"

	"github.com/moeryomenko/cluster-api-hypervisor/internal/hostagent"
)

func (s *Store) SaveVMDesired(installation, owner, node string, generation uint64, desired hostagent.VMDesired) error {
	data, err := json.Marshal(desired)
	if err != nil {
		return err
	}

	_, err = s.db.Exec(
		`INSERT INTO vm_desired (installation_id, owner_uid, node_id, generation, desired) VALUES (?, ?, ?, ?, ?) ON CONFLICT (installation_id, owner_uid) DO UPDATE SET node_id=excluded.node_id, generation=excluded.generation, desired=excluded.desired`,
		installation,
		owner,
		node,
		generation,
		string(data),
	)
	if err != nil {
		return fmt.Errorf("save VM desired state: %w", err)
	}

	return nil
}

func (s *Store) GetVMDesired(installation, owner string) (string, uint64, hostagent.VMDesired, error) {
	var (
		node, data string
		generation uint64
		desired    hostagent.VMDesired
	)

	err := s.db.QueryRow(`SELECT node_id, generation, desired FROM vm_desired WHERE installation_id=? AND owner_uid=?`, installation, owner).
		Scan(&node, &generation, &data)
	if err != nil {
		return "", 0, desired, err
	}

	if err := json.Unmarshal([]byte(data), &desired); err != nil {
		return "", 0, desired, fmt.Errorf("decode VM desired state: %w", err)
	}

	return node, generation, desired, nil
}
