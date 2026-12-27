package dubiaspackage

import (
	"embed"
	"os"
	"path/filepath"
	"sync"
)

// Pin the release outside its manifest. Updating either value requires rebuilding
// RelayGauge; the service never trusts a path, digest or update URL from a caller.
const (
	BuiltinVersion = "dubias-567fb2bf8c38-r1"
	BuiltinDigest  = "e214d4e6189f3bac3ab86bc81a61c80ec97bddaa250e2bd6c163277f471afdd5"
)

//go:embed builtin/LICENSE-DUBIAS builtin/manifest.json builtin/questions.json builtin/shared_detector.bin builtin/unified_bank.json
var builtin embed.FS

// ExtractBuiltin provides the SDK and isolated scorer a private read-only copy.
// The caller must retain it until all scoring processes have exited.
func ExtractBuiltin() (string, func(), error) {
	dir, err := os.MkdirTemp("", "relaygauge-fingerprint-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := sync.OnceFunc(func() {
		_ = os.Chmod(dir, 0700)
		_ = os.RemoveAll(dir)
	})
	for _, name := range packageFiles {
		var data []byte
		data, err = builtin.ReadFile("builtin/" + name)
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, name), data, 0400)
		}
		if err != nil {
			cleanup()
			return "", nil, err
		}
	}
	if err = os.Chmod(dir, 0500); err != nil {
		cleanup()
		return "", nil, err
	}
	return dir, cleanup, nil
}
