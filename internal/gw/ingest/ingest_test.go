package ingest

import (
	"context"
	"fmt"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/gopcua/opcua/server"
	uaproto "github.com/gopcua/opcua/ua"
	mb "github.com/simonvetter/modbus"
	"github.com/yomiroco/yomiro-cli/internal/gw/tunnel"
)

// capture is a tunnel that records every batch it accepts.
type capture struct {
	mu      sync.Mutex
	batches []tunnel.SensorReadings
}

func (c *capture) send(_ context.Context, b tunnel.SensorReadings) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.batches = append(c.batches, b)
	return nil
}

func (c *capture) readings() []tunnel.SensorReadingFrame {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []tunnel.SensorReadingFrame
	for _, b := range c.batches {
		out = append(out, b.Readings...)
	}
	return out
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func startRunner(t *testing.T) (*Runner, context.CancelFunc) {
	t.Helper()
	r := NewRunner(time.Second, nil)
	r.FlushInterval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	t.Cleanup(cancel)
	return r, cancel
}

// plc serves one float32 across holding registers 100-101 and a coil at 7.
type plc struct{}

func (plc) HandleCoils(req *mb.CoilsRequest) ([]bool, error) {
	out := make([]bool, req.Quantity)
	for i := range out {
		out[i] = req.Addr+uint16(i) == 7
	}
	return out, nil
}
func (plc) HandleDiscreteInputs(req *mb.DiscreteInputsRequest) ([]bool, error) {
	return make([]bool, req.Quantity), nil
}
func (plc) HandleHoldingRegisters(req *mb.HoldingRegistersRequest) ([]uint16, error) {
	bits := math.Float32bits(1812.5)
	regs := map[uint16]uint16{100: uint16(bits >> 16), 101: uint16(bits)}
	out := make([]uint16, req.Quantity)
	for i := range out {
		out[i] = regs[req.Addr+uint16(i)]
	}
	return out, nil
}
func (plc) HandleInputRegisters(req *mb.InputRegistersRequest) ([]uint16, error) {
	return make([]uint16, req.Quantity), nil
}

func TestModbusPollScalesAndBatchesReadings(t *testing.T) {
	port := freePort(t)
	srv, err := mb.NewServer(&mb.ServerConfiguration{URL: fmt.Sprintf("tcp://127.0.0.1:%d", port), MaxClients: 4}, plc{})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Stop() }()

	r, _ := startRunner(t)
	tun := &capture{}
	r.SetSender(tun.send)
	r.Apply(tunnel.IngestConfig{Version: 1, Mappings: []tunnel.IngestMapping{{
		ID: "plc", Connector: "modbus", Host: "127.0.0.1", Port: port, UnitID: 1, SensorDeviceID: "plc-3",
		Points: []tunnel.IngestPoint{
			{SensorKey: "oven.temp", Address: "holding:100", DataType: "float32", Scale: 0.1, Unit: "C", IntervalMs: 100},
			{SensorKey: "door.open", Address: "coil:7", DataType: "bool", IntervalMs: 100},
		},
	}}})

	waitFor(t, "both points read", func() bool { return len(tun.readings()) >= 2 })
	byKey := map[string]tunnel.SensorReadingFrame{}
	for _, f := range tun.readings() {
		byKey[f.SensorKey] = f
	}
	temp := byKey["oven.temp"]
	if v, ok := temp.Value.(float64); !ok || math.Abs(v-181.25) > 1e-6 || temp.Unit != "C" || temp.SensorDeviceID != "plc-3" {
		t.Fatalf("oven.temp = %+v, want 181.25 C on plc-3", temp)
	}
	if byKey["door.open"].Value != true {
		t.Fatalf("door.open = %+v, want true", byKey["door.open"])
	}
}

func TestReadingsBeyondTheBufferAreDroppedOldestFirstWhileTheTunnelIsDown(t *testing.T) {
	r, _ := startRunner(t)
	for i := range 20_000 {
		r.record(tunnel.SensorReadingFrame{SensorKey: fmt.Sprint(i)})
	}
	tun := &capture{}
	r.SetSender(tun.send)

	waitFor(t, "the buffer to drain", func() bool { return len(tun.readings()) == 10_000 })
	first := tun.batches[0]
	if first.Dropped != 10_000 || first.Readings[0].SensorKey != "10000" || len(first.Readings) != DefaultBatchSize {
		t.Fatalf("first batch: dropped=%d first=%s size=%d", first.Dropped, first.Readings[0].SensorKey, len(first.Readings))
	}
	if tun.batches[1].Dropped != 0 {
		t.Fatalf("dropped readings were reported twice")
	}
}

func TestANewVersionWithoutAMappingStopsItsWorker(t *testing.T) {
	r, _ := startRunner(t)
	blocked := func(ctx context.Context, _ tunnel.IngestMapping, _ func(tunnel.SensorReadingFrame)) error {
		<-ctx.Done()
		return nil
	}
	r.connectors = map[string]worker{"modbus": blocked, "opcua": blocked}
	a := tunnel.IngestMapping{ID: "a", Connector: "modbus"}
	b := tunnel.IngestMapping{ID: "b", Connector: "opcua"}

	r.Apply(tunnel.IngestConfig{Version: 1, Mappings: []tunnel.IngestMapping{a, b}})
	r.Apply(tunnel.IngestConfig{Version: 1}) // same version: nothing changes
	if got := r.Active(); fmt.Sprint(got) != "[a b]" {
		t.Fatalf("after v1 active = %v", got)
	}
	r.Apply(tunnel.IngestConfig{Version: 2, Mappings: []tunnel.IngestMapping{a}})
	if got := r.Active(); fmt.Sprint(got) != "[a]" {
		t.Fatalf("after v2 active = %v, want [a]", got)
	}
}

func TestAnOPCUANodeChangeArrivesAsOneReading(t *testing.T) {
	port := freePort(t)
	srv := server.New(
		server.EnableSecurity("None", uaproto.MessageSecurityModeNone),
		server.EnableAuthMode(uaproto.UserTokenTypeAnonymous),
		server.EndPoint("127.0.0.1", port),
	)
	plant := server.NewMapNamespace(srv, "Plant")
	ns := srv.AddNamespace(plant)
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	plant.SetValue("Line3.Temp", 20.0)

	r, stop := startRunner(t)
	defer stop() // before the server closes, so the client hangs up cleanly
	tun := &capture{}
	r.SetSender(tun.send)
	r.Apply(tunnel.IngestConfig{Version: 1, Mappings: []tunnel.IngestMapping{{
		ID: "opc", Connector: "opcua", Host: "127.0.0.1", Port: port, SensorDeviceID: "line-3",
		Points: []tunnel.IngestPoint{{SensorKey: "line3.temp", Address: fmt.Sprintf("ns=%d;s=Line3.Temp", ns), Scale: 1, IntervalMs: 100}},
	}}})

	// The subscription reports the initial value first; a change then arrives as one more reading.
	waitFor(t, "the initial value", func() bool { return len(tun.readings()) >= 1 })
	before := len(tun.readings())
	plant.SetValue("Line3.Temp", 21.5)
	waitFor(t, "the change", func() bool { return len(tun.readings()) > before })
	time.Sleep(300 * time.Millisecond)
	after := tun.readings()[before:]
	if len(after) != 1 || after[0].Value != 21.5 || after[0].SensorKey != "line3.temp" {
		t.Fatalf("readings after the change = %+v, want one 21.5", after)
	}
}
