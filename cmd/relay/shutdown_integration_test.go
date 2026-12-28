package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/delivery"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestShutdownWaitsForActiveDelivery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sending SIGTERM to a child process requires a Unix-like system")
	}
	uri := strings.TrimSpace(os.Getenv("MONGODB_TEST_URI"))
	if uri == "" {
		t.Skip("set MONGODB_TEST_URI to run the shutdown integration test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()

	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("relay_shutdown_test_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := db.Drop(ctx); err != nil {
			t.Error(err)
		}
		if err := client.Disconnect(ctx); err != nil {
			t.Error(err)
		}
	})

	// Do not answer the delivery before sending SIGTERM. Reading the body first
	// lets the HTTP server observe request cancellation when the child stops.
	started := make(chan struct{})
	var once sync.Once
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		once.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer func() {
		cancel()
		receiver.Close()
	}()

	// Seed the isolated database directly so the worker can deliver to the
	// test receiver on loopback without changing endpoint validation.
	const tenantID = "shutdown-test-tenant"
	_, err = db.Collection("endpoints").InsertOne(ctx, bson.M{
		"_id": bson.NewObjectID(), "tenant_id": tenantID, "name": "shutdown-test",
		"url": receiver.URL, "enabled": true, "max_attempts": 3,
	})
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	port := fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	const apiKey = "shutdown-test-tenant-key-0123456789"
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestRelayShutdownChild$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(),
		"RELAY_SHUTDOWN_TEST_CHILD=1",
		"APP_ENV=test", "PORT="+port,
		"MONGODB_URI="+uri, "MONGODB_DATABASE="+db.Name(),
		"RELAY_API_KEY="+apiKey, "RELAY_LEGACY_TENANT_ID="+tenantID,
		"RELAY_METRICS_API_KEY=shutdown-test-metrics-key-0123456789",
		"RELAY_WEBHOOK_URL=", "RELAY_WEBHOOK_SIGNING_SECRET=",
		"RELAY_WEBHOOK_URL_ALLOW_PRIVATE=true",
		"RELAY_WORKER_CONCURRENCY=1", "RELAY_WORKER_POLL_SECONDS=1",
		"RELAY_MAX_DELIVERY_ATTEMPTS=8",
	)
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			if t.Failed() {
				t.Log(logs.String())
			}
		}
	}()

	baseURL := "http://" + addr
	httpClient := &http.Client{Timeout: time.Second}
	waitForShutdownTestServer(t, ctx, httpClient, baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/events",
		strings.NewReader(`{"source":"shutdown-test","event_type":"test.ran","data":{"run":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "shutdown-test-event")
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create event: got HTTP %d: %s", resp.StatusCode, body)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("webhook never started")
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Relay did not exit cleanly: %v\n%s", err, &logs)
	}
	output := logs.String()
	shutdown := strings.Index(output, `"msg":"shutdown complete"`)
	for _, msg := range []string{`"msg":"delivery worker stopped"`, `"msg":"reconciler stopping"`} {
		i := strings.Index(output, msg)
		if i < 0 || shutdown < 0 || i > shutdown {
			t.Errorf("%s must precede shutdown complete:\n%s", msg, output)
		}
	}

	n, err := db.Collection("delivery_attempts").CountDocuments(ctx, bson.M{"tenant_id": tenantID})
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("persisted attempts = %d, want 1", n)
	}

	var state delivery.Delivery
	if err := db.Collection("deliveries").FindOne(ctx, bson.M{"tenant_id": tenantID}).Decode(&state); err != nil {
		t.Fatal(err)
	}
	switch state.Status {
	case delivery.StatusPending, delivery.StatusDelivered:
	case delivery.StatusProcessing:
		if state.LeaseUntil == nil || state.LeaseUntil.IsZero() || state.LeaseToken == "" {
			t.Errorf("processing delivery has no recoverable lease: %+v", state)
		}
	default:
		t.Errorf("unexpected delivery state after shutdown: %+v", state)
	}
}

func waitForShutdownTestServer(t *testing.T, ctx context.Context, client *http.Client, baseURL string) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("Relay child process never became healthy")
		}
	}
}

func TestRelayShutdownChild(t *testing.T) {
	if os.Getenv("RELAY_SHUTDOWN_TEST_CHILD") != "1" {
		t.Skip("subprocess entry point")
	}
	main()
}
