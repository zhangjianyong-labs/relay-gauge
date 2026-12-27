package relaygauge

import (
	"errors"
	"log/slog"
	"os"
	"syscall"
)

// The private proc directory identifies this process even when two services
// share an executable. deploy-local holds the exclusive lock until stop.
func acquireRelayGate() (*os.File, error) {
	gate, err := os.Open("/proc/self/fd")
	if err == nil {
		err = syscall.Flock(int(gate.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			return gate, nil
		}
		gate.Close()
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		slog.Error("relay.gate_unavailable", "event", "relay.gate_unavailable", "error", err.Error())
	}
	return nil, err
}
