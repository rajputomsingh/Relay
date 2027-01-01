package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	relay "github.com/rajputomsingh/relay/sdk-go"
)

func testForwarder(target, secret string) listenForwarder {
	return listenForwarder{client: http.DefaultClient, target: target, secret: secret, out: io.Discard}
}

func TestForwardPostsWithSignature(t *testing.T) {
	var (
		posts   int32
		gotEID  atomic.Value
		gotTS   atomic.Value
		gotSig  atomic.Value
		gotBody atomic.Value
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&posts, 1)
		buf := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
		gotBody.Store(string(buf))
		gotEID.Store(r.Header.Get("X-Relay-Event-ID"))
		gotTS.Store(r.Header.Get("X-Relay-Timestamp"))
		gotSig.Store(r.Header.Get("X-Relay-Signature"))
		w.WriteHeader(200)
	}))
	defer srv.Close()

	ev := relay.EventInspection{ID: "evt_test123", Source: "test", EventType: "test.ping"}
	secret := "test-signing-secret-not-real-1234567890"
	if err := testForwarder(srv.URL, secret).forward(context.Background(), ev); err != nil {
		t.Fatalf("forward: %v", err)
	}
	if atomic.LoadInt32(&posts) != 1 {
		t.Fatalf("posts = %d; want 1", posts)
	}
	if gotEID.Load().(string) != ev.ID {
		t.Errorf("X-Relay-Event-ID = %q; want %q", gotEID.Load(), ev.ID)
	}
	if gotTS.Load().(string) == "" {
		t.Error("X-Relay-Timestamp missing")
	}
	if gotSig.Load().(string) == "" {
		t.Error("X-Relay-Signature missing")
	}
	body := gotBody.Load().(string)
	if len(body) == 0 || body[0] != '{' {
		t.Errorf("body not JSON: %q", body)
	}
}

// Forwarded requests must pass the same check receivers use for webhooks
// sent by the Relay server.
func TestForwardSignatureVerifiesWithSDKHelper(t *testing.T) {
	type request struct {
		timestamp, signature string
		body                 []byte
	}
	received := make(chan request, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		received <- request{
			timestamp: r.Header.Get("X-Relay-Timestamp"),
			signature: r.Header.Get("X-Relay-Signature"),
			body:      body,
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ev := relay.EventInspection{ID: "evt_test123", Source: "test", EventType: "test.ping"}
	secret := "test-signing-secret-not-real-1234567890"
	if err := testForwarder(srv.URL, secret).forward(context.Background(), ev); err != nil {
		t.Fatalf("forward: %v", err)
	}

	got := <-received
	if err := relay.VerifyWebhookSignature(
		secret, got.timestamp, got.signature, got.body, 5*time.Minute,
	); err != nil {
		t.Fatalf("VerifyWebhookSignature rejected forwarded request (signature %q): %v", got.signature, err)
	}
}

func TestForwardReportsNon2xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()

	ev := relay.EventInspection{ID: "evt_x", Source: "s", EventType: "t"}
	if err := testForwarder(srv.URL, "").forward(context.Background(), ev); err == nil {
		t.Fatal("expected error on 500, got nil")
	}
}

func TestListenFilter(t *testing.T) {
	ev := relay.EventInspection{Source: "my-app", EventType: "user.created"}
	tests := []struct {
		name, sources, types string
		want                 bool
	}{
		{"empty accepts all", "", "", true},
		{"source matches", "my-app", "", true},
		{"source rejects", "other-app", "", false},
		{"type matches", "", "user.created", true},
		{"type rejects", "", "user.deleted", false},
		{"multiple values", "other-app,my-app", "user.updated,user.created", true},
		{"both must match source", "other-app", "user.created", false},
		{"both must match type", "my-app", "user.deleted", false},
		{"whitespace and duplicate values", " my-app, my-app, ", " user.created, ", true},
		{"blank entries accept all", " , , ", " , ", true},
		{"case sensitive", "My-app", "user.created", false},
		{"no substring matching", "my", "user", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := newListenFilter(tt.sources, tt.types).matches(ev); got != tt.want {
				t.Errorf("matches() = %v; want %v", got, tt.want)
			}
		})
	}
	if !(listenFilter{}).matches(relay.EventInspection{}) {
		t.Error("zero-value filter should accept events with empty fields")
	}
	if newListenFilter("my-app", "user.created").matches(relay.EventInspection{}) {
		t.Error("nonempty filter should reject empty fields")
	}
}

