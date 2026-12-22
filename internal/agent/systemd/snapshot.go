package systemd

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const snapshotDropIn = "90-caph-snapshot.conf"

// SnapshotUnit names a persistent unit and the exact owner recorded in its
// generated fragment.
type SnapshotUnit struct {
	Name           string
	InstallationID string
	OwnerUID       string
	NodeID         string
}

func InstallSnapshotGuard(directory string, unit SnapshotUnit, fenceID string) (result error) {
	root, content, err := openSnapshotUnit(directory, unit, fenceID)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, root.Close()) }()

	dir := unit.Name + ".d"
	if err := root.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}

	if err := syncGuardDirectory(root, "."); err != nil {
		return err
	}

	drop, err := openDropIn(root, dir)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, drop.Close()) }()

	return publishSnapshotGuard(drop, content)
}

func VerifySnapshotGuard(directory string, unit SnapshotUnit, fenceID string) (result error) {
	root, content, err := openSnapshotUnit(directory, unit, fenceID)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, root.Close()) }()

	drop, err := openDropIn(root, unit.Name+".d")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, drop.Close()) }()

	return checkGuard(drop, content)
}

func RemoveSnapshotGuard(directory string, unit SnapshotUnit, fenceID string) (result error) {
	content, err := snapshotGuardContent(fenceID)
	if err != nil {
		return err
	}

	root, err := openUnitDirectory(directory, unit)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, root.Close()) }()

	drop, err := openDropIn(root, unit.Name+".d")
	if errors.Is(err, os.ErrNotExist) {
		return syncGuardDirectory(root, ".")
	}

	if err != nil {
		return err
	}

	defer func() { result = errors.Join(result, drop.Close()) }()

	if err := checkGuard(drop, content); err == nil {
		if err := checkSnapshotUnit(root, unit); err != nil {
			return err
		}

		if err := drop.Remove(snapshotDropIn); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return syncGuardDirectory(drop, ".")
}

func openSnapshotUnit(directory string, unit SnapshotUnit, fenceID string) (*os.Root, string, error) {
	content, err := snapshotGuardContent(fenceID)
	if err != nil {
		return nil, "", err
	}

	root, err := openOwnedUnit(directory, unit)
	if err != nil {
		return nil, "", err
	}

	return root, content, nil
}

func snapshotGuardContent(fenceID string) (string, error) {
	decoded, err := hex.DecodeString(fenceID)
	if err != nil || len(decoded) != 32 {
		return "", ErrInvalidUnit
	}

	return "# CAPH snapshot fence " + fenceID + "\n[Unit]\nConditionPathExists=!/\n", nil
}

func openOwnedUnit(directory string, unit SnapshotUnit) (*os.Root, error) {
	root, err := openUnitDirectory(directory, unit)
	if err != nil {
		return nil, err
	}

	if err := checkSnapshotUnit(root, unit); err != nil {
		return nil, errors.Join(err, root.Close())
	}

	return root, nil
}

func openUnitDirectory(directory string, unit SnapshotUnit) (*os.Root, error) {
	if unit.Name != "k8slab-vm-"+unit.OwnerUID+".service" || !filepath.IsAbs(directory) ||
		filepath.Clean(directory) != directory || !validSnapshotIdentity(unit.InstallationID, unit.OwnerUID, unit.NodeID) {
		return nil, ErrInvalidUnit
	}

	resolved, err := filepath.EvalSymlinks(directory)
	if err != nil || resolved != directory {
		return nil, fmt.Errorf("unsafe systemd unit directory: %w", errors.Join(ErrInvalidUnit, err))
	}

	return os.OpenRoot(directory)
}

func validSnapshotIdentity(ids ...string) bool {
	for _, id := range ids {
		if id == "" || filepath.Base(id) != id || strings.ContainsAny(id, "\\\r\n\t =") {
			return false
		}
	}

	return true
}

func checkSnapshotUnit(root *os.Root, unit SnapshotUnit) error {
	data, err := readGuardFile(root, unit.Name)
	if err != nil {
		return err
	}

	environment := map[string]string{
		"Environment=K8LABS_INSTALLATION_ID=": escapeUnitValue(unit.InstallationID),
		"Environment=K8LABS_OWNER_UID=":       escapeUnitValue(unit.OwnerUID),
		"Environment=K8LABS_NODE_ID=":         escapeUnitValue(unit.NodeID),
	}

	content := "\n" + string(data)
	for key, value := range environment {
		if strings.Count(content, "\n"+key) != 1 || !strings.Contains(content, "\n"+key+value+"\n") {
			return fmt.Errorf("%w: owner differs for unit %s", ErrInvalidUnit, unit.Name)
		}
	}

	return nil
}

func openDropIn(root *os.Root, name string) (*os.Root, error) {
	st, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}

	if !st.IsDir() {
		return nil, ErrInvalidUnit
	}

	return root.OpenRoot(name)
}

func publishSnapshotGuard(drop *os.Root, content string) error {
	if err := checkGuard(drop, content); err == nil {
		return syncGuardDirectory(drop, ".")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// A temporary file within the same private directory avoids leaving an
	// incomplete systemd directive if the agent dies during the write.
	temporary, err := os.CreateTemp(drop.Name(), ".snapshot-guard.*")
	if err != nil {
		return err
	}

	name := filepath.Base(temporary.Name())
	defer func() { _ = drop.Remove(name) }()

	if _, err := temporary.WriteString(content); err != nil {
		return errors.Join(err, temporary.Close())
	}

	if err := errors.Join(temporary.Sync(), temporary.Close()); err != nil {
		return err
	}

	if err := drop.Link(name, snapshotDropIn); err != nil {
		return err
	}

	return syncGuardDirectory(drop, ".")
}

func checkGuard(root *os.Root, content string) error {
	data, err := readGuardFile(root, snapshotDropIn)
	if err != nil {
		return err
	}

	if string(data) != content {
		return fmt.Errorf("%w: unexpected snapshot guard contents", ErrInvalidUnit)
	}

	return nil
}

func readGuardFile(root *os.Root, name string) ([]byte, error) {
	st, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}

	if !st.Mode().IsRegular() || st.Size() > 64<<10 {
		return nil, ErrInvalidUnit
	}

	return root.ReadFile(name)
}

func syncGuardDirectory(root *os.Root, name string) error {
	dir, err := root.Open(name)
	if err != nil {
		return err
	}

	return errors.Join(dir.Sync(), dir.Close())
}
