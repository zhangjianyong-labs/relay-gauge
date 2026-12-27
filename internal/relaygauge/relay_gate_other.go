//go:build !linux

package relaygauge

import "os"

// Local systemd deployment only applies to Linux.
func acquireRelayGate() (*os.File, error) { return nil, nil }
