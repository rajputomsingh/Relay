package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rajputomsingh/relay/internal/security"
	relay "github.com/rajputomsingh/relay/sdk-go"
	"github.com/spf13/cobra"
)

func newListenCmd() *cobra.Command {
	var (
		forwardTo      string
		interval       time.Duration
		forwardTimeout time.Duration
		secret         string
		filterSource   string
		filterType     string
	)
	cmd := &cobra.Command{
		Use:   "listen",
		Short: "Forward Relay events to a local URL (like stripe listen)",
		Long: `Immediately forward the current page of recent events, then follow new arrivals.
Events are forwarded newest first. A failed request blocks later forwards
until a retry succeeds. If a response is lost, the receiver may
see the same event again. Use X-Relay-Event-ID to recognize retries.
Progress lasts for this session only.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if forwardTo == "" {
				return fmt.Errorf("--forward-to is required (e.g. http://localhost:3000/webhook)")
			}
			if interval <= 0 || interval > 24*time.Hour {
				return fmt.Errorf("--interval must be greater than zero and at most 24h")
			}
			if forwardTimeout <= 0 {
				return fmt.Errorf("--forward-timeout must be greater than zero")
			}
			key, err := resolveAPIKey(apiKey)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			sender := listenForwarder{
				client: &http.Client{
					Timeout: forwardTimeout,
					CheckRedirect: func(*http.Request, []*http.Request) error {
						// A GET after a redirect does not acknowledge the POST.
						return http.ErrUseLastResponse
					},
				},
				target: forwardTo,
				secret: secret,
				out:    out,
			}
			poller := listenPoller{
				client:  relay.NewClient(key, relay.WithBaseURL(apiURL)),
				filter:  newListenFilter(filterSource, filterType),
				forward: sender.forward,
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			if _, err := fmt.Fprintf(out, "Forwarding to: %s\nPolling every %s\n\n", forwardTo, interval); err != nil {
				return err
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()

			for {
				if err := poller.pollOnce(ctx); err != nil && ctx.Err() == nil {
					cmd.PrintErrf("poll: %v\n", err)
				}
				select {
				case <-ctx.Done():
					_, err := fmt.Fprintln(out, "\nStopped.")
					return err
				case <-ticker.C:
				}
			}
		},
	}
	cmd.Flags().StringVar(&forwardTo, "forward-to", "", "Local URL to forward events to (required)")
	cmd.Flags().DurationVar(&interval, "interval", 2*time.Second, "Poll interval (positive, at most 24h)")
	cmd.Flags().DurationVar(&forwardTimeout, "forward-timeout", 10*time.Second, "Timeout per forwarded request (positive)")
	cmd.Flags().StringVar(&secret, "secret", "", "Secret for signing forwarded requests")
	cmd.Flags().StringVar(&filterSource, "filter-source", "", "Comma-separated source values to forward (empty = all)")
	cmd.Flags().StringVar(&filterType, "filter-type", "", "Comma-separated event types to forward (empty = all)")
	return cmd
}

type listenFilter struct {
	sources map[string]bool
	types   map[string]bool
}

func newListenFilter(sources, types string) listenFilter {
	parse := func(value string) map[string]bool {
		values := make(map[string]bool)
		for _, item := range strings.Split(value, ",") {
			if item = strings.TrimSpace(item); item != "" {
				values[item] = true
			}
		}
		return values
	}
	return listenFilter{sources: parse(sources), types: parse(types)}
}

func (f listenFilter) matches(ev relay.EventInspection) bool {
	return (len(f.sources) == 0 || f.sources[ev.Source]) &&
		(len(f.types) == 0 || f.types[ev.EventType])
}

// ListEvents is newest first. The first poll forwards just the current
// page. Later polls walk back to the first ID of the last completed poll.
// Keep at most one page (50 events by default), two IDs and one cursor,
// regardless of how many events arrived since that poll.
type listenPoller struct {
	client  *relay.Client
	filter  listenFilter
	forward func(context.Context, relay.EventInspection) error

	started    bool // the first poll may have returned no events
	checkpoint string
	head       string // newest ID in the poll in progress
	cursor     string
	pending    []relay.EventInspection
}

func (p *listenPoller) pollOnce(ctx context.Context) error {
	for {
		// A failed POST leaves the rest of its page here. Retry it before
		// fetching again, even if new arrivals have pushed it off page one.
		if len(p.pending) == 0 {
			if err := p.loadPage(ctx); err != nil {
				return err
			}
		}
		for len(p.pending) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			ev := p.pending[0]
			if p.filter.matches(ev) {
				if err := p.forward(ctx, ev); err != nil {
					return fmt.Errorf("forward %s: %w", ev.ID, err)
				}
			}
			p.pending = p.pending[1:]
		}
		p.pending = nil
		if p.cursor == "" {
			p.started = true
			p.checkpoint = p.head
			return nil
		}
	}
}

func (p *listenPoller) loadPage(ctx context.Context) error {
	page, err := p.client.ListEvents(ctx, relay.ListEventsParams{Cursor: p.cursor})
	if err != nil {
		return err
	}
	more := p.started && page.HasMore
	for i, ev := range page.Events {
		if p.checkpoint != "" && ev.ID == p.checkpoint {
			page.Events = page.Events[:i]
			more = false
			break
		}
	}
	if more && (page.NextCursor == "" || page.NextCursor == p.cursor) {
		return fmt.Errorf("list events: missing or repeated next cursor")
	}
	if p.cursor == "" && len(page.Events) > 0 {
		p.head = page.Events[0].ID
	}
	p.pending = page.Events
	p.cursor = ""
	if more {
		p.cursor = page.NextCursor
	}
	return nil
}

type listenForwarder struct {
	client *http.Client
	target string
	secret string
	out    io.Writer
}

func (f listenForwarder) forward(ctx context.Context, ev relay.EventInspection) error {
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Relay-Event-ID", ev.ID)
	ts := security.TimestampNow()
	req.Header.Set(security.TimestampHeader, strconv.FormatInt(ts, 10))
	if f.secret != "" {
		signer, err := security.NewSigner(f.secret)
		if err != nil {
			return fmt.Errorf("sign forwarded event: %w", err)
		}
		req.Header.Set(security.SignatureHeader, signer.SignBody(ts, body))
	}

	start := time.Now()
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		// Best-effort cleanup; the body has already been drained or failed.
		_ = resp.Body.Close()
	}()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return fmt.Errorf("read forward response: %w", err)
	}
	// A status line failing to print must not retry an acknowledged POST.
	_, _ = fmt.Fprintf(f.out, "[%s] %s  %s/%s  → %d (%s)\n",
		time.Now().Format("15:04:05"),
		ev.ID,
		ev.Source, ev.EventType,
		resp.StatusCode,
		time.Since(start).Round(time.Millisecond),
	)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("forward returned %d", resp.StatusCode)
	}
	return nil
}
