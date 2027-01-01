// Command mongo-contention measures the Relay handler and worker sharing a
// MongoDB pool. It owns its database server and accepts no external URI.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type config struct {
	Mode                                               string
	Scrapes                                            int `json:",omitempty"`
	RefreshSeconds                                     int `json:",omitempty"`
	Rate, Seconds, Ingesters, Workers, Backlog, Repeat int
	MinPool, MaxPool                                   uint64
}

func (c config) validate() error {
	switch c.Mode {
	case "all", "ingestion-only", "delivery-only", "mixed":
	default:
		return errors.New("unknown mode")
	}
	if c.Rate < 1 || c.Rate > 100000 || c.Seconds < 1 || c.Seconds > 3600 || c.Rate*c.Seconds > 1000000 ||
		c.Backlog < -1 || c.Backlog > 1000000 || c.Repeat < 1 || c.Repeat > 100 {
		return errors.New("invalid load (1..100000/s, 1..3600 seconds, up to 1M operations or seed rows, 1..100 repeats)")
	}
	if c.Scrapes < 0 || c.Scrapes > 1000 || c.Scrapes*c.Seconds > 1000000 {
		return errors.New("invalid scrapes (0..1000/s, up to 1M requests)")
	}
	if c.Scrapes > 0 && (c.RefreshSeconds < 1 || c.RefreshSeconds > 300) {
		return errors.New("invalid metrics refresh interval (1..300 seconds)")
	}
	if c.Ingesters < 1 || c.Ingesters > 256 || c.Workers < 1 || c.Workers > 32 || c.MaxPool < 1 || c.MaxPool > 512 || c.MinPool > c.MaxPool {
		return errors.New("invalid concurrency (1..256 ingesters, 1..32 workers, 1..512 max pool, min <= max)")
	}
	return nil
}

func main() {
	var c config
	flag.StringVar(&c.Mode, "mode", "all", "all, ingestion-only, delivery-only or mixed")
	flag.IntVar(&c.Rate, "rate", 100, "scheduled events/s and nominal delivery polls/s per active path")
	flag.IntVar(&c.Scrapes, "scrapes", 0, "additional GET /metrics requests/s (0 disables scraping)")
	flag.IntVar(&c.RefreshSeconds, "refresh-seconds", 15, "metrics refresh interval in seconds when scraping")
	flag.IntVar(&c.Seconds, "seconds", 5, "measurement duration in seconds")
	flag.IntVar(&c.Ingesters, "ingesters", 16, "maximum concurrent event handlers")
	flag.IntVar(&c.Workers, "workers", 4, "delivery worker concurrency")
	flag.IntVar(&c.Backlog, "backlog", -1, "initial pending rows in each mode (-1 = rate * seconds)")
	flag.IntVar(&c.Repeat, "repeat", 1, "number of repetitions")
	flag.Uint64Var(&c.MinPool, "min-pool", 0, "driver minPoolSize")
	flag.Uint64Var(&c.MaxPool, "max-pool", 20, "driver maxPoolSize")
	flag.Parse()
	if flag.NArg() != 0 {
		log.Fatal("unexpected arguments")
	}
	if err := c.validate(); err != nil {
		log.Fatal(err)
	}
	if c.Scrapes == 0 {
		c.RefreshSeconds = 0
	}
	if c.Backlog < 0 {
		c.Backlog = c.Rate * c.Seconds
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, c); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func docker(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func localURI(binding string) (string, error) {
	p, ok := strings.CutPrefix(binding, "127.0.0.1:")
	port, err := strconv.ParseUint(p, 10, 16)
	if !ok || err != nil || port == 0 {
		return "", fmt.Errorf("unexpected Docker binding %q", binding)
	}
	return fmt.Sprintf("mongodb://127.0.0.1:%d/?directConnection=true", port), nil
}

func run(ctx context.Context, c config) (err error) {
	host, err := docker("context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(host, "unix:///") || (os.Getenv("DOCKER_HOST") != "" && os.Getenv("DOCKER_HOST") != host) {
		return errors.New("a local Docker Unix socket is required")
	}
	name := "relay-contention-" + bson.NewObjectID().Hex()
	id, err := docker("run", "--pull=never", "--rm", "-d", "--name", name, "-p", "127.0.0.1::27017", "mongo:7.0")
	if err != nil {
		return fmt.Errorf("start %s (pull mongo:7.0 first): %w", name, err)
	}
	log.Printf("started %s", name)
	defer func() {
		if _, e := docker("rm", "-fv", id); e != nil {
			err = errors.Join(err, fmt.Errorf("remove %s: %w", name, e))
		}
	}()
	binding, err := docker("port", id, "27017/tcp")
	if err != nil {
		return err
	}
	uri, err := localURI(binding)
	if err != nil {
		return err
	}
	modes := []string{c.Mode}
	if c.Mode == "all" {
		modes = []string{"ingestion-only", "delivery-only", "mixed"}
	}
	for i := 1; i <= c.Repeat; i++ {
		for _, mode := range modes {
			if err := ctx.Err(); err != nil {
				return err
			}
			cfg := c
			cfg.Mode = mode
			result, err := trial(ctx, uri, id, cfg)
			if err != nil {
				return fmt.Errorf("%s trial %d: %w", mode, i, err)
			}
			result.Trial = i
			if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
				return err
			}
		}
	}
	return nil
}

type report struct {
	Config              config
	Trial               int
	Go, Platform, Mongo string
	Start               time.Time
	Ingest, Delivery    *metrics
	Scrape              *scrapeMetrics `json:",omitempty"`
	Pool                poolStats
	Queue               map[string]int64
	Resources           *resources
	Server              *counters
	Timeline            []interval `json:",omitempty"`
}

func trial(ctx context.Context, uri, id string, c config) (report, error) {
	r := report{Config: c, Go: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH}
	var m monitor
	client, err := mongo.Connect(options.Client().ApplyURI(uri).
		SetMinPoolSize(c.MinPool).SetMaxPoolSize(c.MaxPool).
		SetPoolMonitor(m.poolMonitor()).SetMonitor(m.commands()).SetServerSelectionTimeout(15 * time.Second))
	if err != nil {
		return r, err
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	db := client.Database("relay_contention_" + bson.NewObjectID().Hex())
	var info struct{ Version string }
	if err := db.RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&info); err != nil {
		return r, err
	}
	r.Mongo = info.Version
	if err := measure(ctx, db, id, &m, &r); err != nil {
		return r, err
	}
	return r, db.Drop(ctx)
}
