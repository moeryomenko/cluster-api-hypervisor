package executor

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/inventory"
)

// AdoptSnapshotDisks reserves a copied snapshot disk set under a held fence.
func (e *Executor) AdoptSnapshotDisks(
	ctx context.Context,
	installationID, ownerNodeID string,
	disks []inventory.SnapshotDiskImport,
) error {
	if e.Store == nil || e.NodeID == "" || installationID == "" || ownerNodeID == "" ||
		!filepath.IsAbs(e.Artifacts.Root) ||
		filepath.Clean(e.Artifacts.Root) != e.Artifacts.Root ||
		len(disks) == 0 ||
		len(disks) > 4096 {
		return fmt.Errorf("invalid snapshot disk import")
	}

	records := make([]inventory.Disk, 0, len(disks))
	known := make(map[string]bool)

	infos := make([]os.FileInfo, 0, len(disks))
	for _, item := range disks {
		if err := ctx.Err(); err != nil {
			return err
		}

		if item.OwnerUID == "" || len(item.Path) > 4096 || known[item.Path] {
			return fmt.Errorf("invalid snapshot disk")
		}

		known[item.Path] = true

		kind := "additional"
		if item.Root {
			kind = "root"

			if !strings.EqualFold(filepath.Ext(item.Path), ".qcow2") {
				return fmt.Errorf("root disk must be qcow2")
			}
		}

		d := inventory.Disk{
			InstallationID: installationID,
			NodeID:         ownerNodeID,
			OwnerUID:       item.OwnerUID,
			Path:           item.Path,
			Kind:           kind,
		}
		if err := inspectInventoryDisk(e.Artifacts.Root, d, true); err != nil {
			return err
		}

		info, err := os.Stat(item.Path)
		if err != nil {
			return err
		}

		for _, prior := range infos {
			if os.SameFile(info, prior) {
				return fmt.Errorf("aliased disk")
			}
		}

		infos = append(infos, info)

		expected, err := hex.DecodeString(item.SHA256)
		if err != nil || len(expected) != sha256.Size || strings.ToLower(item.SHA256) != item.SHA256 {
			return fmt.Errorf("invalid sha256")
		}

		f, err := os.Open(item.Path)
		if err != nil {
			return err
		}

		h := sha256.New()
		buf := make([]byte, 128*1024)

		for {
			if err = ctx.Err(); err != nil {
				break
			}

			var n int

			n, err = f.Read(buf)
			if n > 0 {
				_, _ = h.Write(buf[:n])
			}

			if err != nil {
				if err == io.EOF {
					err = nil
				}

				break
			}
		}

		closeErr := f.Close()

		if err != nil {
			return err
		}

		if closeErr != nil {
			return closeErr
		}

		if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), item.SHA256) {
			return fmt.Errorf("disk checksum mismatch")
		}

		records = append(records, d)
	}

	if err := scanArtifactRoot(ctx, e.Artifacts.Root, known); err != nil {
		return err
	}

	ordered := slices.Clone(disks)
	slices.SortFunc(ordered, func(a, b inventory.SnapshotDiskImport) int { return cmp.Compare(a.Path, b.Path) })

	encoded, err := json.Marshal(ordered)
	if err != nil {
		return err
	}

	digest := sha256.Sum256(encoded)

	return e.Store.ReserveSnapshotDisks(installationID, ownerNodeID, hex.EncodeToString(digest[:]), records)
}
