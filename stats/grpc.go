package stats

import (
	"context"
	"time"

	"github.com/quantumwake/statefs/stats/statspb"
)

// Service exposes a Collector as the statspb.Stats gRPC service. Register it
// on the component's gRPC server alongside its data-plane services:
//
//	statspb.RegisterStatsServer(grpcServer, stats.NewService(collector))
type Service struct {
	statspb.UnimplementedStatsServer

	c *Collector
}

// NewService wraps a collector for gRPC serving.
func NewService(c *Collector) *Service {
	return &Service{c: c}
}

// Get returns one snapshot.
func (s *Service) Get(ctx context.Context, _ *statspb.GetRequest) (*statspb.Snapshot, error) {
	return s.c.Snapshot(ctx), nil
}

// Watch streams a snapshot every interval until the client goes away.
func (s *Service) Watch(req *statspb.WatchRequest, stream statspb.Stats_WatchServer) error {
	// Default 1s; floor at 50ms so a bad client cannot spin the sampler.
	interval := time.Duration(req.IntervalMs) * time.Millisecond
	if interval < 50*time.Millisecond {
		interval = time.Second
	}

	ctx := stream.Context()
	tick := time.NewTicker(interval)
	defer tick.Stop()

	for {
		// Sample and ship one snapshot; a send error means the client is gone.
		if err := stream.Send(s.c.Snapshot(ctx)); err != nil {
			return nil
		}

		// Wait out the interval (or the client disconnect).
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}
