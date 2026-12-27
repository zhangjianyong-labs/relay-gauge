package dubiaspackage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuiltinPackage(t *testing.T) {
	dir, cleanup, err := ExtractBuiltin()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := Verify(dir, BuiltinDigest, true); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0500 {
		t.Fatal("package must be private and read-only")
	}
	for _, name := range packageFiles {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || name == DetectorName && digest(data) != SourceDetectorSHA256 {
			t.Fatalf("unexpected bundled file: %s", name)
		}
	}
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("package not removed")
	}
}
