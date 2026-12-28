package security

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
)

type stubResolver struct {
	fn func(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func (s stubResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return s.fn(ctx, network, host)
}

func TestValidateAddr(t *testing.T) {
	tests := []struct {
		name    string
		addr    string
		wantErr bool
	}{
		{name: "public IPv4", addr: "93.184.216.34", wantErr: false},
		{name: "public IPv4 Cloudflare", addr: "1.1.1.1", wantErr: false},
		{name: "public IPv6", addr: "2606:4700:4700::1111", wantErr: false},
		{name: "loopback IPv4", addr: "127.0.0.1", wantErr: true},
		{name: "loopback IPv4 high", addr: "127.255.0.1", wantErr: true},
		{name: "loopback IPv6", addr: "::1", wantErr: true},
		{name: "IPv4-mapped IPv6 loopback", addr: "::ffff:127.0.0.1", wantErr: true},
		{name: "IPv4-mapped IPv6 metadata", addr: "::ffff:169.254.169.254", wantErr: true},
		{name: "IPv4-mapped IPv6 private", addr: "::ffff:10.0.0.1", wantErr: true},
		{name: "RFC1918 10/8", addr: "10.0.0.1", wantErr: true},
		{name: "RFC1918 172.16/12", addr: "172.16.0.1", wantErr: true},
		{name: "RFC1918 192.168/16", addr: "192.168.1.1", wantErr: true},
		{name: "IPv6 ULA", addr: "fd00::1", wantErr: true},
		{name: "link-local IMDS", addr: "169.254.169.254", wantErr: true},
		{name: "link-local IPv6", addr: "fe80::1", wantErr: true},
		{name: "zoned IPv6 link-local", addr: "fe80::1%eth0", wantErr: true},
		{name: "unspecified IPv4", addr: "0.0.0.0", wantErr: true},
		{name: "this network 0.x", addr: "0.10.0.1", wantErr: true},
		{name: "unspecified IPv6", addr: "::", wantErr: true},
		{name: "CGNAT 100.64/10", addr: "100.64.0.1", wantErr: true},
		{name: "multicast IPv4", addr: "224.0.0.1", wantErr: true},
		{name: "broadcast", addr: "255.255.255.255", wantErr: true},
		{name: "multicast IPv6", addr: "ff02::1", wantErr: true},
		{name: "documentation TEST-NET-1", addr: "192.0.2.1", wantErr: true},
		{name: "NAT64 well-known", addr: "64:ff9b::10.0.0.1", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr, err := netip.ParseAddr(tt.addr)
			if err != nil {
				t.Fatalf("ParseAddr(%q): %v", tt.addr, err)
			}
			got := ValidateAddr(addr)
			if (got != nil) != tt.wantErr {
				t.Fatalf("ValidateAddr(%q) error = %v, wantErr %v", tt.addr, got, tt.wantErr)
			}
			if got != nil && !errors.Is(got, ErrBlockedDestination) {
				t.Fatalf("expected ErrBlockedDestination, got %v", got)
			}
		})
	}
}

func TestValidateDestinationURLDNSAndHostnames(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name         string
		rawURL       string
		allowPrivate bool
		resolver     Resolver
		wantErr      bool
	}{
		{
			name:    "localhost rejected without DNS",
			rawURL:  "https://localhost/hook",
			wantErr: true,
		},
		{
			name:    "uppercase localhost with trailing dot rejected",
			rawURL:  "https://LOCALHOST./hook",
			wantErr: true,
		},
		{
			name:    "metadata.google.internal rejected",
			rawURL:  "http://metadata.google.internal/computeMetadata/v1/",
			wantErr: true,
		},
		{
			name:    "corp .internal rejected",
			rawURL:  "https://service.corp.internal/hook",
			wantErr: true,
		},
		{
			name:    "mDNS .local rejected",
			rawURL:  "https://printer.local/hook",
			wantErr: true,
		},
		{
			name:   "hostname resolving to private IP rejected",
			rawURL: "https://internal.corp.example.com/hook",
			resolver: stubResolver{
				fn: func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("10.20.30.40")}, nil
				},
			},
			wantErr: true,
		},
		{
			name:   "hostname resolving to IMDS IP rejected",
			rawURL: "https://rebind.example.com/hook",
			resolver: stubResolver{
				fn: func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
				},
			},
			wantErr: true,
		},
		{
			name:   "mixed public and private DNS records rejected",
			rawURL: "https://dual.example.com/hook",
			resolver: stubResolver{
				fn: func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{
						netip.MustParseAddr("93.184.216.34"),
						netip.MustParseAddr("127.0.0.1"),
					}, nil
				},
			},
			wantErr: true,
		},
		{
			name:   "hostname resolving to public IP accepted",
			rawURL: "https://webhook.example.com/hook",
			resolver: stubResolver{
				fn: func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
				},
			},
			wantErr: false,
		},
		{
			name:   "offline DNS error defers to dial-time guard",
			rawURL: "https://offline.example.com/hook",
			resolver: stubResolver{
				fn: func(context.Context, string, string) ([]netip.Addr, error) {
					return nil, errors.New("dns unavailable")
				},
			},
			wantErr: false,
		},
		{
			name:         "allowPrivate bypasses SSRF checks",
			rawURL:       "http://127.0.0.1:8080/hook",
			allowPrivate: true,
			wantErr:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := http.NewRequest(http.MethodPost, tt.rawURL, nil)
			if err != nil {
				t.Fatalf("parse url %q: %v", tt.rawURL, err)
			}
			err = ValidateDestinationURL(ctx, u.URL, DestinationOptions{
				AllowPrivate: tt.allowPrivate,
				Resolver:     tt.resolver,
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateDestinationURL(%q) error = %v, wantErr %v", tt.rawURL, err, tt.wantErr)
			}
		})
	}
}

