package ingest

import (
	"context"
	"fmt"
	"time"

	ua "github.com/gopcua/opcua"
	uaproto "github.com/gopcua/opcua/ua"
	"github.com/yomiroco/yomiro-cli/internal/gw/tunnel"
)

const (
	opcuaConnectTimeout = 5 * time.Second
	opcuaCloseTimeout   = 2 * time.Second
)

// closeQuietly ends a session without waiting long on a server that may already be gone.
func closeQuietly(client *ua.Client) {
	ctx, cancel := context.WithTimeout(context.Background(), opcuaCloseTimeout)
	defer cancel()
	_ = client.Close(ctx)
}

func connectOPCUA(ctx context.Context, m tunnel.IngestMapping) (*ua.Client, error) {
	endpoint := fmt.Sprintf("opc.tcp://%s:%d", m.Host, m.Port)
	client, err := ua.NewClient(endpoint, ua.SecurityMode(uaproto.MessageSecurityModeNone), ua.AuthAnonymous())
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, opcuaConnectTimeout)
	defer cancel()
	if err := client.Connect(cctx); err != nil {
		return nil, err
	}
	return client, nil
}

// opcuaValue turns a node's value into a reading value: numbers scaled, bools and text as they are.
func opcuaValue(p tunnel.IngestPoint, v any) any {
	switch x := v.(type) {
	case bool, string:
		return x
	case float64:
		return scaled(p, x)
	case float32:
		return scaled(p, float64(x))
	case int8:
		return scaled(p, float64(x))
	case int16:
		return scaled(p, float64(x))
	case int32:
		return scaled(p, float64(x))
	case int64:
		return scaled(p, float64(x))
	case uint8:
		return scaled(p, float64(x))
	case uint16:
		return scaled(p, float64(x))
	case uint32:
		return scaled(p, float64(x))
	case uint64:
		return scaled(p, float64(x))
	default:
		return fmt.Sprint(x)
	}
}

// subscribeOPCUA keeps one subscription (interval = the fastest point's) with an item per point.
func subscribeOPCUA(ctx context.Context, m tunnel.IngestMapping, emit func(tunnel.SensorReadingFrame)) error {
	client, err := connectOPCUA(ctx, m)
	if err != nil {
		return err
	}
	defer closeQuietly(client)

	interval := time.Hour
	for _, p := range m.Points {
		interval = min(interval, time.Duration(max(p.IntervalMs, 100))*time.Millisecond)
	}
	notify := make(chan *ua.PublishNotificationData, 64)
	sub, err := client.Subscribe(ctx, &ua.SubscriptionParameters{Interval: interval}, notify)
	if err != nil {
		return err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), opcuaCloseTimeout)
		defer cancel()
		_ = sub.Cancel(ctx)
	}()

	items := make([]*uaproto.MonitoredItemCreateRequest, 0, len(m.Points))
	for i, p := range m.Points {
		id, err := uaproto.ParseNodeID(p.Address)
		if err != nil {
			return fmt.Errorf("bad NodeId %q: %w", p.Address, err)
		}
		items = append(items, ua.NewMonitoredItemCreateRequestWithDefaults(id, uaproto.AttributeIDValue, uint32(i)))
	}
	res, err := sub.Monitor(ctx, uaproto.TimestampsToReturnBoth, items...)
	if err != nil {
		return err
	}
	for i, r := range res.Results {
		if r.StatusCode != uaproto.StatusOK {
			return fmt.Errorf("monitor %s: %v", m.Points[i].Address, r.StatusCode)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case n := <-notify:
			if n.Error != nil {
				return n.Error
			}
			change, ok := n.Value.(*uaproto.DataChangeNotification)
			if !ok {
				continue
			}
			for _, item := range change.MonitoredItems {
				if int(item.ClientHandle) >= len(m.Points) || item.Value == nil || item.Value.Value == nil {
					continue
				}
				p := m.Points[item.ClientHandle]
				emit(reading(m, p, opcuaValue(p, item.Value.Value.Value())))
			}
		}
	}
}

// readOPCUAOnce reads every point once, for a test read.
func readOPCUAOnce(ctx context.Context, m tunnel.IngestMapping) ([]TestValue, error) {
	client, err := connectOPCUA(ctx, m)
	if err != nil {
		return nil, err
	}
	defer closeQuietly(client)
	out := make([]TestValue, 0, len(m.Points))
	for _, p := range m.Points {
		id, err := uaproto.ParseNodeID(p.Address)
		if err != nil {
			out = append(out, TestValue{SensorKey: p.SensorKey, Error: err.Error()})
			continue
		}
		resp, err := client.Read(ctx, &uaproto.ReadRequest{NodesToRead: []*uaproto.ReadValueID{{NodeID: id, AttributeID: uaproto.AttributeIDValue}}})
		switch {
		case err != nil:
			out = append(out, TestValue{SensorKey: p.SensorKey, Error: err.Error()})
		case len(resp.Results) == 0 || resp.Results[0].Status != uaproto.StatusOK:
			out = append(out, TestValue{SensorKey: p.SensorKey, Error: "node unreadable"})
		default:
			out = append(out, TestValue{SensorKey: p.SensorKey, Value: opcuaValue(p, resp.Results[0].Value.Value())})
		}
	}
	return out, nil
}
