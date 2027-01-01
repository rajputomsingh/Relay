package main

import (
	"bytes"
	"context"
	"errors"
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
	"sync/atomic"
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

// waitForChildExit waits for cmd.Wait() to return, up to timeout. If the
// process does not exit in time it is killed and the failure includes the
// captured logs. This avoids exec.CommandContext, whose context cancellation
// would kill the child and mask a graceful-shutdown hang as a generic
// "signal: killed" error.
func waitForChildExit(t *testing.T, cmd *exec.Cmd, logs *bytes.Buffer, timeout time.Duration, context string) error {
	t.Helper()
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case err := <-waitDone:
		return err
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("%s did not exit within %v; likely hung during shutdown:\n%s",
			context, timeout, logs)
		return nil // unreachable
	}
}

// TestSIGTERMStopsAcceptingNewRequests verifies that after SIGTERM the HTTP
// server stops accepting new connections promptly (within 500ms), not only
// after the process exits. This closes the acceptance criterion
// "Verify the HTTP server stops accepting new requests and exits within
// the documented shutdown bound."
func TestSIGTERMStopsAcceptingNewRequests(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sending SIGTERM to a child process requires a Unix-like system")
	}
	uri := strings.TrimSpace(os.Getenv("MONGODB_TEST_URI"))
	if uri == "" {
		t.Skip("set MONGODB_TEST_URI to run the shutdown integration test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("relay_sigterm_accept_test_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ccancel()
		_ = db.Drop(cctx)
		_ = client.Disconnect(cctx)
	})

	// Receiver holds the in-flight delivery so the worker is active when
	// SIGTERM arrives.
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

	const tenantID = "sigterm-accept-tenant"
	_, err = db.Collection("endpoints").InsertOne(ctx, bson.M{
		"_id": bson.NewObjectID(), "tenant_id": tenantID, "name": "sigterm-accept",
		"url": receiver.URL, "enabled": true, "max_attempts": 3,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Port allocation has a small race: between ln.Close() and the child
	// binding, another process could take the port. This is the same
	// pattern as TestShutdownWaitsForActiveDelivery. If it flakes, the
	// child fails to start and the test reports it; retry manually.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	port := fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	const apiKey = "sigterm-accept-tenant-key-0123456789"
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Use exec.Command (not CommandContext) so the test controls the
	// child lifetime explicitly. exec.CommandContext would kill the child
	// on ctx expiry, turning a graceful-shutdown hang into a generic
	// "signal: killed" error.
	cmd := exec.Command(executable, "-test.run=^TestRelayShutdownChild$")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(),
		"RELAY_SHUTDOWN_TEST_CHILD=1",
		"APP_ENV=test", "PORT="+port,
		"MONGODB_URI="+uri, "MONGODB_DATABASE="+db.Name(),
		"RELAY_API_KEY="+apiKey, "RELAY_LEGACY_TENANT_ID="+tenantID,
		"RELAY_METRICS_API_KEY=sigterm-accept-metrics-key-0123456789",
		"RELAY_WEBHOOK_URL=", "RELAY_WEBHOOK_SIGNING_SECRET=",
		"RELAY_WEBHOOK_URL_ALLOW_PRIVATE=true",
		"RELAY_WORKER_CONCURRENCY=1", "RELAY_WORKER_POLL_SECONDS=1",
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

	// Seed an in-flight delivery.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/events",
		strings.NewReader(`{"source":"sigterm-accept","event_type":"test.ran","data":{"run":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "sigterm-accept-event")
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create event: HTTP %d: %s", resp.StatusCode, body)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("webhook never started")
	}

	// Send SIGTERM and record the time.
	sigtermAt := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}

	// The server should stop accepting new connections promptly after
	// SIGTERM. http.Server.Shutdown closes the listener immediately,
	// before waiting for in-flight requests. Poll /healthz and expect
	// a connection error within 500ms.
	pollClient := &http.Client{Timeout: 200 * time.Millisecond}
	var stoppedAt time.Time
	pollDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(pollDeadline) {
		pollReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := pollClient.Do(pollReq); err == nil {
			_ = resp.Body.Close()
			// Still accepting; keep polling.
		} else {
			stoppedAt = time.Now()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if stoppedAt.IsZero() {
		t.Fatal("HTTP server kept accepting connections for >3s after SIGTERM; Shutdown should stop accepting immediately")
	}
	if elapsed := stoppedAt.Sub(sigtermAt); elapsed > 500*time.Millisecond {
		t.Errorf("server took %v to stop accepting after SIGTERM; want <= 500ms", elapsed)
	}

	// Wait for the process to exit with an explicit bound. The documented
	// shutdown context is 15s; allow 20s for process exit overhead.
	if err := waitForChildExit(t, cmd, &logs, 20*time.Second, "Relay after SIGTERM"); err != nil {
		t.Fatalf("Relay did not exit cleanly: %v\n%s", err, &logs)
	}
	if elapsed := time.Since(sigtermAt); elapsed > 20*time.Second {
		t.Errorf("shutdown took %v; want <= 20s", elapsed)
	}

	// After the process exits, a new HTTP request must fail. The port
	// must be closed. This is a redundant check on top of the polling
	// above but confirms the final state.
	postCtx, postCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer postCancel()
	postReq, err := http.NewRequestWithContext(postCtx, http.MethodPost, baseURL+"/v1/events",
		strings.NewReader(`{"source":"post-sigterm","event_type":"test.ran","data":{"run":2}}`))
	if err != nil {
		t.Fatal(err)
	}
	postReq.Header.Set("Authorization", "Bearer "+apiKey)
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set("Idempotency-Key", "sigterm-accept-event-2")
	_, postErr := httpClient.Do(postReq)
	if postErr == nil {
		t.Error("HTTP server still accepting requests after SIGTERM and process exit")
	}
	if errors.Is(postErr, context.DeadlineExceeded) {
		t.Error("HTTP server accepted a connection after SIGTERM but did not respond; server may still be accepting")
	}
	var netErr net.Error
	if errors.As(postErr, &netErr) && netErr.Timeout() {
		t.Error("HTTP server accepted a connection after SIGTERM but did not respond; server may still be accepting")
	}
}

// TestSIGTERMRecoveryBySecondProcess verifies the complete recovery lifecycle:
//
//  1. Child 1 starts a delivery.
//  2. SIGTERM interrupts the in-flight request.
//  3. The delivery remains recoverable, with its attempt history recorded.
//  4. Child 2 reclaims the delivery after lease expiry.
//  5. The receiver confirms a second (new) request from child 2.
//  6. The delivery reaches delivered, and attempts increased.
//
// This closes the acceptance criteria:
//
//	"Verify an in-flight delivery either completes or remains safely
//	 recoverable after its lease expires; no delivery is silently lost."
//	"Verify a subsequent Relay process can recover unfinished work."
func TestSIGTERMRecoveryBySecondProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sending SIGTERM to a child process requires a Unix-like system")
	}
	uri := strings.TrimSpace(os.Getenv("MONGODB_TEST_URI"))
	if uri == "" {
		t.Skip("set MONGODB_TEST_URI to run the shutdown integration test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("relay_sigterm_recovery_test_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer ccancel()
		_ = db.Drop(cctx)
		_ = client.Disconnect(cctx)
	})

	// Phase 1: receiver holds the request so the delivery is in-flight
	// when SIGTERM arrives. After SIGTERM the request is abandoned.
	started := make(chan struct{})
	var once sync.Once
	receiverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		once.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer func() {
		cancel()
		receiverA.Close()
	}()

	const tenantID = "sigterm-recovery-tenant"
	_, err = db.Collection("endpoints").InsertOne(ctx, bson.M{
		"_id": bson.NewObjectID(), "tenant_id": tenantID, "name": "sigterm-recovery",
		"url": receiverA.URL, "enabled": true, "max_attempts": 3,
	})
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port1 := fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	const apiKey = "sigterm-recovery-tenant-key-0123456789"
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// Child 1: deliver, get interrupted by SIGTERM.
	child1 := exec.Command(executable, "-test.run=^TestRelayShutdownChild$")
	child1.Dir = t.TempDir()
	child1.Env = append(os.Environ(),
		"RELAY_SHUTDOWN_TEST_CHILD=1",
		"APP_ENV=test", "PORT="+port1,
		"MONGODB_URI="+uri, "MONGODB_DATABASE="+db.Name(),
		"RELAY_API_KEY="+apiKey, "RELAY_LEGACY_TENANT_ID="+tenantID,
		"RELAY_METRICS_API_KEY=sigterm-recovery-metrics-key-0123456789",
		"RELAY_WEBHOOK_URL=", "RELAY_WEBHOOK_SIGNING_SECRET=",
		"RELAY_WEBHOOK_URL_ALLOW_PRIVATE=true",
		"RELAY_WORKER_CONCURRENCY=1", "RELAY_WORKER_POLL_SECONDS=1",
	)
	var logs1 bytes.Buffer
	child1.Stdout, child1.Stderr = &logs1, &logs1
	if err := child1.Start(); err != nil {
		t.Fatal(err)
	}
	cleanupChild := func(cmd *exec.Cmd, logs *bytes.Buffer) {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			if t.Failed() {
				t.Log(logs.String())
			}
		}
	}
	defer cleanupChild(child1, &logs1)

	baseURL1 := "http://127.0.0.1:" + port1
	httpClient := &http.Client{Timeout: time.Second}
	waitForShutdownTestServer(t, ctx, httpClient, baseURL1)

	// Seed the event and wait for the in-flight delivery.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL1+"/v1/events",
		strings.NewReader(`{"source":"sigterm-recovery","event_type":"test.ran","data":{"run":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "sigterm-recovery-event")
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("create event: HTTP %d: %s", resp.StatusCode, body)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("webhook never started")
	}

	// SIGTERM child 1. It exits with the delivery in processing (or
	// pending if the attempt write raced).
	if err := child1.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := waitForChildExit(t, child1, &logs1, 30*time.Second, "child 1 after SIGTERM"); err != nil {
		t.Fatalf("child 1 did not exit cleanly: %v\n%s", err, &logs1)
	}

	// Verify the interrupted attempt was recorded. The worker's attempt
	// write uses context.Background(), so it runs even after the parent
	// context is canceled. delivery_attempts must have exactly one row
	// for this tenant; the delivery-level Attempts counter reflects whether
	// the delivery state update raced with shutdown.
	attemptRows, err := db.Collection("delivery_attempts").CountDocuments(
		ctx, bson.M{"tenant_id": tenantID},
	)
	if err != nil {
		t.Fatal(err)
	}
	if attemptRows != 1 {
		t.Errorf("delivery_attempts rows = %d; want 1 (the interrupted attempt must be recorded)", attemptRows)
	}

	// Verify the delivery is recoverable: processing with a lease, or
	// pending with attempts=1. Either way it must not be failed.
	var state delivery.Delivery
	if err := db.Collection("deliveries").FindOne(ctx, bson.M{"tenant_id": tenantID}).Decode(&state); err != nil {
		t.Fatal(err)
	}
	switch state.Status {
	case delivery.StatusProcessing:
		if state.LeaseUntil == nil || state.LeaseUntil.IsZero() || state.LeaseToken == "" {
			t.Fatalf("processing delivery has no recoverable lease: %+v", state)
		}
		if state.Attempts != 0 {
			t.Errorf("processing delivery attempts = %d; want 0 (attempt recorded but delivery state not updated)", state.Attempts)
		}
	case delivery.StatusPending:
		// Acceptable: the attempt row was written and the delivery state
		// was updated to pending before shutdown.
		if state.Attempts != 1 {
			t.Errorf("pending delivery attempts = %d; want 1 (attempt recorded and counted)", state.Attempts)
		}
	default:
		t.Fatalf("delivery status after SIGTERM = %q; want processing or pending", state.Status)
	}

	// Force the lease to expire immediately so child 2 can reclaim it
	// without waiting for the full lease duration (30s).
	expired := time.Now().UTC().Add(-time.Minute)
	if _, err := db.Collection("deliveries").UpdateOne(ctx,
		bson.M{"tenant_id": tenantID},
		bson.M{"$set": bson.M{"lease_until": expired}},
	); err != nil {
		t.Fatal(err)
	}

	// Phase 2: point the endpoint at a receiver that responds 204 and
	// counts hits. The hit count proves child 2 performed a new delivery
	// attempt rather than the delivery being considered complete from
	// stale state.
	var receiverBHits atomic.Int64
	receiverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		receiverBHits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiverB.Close()
	if _, err := db.Collection("endpoints").UpdateOne(ctx,
		bson.M{"tenant_id": tenantID},
		bson.M{"$set": bson.M{"url": receiverB.URL}},
	); err != nil {
		t.Fatal(err)
	}

	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port2 := fmt.Sprint(ln2.Addr().(*net.TCPAddr).Port)
	if err := ln2.Close(); err != nil {
		t.Fatal(err)
	}

	child2 := exec.Command(executable, "-test.run=^TestRelayShutdownChild$")
	child2.Dir = t.TempDir()
	child2.Env = append(os.Environ(),
		"RELAY_SHUTDOWN_TEST_CHILD=1",
		"APP_ENV=test", "PORT="+port2,
		"MONGODB_URI="+uri, "MONGODB_DATABASE="+db.Name(),
		"RELAY_API_KEY="+apiKey, "RELAY_LEGACY_TENANT_ID="+tenantID,
		"RELAY_METRICS_API_KEY=sigterm-recovery-metrics-key-0123456789",
		"RELAY_WEBHOOK_URL=", "RELAY_WEBHOOK_SIGNING_SECRET=",
		"RELAY_WEBHOOK_URL_ALLOW_PRIVATE=true",
		"RELAY_WORKER_CONCURRENCY=1", "RELAY_WORKER_POLL_SECONDS=1",
	)
	var logs2 bytes.Buffer
	child2.Stdout, child2.Stderr = &logs2, &logs2
	if err := child2.Start(); err != nil {
		t.Fatal(err)
	}
	defer cleanupChild(child2, &logs2)

	// Poll the delivery until it is delivered (child 2 recovers it).
	deadline := time.Now().Add(30 * time.Second)
	for {
		var d delivery.Delivery
		if err := db.Collection("deliveries").FindOne(ctx, bson.M{"tenant_id": tenantID}).Decode(&d); err != nil {
			t.Fatal(err)
		}
		if d.Status == delivery.StatusDelivered {
			if d.DeliveredAt == nil || d.DeliveredAt.IsZero() {
				t.Error("delivered_at not set after recovery")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("delivery not recovered within 30s; state = %+v\nchild2 logs:\n%s", d, &logs2)
		}
		time.Sleep(200 * time.Millisecond)
	}

	// recordSuccess sets StatusDelivered before processOne's
	// deferred attempt write. A clean shutdown waits for that write.
	if err := child2.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := waitForChildExit(t, child2, &logs2, 30*time.Second, "child 2 after SIGTERM"); err != nil {
		t.Fatalf("child 2 did not exit cleanly: %v\n%s", err, &logs2)
	}

	// After recovery, delivery_attempts must have 2 rows: one from the
	// interrupted child 1 attempt, one from child 2's successful attempt.
	// (The delivery-level Attempts counter tracks only attempts that went
	// through recordFailure; a successful recovery leaves it unchanged.
	// The delivery_attempts collection is the source of truth for attempt
	// history.)
	finalAttempts, err := db.Collection("delivery_attempts").CountDocuments(
		ctx, bson.M{"tenant_id": tenantID},
	)
	if err != nil {
		t.Fatal(err)
	}
	if finalAttempts != 2 {
		t.Errorf("delivery_attempts rows after recovery = %d; want 2 (one per attempt)", finalAttempts)
	}

	// receiverB must have been hit exactly once: child 2 performed a new
	// delivery attempt. If the delivery reached delivered without a hit,
	// the test's state assertions would pass for the wrong reason.
	if hits := receiverBHits.Load(); hits != 1 {
		t.Errorf("receiverB hits = %d; want 1 (child 2 must perform a new delivery attempt)", hits)
	}
}