func TestPollOnceFiltersForwardingAndOutput(t *testing.T) {
	events := []relay.EventInspection{
		{ID: "evt_wrong_source", Source: "excluded-app", EventType: "user.created"},
		{ID: "evt_created", Source: "my-app", EventType: "user.created"},
		{ID: "evt_updated", Source: "other-app", EventType: "user.updated"},
		{ID: "evt_wrong_type", Source: "my-app", EventType: "user.deleted"},
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/events" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(relay.ListEventsResponse{Events: events}); err != nil {
			t.Errorf("encode events: %v", err)
		}
	}))
	defer api.Close()
	received := make(chan string, 16)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.Header.Get("X-Relay-Event-ID")
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()

	var output bytes.Buffer
	sender := testForwarder(receiver.URL, "")
	sender.out = &output
	client := relay.NewClient("test-key", relay.WithBaseURL(api.URL))
	poller := listenPoller{
		client:  client,
		filter:  newListenFilter("my-app,other-app", "user.created,user.updated"),
		forward: sender.forward,
	}
	for range 2 {
		if err := poller.pollOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if poller.checkpoint != "evt_wrong_source" {
		t.Errorf("filtered head did not advance the checkpoint: %q", poller.checkpoint)
	}
	var got []string
	for len(received) > 0 {
		got = append(got, <-received)
	}
	if want := []string{"evt_created", "evt_updated"}; !reflect.DeepEqual(got, want) {
		t.Errorf("forwarded = %v; want %v (once each)", got, want)
	}
	for _, id := range []string{"evt_created", "evt_updated"} {
		if strings.Count(output.String(), id) != 1 {
			t.Errorf("expected one output line for %s: %s", id, output.String())
		}
	}
	for _, id := range []string{"evt_wrong_source", "evt_wrong_type"} {
		if strings.Contains(output.String(), id) {
			t.Errorf("filtered event was printed: %s", output.String())
		}
	}
	// Omitting filters preserves the existing forwarding behavior.
	unfiltered := listenPoller{client: client, forward: sender.forward}
	if err := unfiltered.pollOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(received) != len(events) {
		t.Errorf("unfiltered forwarded %d events; want %d", len(received), len(events))
	}
}

func TestListenFilterFlags(t *testing.T) {
	cmd := newListenCmd()
	if err := cmd.ParseFlags([]string{"--filter-source", "my-app,other-app", "--filter-type", "user.created,user.updated"}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"filter-source": "my-app,other-app", "filter-type": "user.created,user.updated"} {
		flag := cmd.Flags().Lookup(name)
		if flag == nil || flag.Value.String() != want || flag.DefValue != "" {
			t.Errorf("unexpected %s flag: %v", name, flag)
		}
	}
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Help(); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--filter-source", "--filter-type"} {
		if !strings.Contains(out.String(), flag) {
			t.Errorf("help missing %s: %s", flag, out.String())
		}
	}
}

func TestListenRetriesAcrossPages(t *testing.T) {
	// The first poll must not replay history. During the second poll a POST
	// fails, then fetching its next page fails. New arrivals wait for both.
	pages := []struct {
		cursor, next string
		ids          string
	}{
		{"", "history", "a old"},
		{"", "c+1=", "f e d"},
		{"c+1=", "", ""},
		{"c+1=", "older", "c b a"},
		{"", "more", "g f e"},
		{"", "more", "g f e"},
	}
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		cursor := r.URL.Query().Get("cursor")
		if i >= len(pages) || cursor != pages[i].cursor {
			t.Errorf("unexpected list request %d, cursor %q", i, cursor)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		page := pages[i]
		if page.ids == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		resp := relay.ListEventsResponse{HasMore: true, NextCursor: page.next}
		for _, id := range strings.Fields(page.ids) {
			resp.Events = append(resp.Events, relay.EventInspection{ID: id})
		}
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			t.Error(err)
		}
	}))
	defer api.Close()

	var posts atomic.Int32
	expected := strings.Fields("a old f e e d c b g")
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(posts.Add(1)) - 1
		if got := r.Header.Get("X-Relay-Event-ID"); i >= len(expected) || got != expected[i] {
			t.Errorf("unexpected POST %d for %q", i, got)
		}
		if i == 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer receiver.Close()

	poller := listenPoller{
		client:  relay.NewClient("test-key", relay.WithBaseURL(api.URL)),
		forward: testForwarder(receiver.URL, "").forward,
	}
	for i, step := range []struct {
		wantErr    bool
		checkpoint string
		posts      int32
	}{
		{false, "a", 2}, {true, "a", 4}, {true, "a", 6},
		{false, "f", 8}, {false, "g", 9}, {false, "g", 9},
	} {
		err := poller.pollOnce(t.Context())
		if (err != nil) != step.wantErr || poller.checkpoint != step.checkpoint || posts.Load() != step.posts {
			t.Fatalf("poll %d: err=%v checkpoint=%q posts=%d; want %+v", i, err, poller.checkpoint, posts.Load(), step)
		}
	}
	if got := int(calls.Load()); got != len(pages) {
		t.Fatalf("got %d list requests, want %d", got, len(pages))
	}
}