func TestNewTransportBlocksLoopbackAndDNSRebinding(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	t.Run("literal loopback blocked before TCP connect", func(t *testing.T) {
		client := &http.Client{Transport: NewTransport(DestinationOptions{})}
		_, err := client.Post(srv.URL, "application/json", nil)
		if !errors.Is(err, ErrBlockedDestination) {
			t.Fatalf("expected ErrBlockedDestination, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP requests to loopback server, got %d", hits.Load())
		}
	})

	t.Run("DNS rebinding between validation and dial blocked before TCP connect", func(t *testing.T) {
		var lookups atomic.Int32
		rebindResolver := stubResolver{
			fn: func(context.Context, string, string) ([]netip.Addr, error) {
				if lookups.Add(1) == 1 {
					return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
				}
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			},
		}

		// Initial validation passes with the public IP.
		portURL := "http://rebind.example.com:" + srv.URL[len("http://127.0.0.1:"):]
		req, err := http.NewRequest(http.MethodPost, portURL, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if err := ValidateDestinationURL(context.Background(), req.URL, DestinationOptions{
			Resolver: rebindResolver,
		}); err != nil {
			t.Fatalf("expected initial validation to pass, got %v", err)
		}

		// Dialer resolves again at connect time, sees 127.0.0.1, and blocks before connect(2).
		client := &http.Client{
			Transport: NewTransport(DestinationOptions{Resolver: rebindResolver}),
		}
		if _, err := client.Do(req); !errors.Is(err, ErrBlockedDestination) {
			t.Fatalf("expected ErrBlockedDestination on rebound dial, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP requests on rebound dial, got %d", hits.Load())
		}
	})

	t.Run("mixed DNS response containing private IP rejected before connect", func(t *testing.T) {
		mixedResolver := stubResolver{
			fn: func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{
					netip.MustParseAddr("93.184.216.34"),
					netip.MustParseAddr("169.254.169.254"),
				}, nil
			},
		}
		client := &http.Client{
			Transport: NewTransport(DestinationOptions{Resolver: mixedResolver}),
		}
		if _, err := client.Post("http://mixed.example.com/hook", "application/json", nil); !errors.Is(err, ErrBlockedDestination) {
			t.Fatalf("expected ErrBlockedDestination, got %v", err)
		}
	})

	t.Run("AllowPrivate permits loopback delivery", func(t *testing.T) {
		client := &http.Client{
			Transport: NewTransport(DestinationOptions{AllowPrivate: true}),
		}
		resp, err := client.Post(srv.URL, "application/json", nil)
		if err != nil {
			t.Fatalf("expected request to succeed with AllowPrivate=true, got %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", resp.StatusCode)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 hit, got %d", hits.Load())
		}
	})
}
