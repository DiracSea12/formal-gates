package cli

import (
	"context"
	"os"
	"time"

	"formal-gates/internal/coordination"
)

var serveLivenessParentInterval = 30 * time.Second
var serveLivenessPingInterval = 60 * time.Second
var serveLivenessPingTimeout = 10 * time.Second

const serveLivenessMaxPingFailures = 3

// superviseServe ends the serve when its parent exits or host pings stop answering.
func superviseServe(ctx context.Context, ping func(context.Context) error, onDead func()) {
	parentPID := os.Getppid()
	parent := time.NewTicker(serveLivenessParentInterval)
	defer parent.Stop()
	ticker := time.NewTicker(serveLivenessPingInterval)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-parent.C:
			if !coordination.ProcessAlive(parentPID) {
				onDead()
				return
			}
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, serveLivenessPingTimeout)
			err := ping(pingCtx)
			cancel()
			if err == nil {
				failures = 0
			} else if failures++; failures >= serveLivenessMaxPingFailures {
				onDead()
				return
			}
		}
	}
}