func TestListenBurstAfterEmptyPoll(t *testing.T) {
	const burst, pageSize = 5003, 50
	var empty atomic.Bool
	empty.Store(true)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var page relay.ListEventsResponse
		if !empty.Swap(false) {
			n := burst
			if cursor := r.URL.Query().Get("cursor"); cursor != "" {
				var err error
				n, err = strconv.Atoi(cursor)
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			for n > 0 && len(page.Events) < pageSize {
				page.Events = append(page.Events, relay.EventInspection{ID: strconv.Itoa(n)})
				n--
			}
			if n > 0 {
				page.HasMore, page.NextCursor = true, strconv.Itoa(n)
			}
		}
		if err := json.NewEncoder(w).Encode(page); err != nil {
			t.Error(err)
		}
	}))
	defer api.Close()

	poller := listenPoller{client: relay.NewClient("test-key", relay.WithBaseURL(api.URL))}
	want := burst
	poller.forward = func(_ context.Context, ev relay.EventInspection) error {
		if ev.ID != strconv.Itoa(want) {
			t.Fatalf("got event %q, want %d", ev.ID, want)
		}
		if len(poller.pending) > pageSize {
			t.Fatalf("retained %d pending events", len(poller.pending))
		}
		want--
		return nil
	}
	for range 3 { // empty, burst, unchanged
		if err := poller.pollOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		if poller.pending != nil || poller.cursor != "" {
			t.Fatal("completed poll retained a page or cursor")
		}
	}
	if want != 0 {
		t.Fatalf("missing %d events", want)
	}
}

func TestListenInvalidDurations(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // a regression must not leave the test polling
	setEventsAPI(t, "http://localhost", "test-key")
	for _, arg := range []string{"--interval=0", "--interval=-1s", "--interval=25h", "--forward-timeout=0", "--forward-timeout=-1s"} {
		t.Run(arg, func(t *testing.T) {
			cmd := newListenCmd()
			cmd.SetArgs([]string{"--forward-to", "http://localhost", arg})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			flag, _, _ := strings.Cut(arg, "=")
			if err := cmd.ExecuteContext(ctx); err == nil || !strings.Contains(err.Error(), flag) {
				t.Fatalf("expected error naming %s, got %v", flag, err)
			}
		})
	}
}

func TestListenTimeoutRetryAndShutdown(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewEncoder(w).Encode(relay.ListEventsResponse{Events: []relay.EventInspection{{ID: "evt"}}}); err != nil {
			t.Error(err)
		}
	}))
	defer api.Close()
	setEventsAPI(t, api.URL, "test-key")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	secret := strings.Repeat("fixture", 5)
	var attempts atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if err := relay.VerifyWebhookSignature(secret, r.Header.Get("X-Relay-Timestamp"), r.Header.Get("X-Relay-Signature"), body, 5*time.Minute); err != nil {
			t.Error(err)
		}
		switch attempts.Add(1) {
		case 1:
			// The timeout must still apply after the response headers arrive.
			w.(http.Flusher).Flush()
		case 2:
			// A redirect to a successful GET must not count as delivery.
			http.Redirect(w, r, api.URL, http.StatusFound)
			return
		default:
			cancel()
		}
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer receiver.Close()

	cmd := newListenCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--forward-to", receiver.URL, "--secret", secret, "--interval", "5ms", "--forward-timeout", "100ms"})
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stdout.String()+stderr.String(), secret) {
		t.Fatal("signing secret printed")
	}
	if ctx.Err() != context.Canceled || attempts.Load() != 3 || !strings.Contains(stdout.String(), "Stopped.") {
		t.Fatalf("expected shutdown on retry, got %d attempts and %v", attempts.Load(), ctx.Err())
	}
	if strings.Count(stderr.String(), "poll:") != 2 || !strings.Contains(stderr.String(), "302") {
		t.Errorf("expected just a timeout and a redirect error, got %q", stderr.String())
	}
}
