package executor

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// inspectStandaloneQCOW2 reads only the fixed header and rejects references to
// external data. It does not validate the image's internal allocation tables.
func inspectStandaloneQCOW2(path string) error {
	clean, err := filepath.Abs(path)
	if err != nil {
		return err
	}

	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return err
	}

	if resolved != clean {
		return fmt.Errorf("disk path contains a symlink: %s", path)
	}

	fd, err := unix.Open(clean, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}

	f := os.NewFile(uintptr(fd), clean)
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() {
		return fmt.Errorf("disk is not regular: %s", path)
	}

	var h [104]byte
	if _, err := io.ReadFull(f, h[:72]); err != nil {
		return fmt.Errorf("read qcow2 header: %w", err)
	}

	if string(h[:4]) != "QFI\xfb" {
		return fmt.Errorf("invalid qcow2 magic")
	}

	version := binary.BigEndian.Uint32(h[4:8])
	if version != 2 && version != 3 {
		return fmt.Errorf("unsupported qcow2 version %d", version)
	}

	if binary.BigEndian.Uint64(h[8:16]) != 0 || binary.BigEndian.Uint32(h[16:20]) != 0 {
		return fmt.Errorf("qcow2 backing file is unsupported")
	}

	if binary.BigEndian.Uint64(h[24:32]) == 0 {
		return fmt.Errorf("invalid qcow2 virtual size")
	}

	if version == 3 {
		if _, err := io.ReadFull(f, h[72:]); err != nil {
			return fmt.Errorf("read qcow2 v3 header: %w", err)
		}

		if binary.BigEndian.Uint64(h[72:80]) != 0 {
			return fmt.Errorf("unsupported qcow2 incompatible features")
		}

		headerLen := binary.BigEndian.Uint32(h[100:104])
		if headerLen < 104 || int64(headerLen) > info.Size() {
			return fmt.Errorf("invalid qcow2 header length")
		}
	}

	return nil
}
