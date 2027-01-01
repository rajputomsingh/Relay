package main

import (
	"context"
	"fmt"
	"log"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Percentiles are nearest ranks in milliseconds, with null for no samples.
type percentiles struct{ P50, P95, P99 float64 }

func quantiles(samples []time.Duration) *percentiles {
	if len(samples) == 0 {
		return nil
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	q := func(p int) float64 { return float64(samples[(len(samples)*p+99)/100-1]) / float64(time.Millisecond) }
	return &percentiles{q(50), q(95), q(99)}
}

type scrapeMetrics struct {
	*metrics
	Commands        int64
	RefreshCommands int64
}

type metrics struct {
	Unavailable                                          int `json:",omitempty"`
	Target, Started, Success, Late, Errors, Timeouts     int
	SuccessPerSec, ErrorPct, TimeoutPct                  float64
	LatencyMS                                            *percentiles
	Skipped, EmptyClaims, ShutdownAttempts, WorkerErrors int
	FromEnqueueMS, ClaimCommandMS                        *percentiles
}

func (s *metrics) finish(seconds int, times []time.Duration) {
	s.SuccessPerSec = float64(s.Success) / float64(seconds)
	s.LatencyMS = quantiles(times)
	if s.Started > 0 {
		s.ErrorPct = 100 * float64(s.Errors) / float64(s.Started)
		s.TimeoutPct = 100 * float64(s.Timeouts) / float64(s.Started)
	}
}

type poolStats struct {
	Peak, Checkouts, CheckoutFailures, CommandFailures, CommandTimeouts int
	AvgUtilPct                                                          float64
	CheckoutMS                                                          *percentiles
}

type claim struct{ start, created time.Time }

// Reconstruct outstanding work from write acknowledgements. No sampling
// query competes for the pool. Only fan-out upserts rows in this workload.
const bin = 5 * time.Second

type interval struct {
	EndSecond                        int
	Enqueued, Delivered, Outstanding int
	ClaimMS                          *percentiles
	claims                           []time.Duration
}

type monitor struct {
	mu                               sync.Mutex
	start, end, last                 time.Time
	active                           int
	area                             time.Duration
	pool                             poolStats
	checkout, claims, service, queue []time.Duration
	delivery                         metrics
	byID                             map[bson.ObjectID]claim
	writes                           map[int64]claim
	timeline                         []interval
}

func (m *monitor) begin(start, end time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.start, m.last, m.end = start, start, end
	m.byID = make(map[bson.ObjectID]claim)
	m.writes = make(map[int64]claim)
	if span := end.Sub(start); span >= bin {
		m.timeline = make([]interval, (span+bin-1)/bin)
		for i := range m.timeline {
			m.timeline[i].EndSecond = int(min(span, bin*time.Duration(i+1)) / time.Second)
		}
	}
}

func (m *monitor) integrate(now time.Time) {
	m.area += now.Sub(m.last) * time.Duration(m.active)
	m.last = now
}

func (m *monitor) poolMonitor() *event.PoolMonitor {
	return &event.PoolMonitor{Event: func(e *event.PoolEvent) {
		m.mu.Lock()
		defer m.mu.Unlock()
		now := time.Now()
		if !now.Before(m.end) {
			return
		}
		switch e.Type {
		case event.ConnectionCheckedOut:
			m.integrate(now)
			m.active++
			m.pool.Peak = max(m.pool.Peak, m.active)
			m.checkout = append(m.checkout, e.Duration)
		case event.ConnectionCheckedIn:
			m.integrate(now)
			m.active--
		case event.ConnectionCheckOutFailed:
			m.pool.CheckoutFailures++
		}
	}}
}

// Count only driver commands from a tagged metrics operation on the shared pool.
type metricsCommandKey struct{}

// Observe the real worker without an extra query on its critical path. A claim
// returns the delivery ID. Match that ID to the fenced status update, then
// match the update to the acknowledgement by driver request ID.
func (m *monitor) commands() *event.CommandMonitor {
	return &event.CommandMonitor{
		Started: func(ctx context.Context, e *event.CommandStartedEvent) {
			if count, ok := ctx.Value(metricsCommandKey{}).(*atomic.Int64); ok {
				count.Add(1)
			}
			if e.CommandName != "findAndModify" && e.CommandName != "update" {
				return
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if !time.Now().Before(m.end) {
				return
			}
			if e.CommandName == "findAndModify" {
				m.delivery.Started++
				return
			}
			update, ok := e.Command.Lookup("updates", "0").DocumentOK()
			if !ok {
				return
			}
			status, _ := update.Lookup("u", "$set", "status").StringValueOK()
			if status != "delivered" {
				return
			}
			id, _ := update.Lookup("q", "_id").ObjectIDOK()
			if c, ok := m.byID[id]; ok {
				m.writes[e.RequestID] = c
				delete(m.byID, id)
			}
		},
		Succeeded: m.succeeded,
		Failed: func(_ context.Context, e *event.CommandFailedEvent) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if time.Now().Before(m.end) {
				m.pool.CommandFailures++
				if mongo.IsTimeout(e.Failure) {
					m.pool.CommandTimeouts++
				}
			}
			delete(m.writes, e.RequestID)
		},
	}
}

func (m *monitor) succeeded(_ context.Context, e *event.CommandSucceededEvent) {
	if e.CommandName != "findAndModify" && e.CommandName != "update" {
		return
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.end.IsZero() || now.Before(m.start) {
		return
	}
	var bucket *interval
	if now.Before(m.end) && len(m.timeline) > 0 {
		bucket = &m.timeline[now.Sub(m.start)/bin]
	}
	if e.CommandName == "findAndModify" {
		if !now.Before(m.end) {
			return
		}
		m.claims = append(m.claims, e.Duration)
		if bucket != nil {
			bucket.claims = append(bucket.claims, e.Duration)
		}
		id, ok := e.Reply.Lookup("value", "_id").ObjectIDOK()
		if !ok {
			m.delivery.EmptyClaims++
			return
		}
		created, _ := e.Reply.Lookup("value", "created_at").TimeOK()
		m.byID[id] = claim{now.Add(-e.Duration), created}
		return
	}
	if bucket != nil && e.Reply.Lookup("upserted", "0", "_id").Type != 0 {
		bucket.Enqueued++
	}
	c, ok := m.writes[e.RequestID]
	delete(m.writes, e.RequestID)
	n, _ := e.Reply.Lookup("n").AsInt64OK()
	if !ok || n != 1 {
		return
	}
	if !now.Before(m.end) {
		m.delivery.Late++
		return
	}
	m.delivery.Success++
	if bucket != nil {
		bucket.Delivered++
	}
	m.service = append(m.service, now.Sub(c.start))
	m.queue = append(m.queue, now.Sub(c.created))
}

func (m *monitor) summarize(r *report) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.integrate(m.end)
	m.pool.AvgUtilPct = 100 * float64(m.area) / float64(m.end.Sub(m.start)) / float64(r.Config.MaxPool)
	m.pool.Checkouts = len(m.checkout)
	m.pool.CheckoutMS = quantiles(m.checkout)
	r.Pool = m.pool
	outstanding := r.Config.Backlog
	for i := range m.timeline {
		b := &m.timeline[i]
		outstanding += b.Enqueued - b.Delivered
		b.Outstanding = outstanding
		b.ClaimMS = quantiles(b.claims)
		b.claims = nil
	}
	r.Timeline = m.timeline
	if r.Config.Mode != "ingestion-only" {
		m.delivery.Target = r.Config.Rate * r.Config.Seconds
		m.delivery.ClaimCommandMS = quantiles(m.claims)
		m.delivery.FromEnqueueMS = quantiles(m.queue)
		m.delivery.finish(r.Config.Seconds, m.service)
		r.Delivery = &m.delivery
	}
}

type resources struct {
	CPUPercent    float64
	EndMiB        float64
	SampleSeconds float64
}

type usage struct {
	at       time.Time
	cpu, mem int64
}

func sample(id string) *usage {
	// Linux cgroup v2, one snapshot on either side of the window.
	out, err := docker("exec", id, "sh", "-c", "awk '/^usage_usec / {print $2}' /sys/fs/cgroup/cpu.stat && cat /sys/fs/cgroup/memory.current")
	s := usage{at: time.Now()}
	if _, scan := fmt.Sscan(out, &s.cpu, &s.mem); err != nil || scan != nil {
		log.Print("container CPU and memory unavailable")
		return nil
	}
	return &s
}

func usageDelta(a, b *usage) *resources {
	if a == nil || b == nil {
		return nil
	}
	seconds := b.at.Sub(a.at).Seconds()
	return &resources{100 * float64(b.cpu-a.cpu) / 1e6 / seconds, float64(b.mem) / (1 << 20), seconds}
}

// These server-wide counters are interpretable only on our private mongod.
type counters struct {
	DocumentsExamined int64
	KeysExamined      int64
	WriteConflicts    int64
}

func snapshot(ctx context.Context, db *mongo.Database) *counters {
	raw, err := db.Client().Database("admin").RunCommand(ctx, bson.D{{Key: "serverStatus", Value: 1}}).Raw()
	if err != nil {
		return nil
	}
	docs, a := raw.Lookup("metrics", "queryExecutor", "scannedObjects").AsInt64OK()
	keys, b := raw.Lookup("metrics", "queryExecutor", "scanned").AsInt64OK()
	conflicts, c := raw.Lookup("metrics", "operation", "writeConflicts").AsInt64OK()
	if !a || !b || !c {
		return nil
	}
	return &counters{docs, keys, conflicts}
}

func delta(a, b *counters) *counters {
	if a == nil || b == nil {
		return nil
	}
	return &counters{b.DocumentsExamined - a.DocumentsExamined, b.KeysExamined - a.KeysExamined, b.WriteConflicts - a.WriteConflicts}
}
