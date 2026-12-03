// Package ingest reads plant data (OPC-UA subscriptions, Modbus polls) as the
// platform's ingest_config describes and sends it over the tunnel as
// sensor_readings batches.
package ingest

import (
	"context"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	"github.com/yomiroco/yomiro-cli/internal/gw/tunnel"
)

const (
	// DefaultBufferSize readings are kept while the tunnel is down; older ones are dropped.
	DefaultBufferSize = 10_000
	// DefaultBatchSize readings fill one sensor_readings frame.
	DefaultBatchSize = 100
	// DefaultFlushInterval is how long a partial batch waits.
	DefaultFlushInterval = time.Second
)

// Sender delivers one batch to the platform. An error means the tunnel is down:
// the batch stays buffered and is retried.
type Sender func(ctx context.Context, batch tunnel.SensorReadings) error

// worker reads one mapping until ctx ends or its endpoint fails.
type worker func(ctx context.Context, m tunnel.IngestMapping, emit func(tunnel.SensorReadingFrame)) error

// Runner owns one worker per mapping and the buffer between them and the tunnel.
type Runner struct {
	BufferSize    int
	BatchSize     int
	FlushInterval time.Duration
	MaxBackoff    time.Duration
	Log           io.Writer

	// workers by connector; swapped in tests.
	connectors map[string]worker

	mu         sync.Mutex
	base       context.Context
	sender     Sender
	buf        []tunnel.SensorReadingFrame
	dropped    int // not yet reported to the platform
	evicted    int // ever dropped from the front of buf
	version    int
	configured bool
	pending    *tunnel.IngestConfig
	running    map[string]context.CancelFunc
	wake       chan struct{}
}

// NewRunner builds a Runner with the default buffer, batch and flush sizes.
func NewRunner(maxBackoff time.Duration, log io.Writer) *Runner {
	if maxBackoff <= 0 {
		maxBackoff = 60 * time.Second
	}
	return &Runner{
		BufferSize:    DefaultBufferSize,
		BatchSize:     DefaultBatchSize,
		FlushInterval: DefaultFlushInterval,
		MaxBackoff:    maxBackoff,
		Log:           log,
		connectors:    map[string]worker{"opcua": subscribeOPCUA, "modbus": pollModbus},
		running:       map[string]context.CancelFunc{},
		wake:          make(chan struct{}, 1),
	}
}

// SetSender points the runner at the live tunnel; nil while disconnected.
func (r *Runner) SetSender(s Sender) {
	r.mu.Lock()
	r.sender = s
	r.mu.Unlock()
	r.nudge()
}

// Start runs workers and the batch flusher under ctx; a config applied before Start runs now.
func (r *Runner) Start(ctx context.Context) {
	r.mu.Lock()
	r.base = ctx
	pending := r.pending
	r.pending = nil
	r.mu.Unlock()
	if pending != nil {
		r.Apply(*pending)
	}
	go r.flushLoop(ctx)
}

func (r *Runner) flushLoop(ctx context.Context) {
	ticker := time.NewTicker(r.FlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.wake:
		}
		r.flush(ctx)
	}
}

// Apply swaps the workers when the config's version differs from the running one.
func (r *Runner) Apply(cfg tunnel.IngestConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.base == nil {
		r.pending = &cfg
		return
	}
	if r.configured && cfg.Version == r.version {
		return
	}
	for id, cancel := range r.running {
		cancel()
		delete(r.running, id)
	}
	r.version, r.configured = cfg.Version, true
	for _, m := range cfg.Mappings {
		work, ok := r.connectors[m.Connector]
		if !ok {
			r.logf("ingest: mapping %s has unknown connector %q; skipped\n", m.ID, m.Connector)
			continue
		}
		ctx, cancel := context.WithCancel(r.base)
		r.running[m.ID] = cancel
		go r.supervise(ctx, cancel, m, work)
	}
}

// Active lists the mappings with a running worker.
func (r *Runner) Active() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0, len(r.running))
	for id := range r.running {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// supervise restarts a failed worker after a backoff that doubles up to MaxBackoff.
func (r *Runner) supervise(ctx context.Context, cancel context.CancelFunc, m tunnel.IngestMapping, work worker) {
	defer cancel()
	backoff := time.Second
	for {
		started := time.Now()
		err := work(ctx, m, r.record)
		if ctx.Err() != nil {
			return
		}
		// A worker that ran a while before failing gets a fresh backoff.
		if time.Since(started) > r.MaxBackoff {
			backoff = time.Second
		}
		r.logf("ingest: %s://%s:%d failed (%v); retrying in %s\n", m.Connector, m.Host, m.Port, err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, r.MaxBackoff)
	}
}

// record buffers one reading, dropping the oldest once the buffer is full.
func (r *Runner) record(f tunnel.SensorReadingFrame) {
	r.mu.Lock()
	r.buf = append(r.buf, f)
	if over := len(r.buf) - r.BufferSize; over > 0 {
		r.buf = r.buf[over:]
		r.dropped += over
		r.evicted += over
	}
	full := len(r.buf) >= r.BatchSize
	r.mu.Unlock()
	if full {
		r.nudge()
	}
}

func (r *Runner) flush(ctx context.Context) {
	for {
		r.mu.Lock()
		if r.sender == nil || (len(r.buf) == 0 && r.dropped == 0) {
			r.mu.Unlock()
			return
		}
		n := min(len(r.buf), r.BatchSize)
		batch := tunnel.SensorReadings{
			Type:     "sensor_readings",
			Readings: append([]tunnel.SensorReadingFrame(nil), r.buf[:n]...),
			Dropped:  r.dropped,
		}
		send := r.sender
		evictedBefore := r.evicted
		r.mu.Unlock()

		if err := send(ctx, batch); err != nil {
			return
		}
		r.mu.Lock()
		// Readings that arrived during the send may have pushed some of this batch out already.
		stillBuffered := max(0, n-(r.evicted-evictedBefore))
		r.buf = r.buf[stillBuffered:]
		r.dropped -= batch.Dropped
		more := len(r.buf) >= r.BatchSize
		r.mu.Unlock()
		if !more {
			return
		}
	}
}

func (r *Runner) nudge() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *Runner) logf(format string, args ...any) {
	if r.Log != nil {
		fmt.Fprintf(r.Log, format, args...)
	}
}

// scaled applies a point's scale to a numeric value; other values pass through.
func scaled(p tunnel.IngestPoint, v float64) float64 {
	if p.Scale == 0 {
		return v
	}
	return v * p.Scale
}

func reading(m tunnel.IngestMapping, p tunnel.IngestPoint, value any) tunnel.SensorReadingFrame {
	return tunnel.SensorReadingFrame{
		SensorDeviceID: m.SensorDeviceID,
		SensorKey:      p.SensorKey,
		Value:          value,
		Unit:           p.Unit,
		DeviceClass:    p.DeviceClass,
		RecordedAt:     time.Now().UTC(),
	}
}
