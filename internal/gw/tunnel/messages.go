// Package tunnel implements the gateway-side WSS protocol client.
package tunnel

import (
	"encoding/json"
	"time"
)

// AuthFrame is the first message the gateway sends after connect.
type AuthFrame struct {
	Type      string    `json:"type"` // "auth"
	Token     string    `json:"token"`
	GatewayID string    `json:"gateway_id"`
	Version   string    `json:"version"`
	Manifest  *Manifest `json:"manifest,omitempty"`
}

type Manifest struct {
	Database   *DatabaseManifest `json:"database,omitempty"`
	Connectors []string          `json:"connectors"`
	Tools      []string          `json:"tools_supported"`
}

type DatabaseManifest struct {
	Type            string   `json:"type"`
	Schemas         []string `json:"schemas"`
	Tables          []string `json:"tables"`
	BlockedColumns  []string `json:"blocked_columns,omitempty"`
	MaxRowsPerQuery int      `json:"max_rows_per_query"`
	ReadOnly        bool     `json:"read_only"`
}

// ToolRequest is the platform-→-gateway message shape.
type ToolRequest struct {
	Type      string          `json:"type"` // "tool_request"
	RequestID string          `json:"request_id"`
	Tool      string          `json:"tool"`
	Params    json.RawMessage `json:"params"`
}

// ToolResponse is gateway-→-platform success.
type ToolResponse struct {
	Type      string         `json:"type"` // "tool_response"
	RequestID string         `json:"request_id"`
	Result    map[string]any `json:"result"`
	Trace     []TraceStep    `json:"trace,omitempty"`
}

// ToolError is gateway-→-platform failure.
type ToolError struct {
	Type      string      `json:"type"` // "tool_error"
	RequestID string      `json:"request_id"`
	Error     string      `json:"error"`
	Trace     []TraceStep `json:"trace,omitempty"`
}

// TraceStep mirrors backend.app.schemas.gateway.TraceStep.
type TraceStep struct {
	Step       string `json:"step"`
	Command    string `json:"command"`
	DurationMs int    `json:"duration_ms"`
	Result     string `json:"result,omitempty"`
	Found      *int   `json:"found,omitempty"`
}

// Heartbeat is sent by the gateway every N seconds.
type Heartbeat struct {
	Type    string `json:"type"` // "heartbeat"
	Status  string `json:"status"`
	Uptime  int    `json:"uptime_seconds"`
	Queries int    `json:"queries_served"`
}

// QueryParams is the params shape for tool="query".
type QueryParams struct {
	SQL       string `json:"sql"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
}

// IngestConfig is platform-→-gateway: every endpoint the gateway reads into sensor
// readings. Version changes exactly when the mappings do; the gateway swaps its
// workers on a new version.
type IngestConfig struct {
	Type     string          `json:"type"` // "ingest_config"
	Version  int             `json:"version"`
	Mappings []IngestMapping `json:"mappings"`
}

// IngestMapping is one OPC-UA server or Modbus device and the points read from it.
type IngestMapping struct {
	ID             string        `json:"id"`
	Connector      string        `json:"connector"` // "opcua" | "modbus"
	Host           string        `json:"host"`
	Port           int           `json:"port"`
	UnitID         int           `json:"unit_id"`
	SensorDeviceID string        `json:"sensor_device_id"`
	Points         []IngestPoint `json:"points"`
}

// IngestPoint is one value: an OPC-UA NodeId (ns=2;s=Line3.Temp) or a Modbus
// address (coil|discrete|input|holding:<0-based>), scaled before it is sent.
type IngestPoint struct {
	SensorKey   string  `json:"sensor_key"`
	Address     string  `json:"address"`
	DataType    string  `json:"data_type"` // bool|int16|uint16|int32|uint32|float32 (Modbus)
	Scale       float64 `json:"scale"`
	Unit        string  `json:"unit,omitempty"`
	DeviceClass string  `json:"device_class,omitempty"`
	IntervalMs  int     `json:"interval_ms"`
}

// SensorReadings is gateway-→-platform: a batch of readings, plus how many were
// dropped while the tunnel was down.
type SensorReadings struct {
	Type     string               `json:"type"` // "sensor_readings"
	Readings []SensorReadingFrame `json:"readings"`
	Dropped  int                  `json:"dropped"`
}

// SensorReadingFrame matches the backend's SensorReadingInput field for field.
type SensorReadingFrame struct {
	SensorDeviceID string    `json:"sensor_device_id"`
	SensorKey      string    `json:"sensor_key"`
	Value          any       `json:"value"`
	Unit           string    `json:"unit,omitempty"`
	DeviceClass    string    `json:"device_class,omitempty"`
	RecordedAt     time.Time `json:"recorded_at"`
}
