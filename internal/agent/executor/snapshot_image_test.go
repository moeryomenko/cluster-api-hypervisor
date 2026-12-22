package executor

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestInspectStandaloneQCOW2(t *testing.T) {
	header := func(version uint32) []byte {
		b := make([]byte, 104)
		copy(b, []byte{'Q', 'F', 'I', 0xfb})
		binary.BigEndian.PutUint32(b[4:8], version)
		binary.BigEndian.PutUint64(b[24:32], 1<<30)
		binary.BigEndian.PutUint32(b[100:104], 104)

		return b
	}

	cases := []struct {
		name     string
		makeData func() []byte
		wantErr  bool
	}{
		{"version2", func() []byte { return header(2)[:72] }, false},
		{"version3", func() []byte { return header(3) }, false},
		{"short", func() []byte { return header(3)[:80] }, true},
		{"bad magic", func() []byte { b := header(3); b[0] = 0; return b }, true},
		{"version", func() []byte { return header(4) }, true},
		{"backing offset", func() []byte { b := header(3); b[15] = 1; return b }, true},
		{"backing size", func() []byte { b := header(3); b[19] = 1; return b }, true},
		{"external data", func() []byte { b := header(3); b[79] = 4; return b }, true},
		{"unknown features", func() []byte { b := header(3); b[72] = 128; return b }, true},
		{"empty virtual size", func() []byte { b := header(3); clear(b[24:32]); return b }, true},
		{"header length", func() []byte { b := header(3); binary.BigEndian.PutUint32(b[100:], 105); return b }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "disk")
			if err := os.WriteFile(p, tc.makeData(), 0o600); err != nil {
				t.Fatal(err)
			}

			err := inspectStandaloneQCOW2(p)
			if (err != nil) != tc.wantErr {
				t.Fatalf("got %v, want error %v", err, tc.wantErr)
			}
		})
	}

	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()

		p := filepath.Join(dir, "disk")
		if err := os.WriteFile(p, header(3), 0o600); err != nil {
			t.Fatal(err)
		}

		link := filepath.Join(dir, "link")
		if err := os.Symlink(p, link); err != nil {
			t.Fatal(err)
		}

		if err := inspectStandaloneQCOW2(link); err == nil {
			t.Fatal("accepted symlink")
		}
	})
}
