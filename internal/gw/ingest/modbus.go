package ingest

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	mb "github.com/simonvetter/modbus"
	"github.com/yomiroco/yomiro-cli/internal/gw/tunnel"
)

const (
	modbusTimeout = 3 * time.Second
	// Protocol limits per read request.
	maxRegistersPerRead = 125
	maxBitsPerRead      = 2000
)

// modbusPoint is a point with its parsed table and address.
type modbusPoint struct {
	tunnel.IngestPoint
	table string // coil | discrete | input | holding
	addr  uint16
	width uint16 // registers (or bits) the value spans
}

func (p modbusPoint) end() uint16 { return p.addr + p.width }

func parseModbusPoint(p tunnel.IngestPoint) (modbusPoint, error) {
	table, raw, ok := strings.Cut(p.Address, ":")
	addr, err := strconv.ParseUint(raw, 10, 16)
	if !ok || err != nil {
		return modbusPoint{}, fmt.Errorf("bad Modbus address %q", p.Address)
	}
	width := uint16(1)
	switch p.DataType {
	case "int32", "uint32", "float32":
		width = 2
	}
	switch table {
	case "coil", "discrete", "input", "holding":
	default:
		return modbusPoint{}, fmt.Errorf("bad Modbus table in %q", p.Address)
	}
	return modbusPoint{IngestPoint: p, table: table, addr: uint16(addr), width: width}, nil
}

// span is one read request covering contiguous points of one table.
type span struct {
	table  string
	start  uint16
	end    uint16
	points []modbusPoint
}

// groupSpans merges points of a table into as few reads as the protocol allows.
func groupSpans(points []modbusPoint) []span {
	sorted := append([]modbusPoint(nil), points...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].table != sorted[j].table {
			return sorted[i].table < sorted[j].table
		}
		return sorted[i].addr < sorted[j].addr
	})
	var spans []span
	for _, p := range sorted {
		limit := uint16(maxRegistersPerRead)
		if p.table == "coil" || p.table == "discrete" {
			limit = maxBitsPerRead
		}
		if n := len(spans); n > 0 {
			last := &spans[n-1]
			if last.table == p.table && p.addr <= last.end && max(last.end, p.end())-last.start <= limit {
				last.end = max(last.end, p.end())
				last.points = append(last.points, p)
				continue
			}
		}
		spans = append(spans, span{table: p.table, start: p.addr, end: p.end(), points: []modbusPoint{p}})
	}
	return spans
}

func decodeRegisters(p modbusPoint, regs []uint16) any {
	word := uint32(regs[0])
	if p.width == 2 {
		word = uint32(regs[0])<<16 | uint32(regs[1]) // big-endian words
	}
	var v float64
	switch p.DataType {
	case "int16":
		v = float64(int16(regs[0]))
	case "uint16":
		v = float64(regs[0])
	case "int32":
		v = float64(int32(word))
	case "uint32":
		v = float64(word)
	default: // float32
		v = float64(math.Float32frombits(word))
	}
	return scaled(p.IngestPoint, v)
}

// readSpan reads one span and returns each point's value by sensor key.
func readSpan(client *mb.ModbusClient, s span) (map[string]any, error) {
	qty := s.end - s.start
	values := map[string]any{}
	switch s.table {
	case "coil", "discrete":
		read := client.ReadCoils
		if s.table == "discrete" {
			read = client.ReadDiscreteInputs
		}
		bits, err := read(s.start, qty)
		if err != nil {
			return nil, err
		}
		for _, p := range s.points {
			values[p.SensorKey] = bits[p.addr-s.start]
		}
	default:
		regType := mb.HOLDING_REGISTER
		if s.table == "input" {
			regType = mb.INPUT_REGISTER
		}
		regs, err := client.ReadRegisters(s.start, qty, regType)
		if err != nil {
			return nil, err
		}
		for _, p := range s.points {
			values[p.SensorKey] = decodeRegisters(p, regs[p.addr-s.start:p.end()-s.start])
		}
	}
	return values, nil
}

func openModbus(m tunnel.IngestMapping) (*mb.ModbusClient, []modbusPoint, error) {
	points := make([]modbusPoint, 0, len(m.Points))
	for _, p := range m.Points {
		mp, err := parseModbusPoint(p)
		if err != nil {
			return nil, nil, err
		}
		points = append(points, mp)
	}
	client, err := mb.NewClient(&mb.ClientConfiguration{
		URL:     fmt.Sprintf("tcp://%s:%d", m.Host, m.Port),
		Timeout: modbusTimeout,
	})
	if err != nil {
		return nil, nil, err
	}
	if err := client.Open(); err != nil {
		return nil, nil, err
	}
	if err := client.SetUnitId(uint8(m.UnitID)); err != nil {
		client.Close()
		return nil, nil, err
	}
	return client, points, nil
}

// pollModbus reads each point on its interval, one request per contiguous span.
func pollModbus(ctx context.Context, m tunnel.IngestMapping, emit func(tunnel.SensorReadingFrame)) error {
	client, points, err := openModbus(m)
	if err != nil {
		return err
	}
	defer client.Close()

	byInterval := map[int][]modbusPoint{}
	for _, p := range points {
		byInterval[max(p.IntervalMs, 100)] = append(byInterval[max(p.IntervalMs, 100)], p)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for interval, group := range byInterval {
		spans := groupSpans(group)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(time.Duration(interval) * time.Millisecond)
			defer ticker.Stop()
			for {
				for _, s := range spans {
					values, err := readSpan(client, s)
					if err != nil {
						cancel(err)
						return
					}
					for _, p := range s.points {
						emit(reading(m, p.IngestPoint, values[p.SensorKey]))
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	wg.Wait()
	if cause := context.Cause(ctx); cause != nil && cause != context.Canceled {
		return cause
	}
	return nil
}

// readModbusOnce reads every point once, for a test read.
func readModbusOnce(m tunnel.IngestMapping) ([]TestValue, error) {
	client, points, err := openModbus(m)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	out := make([]TestValue, 0, len(points))
	for _, s := range groupSpans(points) {
		values, err := readSpan(client, s)
		for _, p := range s.points {
			if err != nil {
				out = append(out, TestValue{SensorKey: p.SensorKey, Error: err.Error()})
			} else {
				out = append(out, TestValue{SensorKey: p.SensorKey, Value: values[p.SensorKey]})
			}
		}
	}
	return out, nil
}
