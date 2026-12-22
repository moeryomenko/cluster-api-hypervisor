package systemd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/godbus/dbus/v5"
)

const unitInterface = "org.freedesktop.systemd1.Unit"

// RemoveOwnedVMUnit retires the persistent unit before DeleteVM drops its
// inventory record. A retired VM must not start again on systemd reboot.
func (c *DBusClient) RemoveOwnedVMUnit(ctx context.Context, directory string, unit SnapshotUnit) (result error) {
	root, err := openOwnedUnit(directory, unit)
	if errors.Is(err, os.ErrNotExist) {
		if err := c.Reload(ctx); err != nil {
			return err
		}

		return c.WaitUnitStopped(ctx, unit.Name)
	}

	if err != nil {
		return err
	}

	defer func() { result = errors.Join(result, root.Close()) }()

	if err := c.StopUnit(ctx, unit.Name); err != nil && !errors.Is(err, ErrUnitNotLoaded) {
		return err
	}

	if err := c.WaitUnitStopped(ctx, unit.Name); err != nil {
		return err
	}

	call := c.conn.Object(managerService, managerPath).
		CallWithContext(ctx, managerInterface+".DisableUnitFiles", 0, []string{unit.Name}, false)
	if call.Err != nil {
		return fmt.Errorf("disable owned unit %q: %w", unit.Name, call.Err)
	}

	if err := root.Remove(unit.Name); err != nil {
		return err
	}

	if err := syncGuardDirectory(root, "."); err != nil {
		return err
	}

	return c.Reload(ctx)
}

type unitCondition struct {
	Type      string
	Trigger   bool
	Negate    bool
	Parameter string
	State     int32
}

// VerifySnapshotCondition checks the resolved unit after Reload. The guard
// must be a non-trigger condition so another condition cannot override it.
func (c *DBusClient) VerifySnapshotCondition(ctx context.Context, name string) error {
	path, err := c.snapshotUnitPath(ctx, name, "LoadUnit")
	if err != nil {
		return err
	}

	var conditions []unitCondition
	if err := c.snapshotProperty(ctx, path, unitInterface, "Conditions", &conditions); err != nil {
		return err
	}

	for _, condition := range conditions {
		if condition.Type == "ConditionPathExists" && !condition.Trigger && condition.Negate &&
			condition.Parameter == "/" {
			return nil
		}
	}

	return fmt.Errorf("%w: resolved unit %q has no snapshot condition", ErrInvalidUnit, name)
}

// WaitUnitStopped verifies the stop job has completed and the unit has no
// service main process. It does not infer a stopped unit from a D-Bus failure.
func (c *DBusClient) WaitUnitStopped(ctx context.Context, name string) error {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()

	for {
		stopped, err := c.snapshotStopped(ctx, name)
		if stopped || err != nil {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (c *DBusClient) snapshotStopped(ctx context.Context, name string) (bool, error) {
	path, err := c.snapshotUnitPath(ctx, name, "GetUnit")
	if errors.Is(err, ErrUnitNotLoaded) {
		return true, nil
	}

	if err != nil {
		return false, err
	}

	var active string

	if err := c.snapshotProperty(ctx, path, unitInterface, "ActiveState", &active); err != nil {
		return false, err
	}

	if active != "inactive" && active != "failed" {
		return false, nil
	}

	var pid uint32
	if err := c.snapshotProperty(ctx, path, serviceInterface, "MainPID", &pid); err != nil {
		return false, err
	}

	var job struct {
		ID   uint32
		Path dbus.ObjectPath
	}

	if err := c.snapshotProperty(ctx, path, unitInterface, "Job", &job); err != nil {
		return false, err
	}

	return pid == 0 && job.ID == 0, nil
}

func (c *DBusClient) snapshotUnitPath(ctx context.Context, name, method string) (dbus.ObjectPath, error) {
	var path dbus.ObjectPath

	call := c.conn.Object(managerService, managerPath).
		CallWithContext(ctx, managerInterface+"."+method, 0, name)
	if call.Err != nil {
		var dbusErr dbus.Error
		if errors.As(call.Err, &dbusErr) && dbusErr.Name == "org.freedesktop.systemd1.NoSuchUnit" {
			return "", ErrUnitNotLoaded
		}

		return "", fmt.Errorf("lookup snapshot unit %q: %w", name, call.Err)
	}

	if err := call.Store(&path); err != nil {
		return "", err
	}

	return path, nil
}

func (c *DBusClient) snapshotProperty(
	ctx context.Context,
	path dbus.ObjectPath,
	iface, name string,
	out any,
) error {
	var value dbus.Variant

	call := c.conn.Object(managerService, path).
		CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, iface, name)
	if err := call.Store(&value); err != nil {
		return fmt.Errorf("read %s.%s: %w", iface, name, err)
	}

	return value.Store(out)
}
