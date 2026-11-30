package ingest

import (
	"context"
	"fmt"

	"github.com/yomiroco/yomiro-cli/internal/gw/tunnel"
)

// TestValue is one point's value (or why it couldn't be read) from a test read.
type TestValue struct {
	SensorKey string `json:"sensor_key"`
	Value     any    `json:"value,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ReadOnce reads every point of a mapping once, without buffering or sending anything.
func ReadOnce(ctx context.Context, m tunnel.IngestMapping) ([]TestValue, error) {
	switch m.Connector {
	case "modbus":
		return readModbusOnce(m)
	case "opcua":
		return readOPCUAOnce(ctx, m)
	default:
		return nil, fmt.Errorf("unknown connector %q", m.Connector)
	}
}
