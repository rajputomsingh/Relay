package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func setEventsAPI(t *testing.T, url, key string) {
	t.Helper()
	oldURL, oldKey := apiURL, apiKey
	apiURL, apiKey = url, key
	t.Cleanup(func() { apiURL, apiKey = oldURL, oldKey })
}

func TestReadJSONArgInline(t *testing.T) {
	input := `{"order_id":"ord_123","amount":42}`
	got, err := readJSONArg(input)
	if err != nil {
		t.Fatalf("readJSONArg inline returned unexpected error: %v", err)
	}
	if string(got) != input {
		t.Errorf("readJSONArg = %q; want %q", string(got), input)
	}
}

func TestReadJSONArgFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "payload.json")
	want := `{"customer":"cust_1","active":true}`
	if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
		t.Fatalf("write temp payload: %v", err)
	}

	got, err := readJSONArg("@" + path)
	if err != nil {
		t.Fatalf("readJSONArg file returned unexpected error: %v", err)
	}
	if string(got) != want {
		t.Errorf("readJSONArg(@file) = %q; want %q", string(got), want)
	}
}

func TestReadJSONArgMissingAndUnreadableFile(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist.json")
		_, err := readJSONArg("@" + missing)
		if err == nil {
			t.Fatal("expected error for missing file, got nil")
		}
		if !strings.Contains(err.Error(), "read "+missing) {
			t.Errorf("error = %q; want prefix referencing %q", err.Error(), missing)
		}
	})

	t.Run("unreadable directory path", func(t *testing.T) {
		dir := t.TempDir()
		_, err := readJSONArg("@" + dir)
		if err == nil {
			t.Fatal("expected error when reading a directory path, got nil")
		}
		if !strings.Contains(err.Error(), "read "+dir) {
			t.Errorf("error = %q; want error referencing %q", err.Error(), dir)
		}
	})
}

func TestEventsSendRequiredFlags(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"missing both", []string{"send"}},
		{"missing type", []string{"send", "--source", "billing"}},
		{"missing source", []string{"send", "--type", "invoice.paid"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newEventsCmd()
			cmd.SetArgs(tc.args)
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true

			err := cmd.Execute()
			if err == nil {
				t.Fatalf("args %v: expected error, got nil", tc.args)
			}
			if !strings.Contains(err.Error(), "--source and --type are required") {
				t.Errorf("error = %q; want --source and --type are required", err.Error())
			}
		})
	}
}

func TestEventsSendMalformedJSON(t *testing.T) {
	badFile := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badFile, []byte(`{"broken":`), 0o600); err != nil {
		t.Fatalf("write bad json file: %v", err)
	}

	cases := []struct {
		name    string
		dataArg string
		wantErr string
	}{
		{"malformed inline JSON", `{not-json}`, "invalid --data JSON"},
		{"non-object JSON", `[1, 2, 3]`, "invalid --data JSON"},
		{"malformed file JSON", "@" + badFile, "invalid --data JSON"},
		{"missing data file", "@" + filepath.Join(t.TempDir(), "missing.json"), "read "},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hitServer := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hitServer = true
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer srv.Close()
			setEventsAPI(t, srv.URL, "test-key")

			cmd := newEventsCmd()
			cmd.SetArgs([]string{
				"send",
				"--source", "billing",
				"--type", "invoice.paid",
				"--data", tc.dataArg,
			})
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true

			err := cmd.Execute()
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q; want substring %q", err.Error(), tc.wantErr)
			}
			if hitServer {
				t.Error("expected validation to fail before making an HTTP request")
			}
		})
	}
}

func TestEventsSendValidPayloadAndIdempotencyKey(t *testing.T) {
	dir := t.TempDir()
	filePayloadPath := filepath.Join(dir, "event.json")
	if err := os.WriteFile(filePayloadPath, []byte(`{"invoice_id":"inv_9","paid":true}`), 0o600); err != nil {
		t.Fatalf("write payload file: %v", err)
	}

	cases := []struct {
		name        string
		dataArg     string
		uniqueID    string
		respStatus  string
		wantData    map[string]any
		wantKey     string
		wantKeyPref string
	}{
		{
			name:       "inline JSON with explicit idempotency key",
			dataArg:    `{"order_id":"ord_42","amount":19.5}`,
			uniqueID:   "idem-key-123",
			respStatus: "accepted",
			wantData:   map[string]any{"order_id": "ord_42", "amount": 19.5},
			wantKey:    "idem-key-123",
		},
		{
			name:       "file JSON with explicit idempotency key and already_accepted status",
			dataArg:    "@" + filePayloadPath,
			uniqueID:   "idem-file-456",
			respStatus: "already_accepted",
			wantData:   map[string]any{"invoice_id": "inv_9", "paid": true},
			wantKey:    "idem-file-456",
		},
		{
			name:        "omitted data and auto-generated idempotency key",
			dataArg:     "",
			uniqueID:    "",
			respStatus:  "accepted",
			wantData:    map[string]any{},
			wantKeyPref: "cli-",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				gotMethod string
				gotPath   string
				gotAuth   string
				gotIdem   string
				gotBody   struct {
					Source    string         `json:"source"`
					EventType string         `json:"event_type"`
					Data      map[string]any `json:"data"`
				}
			)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod = r.Method
				gotPath = r.URL.Path
				gotAuth = r.Header.Get("Authorization")
				gotIdem = r.Header.Get("Idempotency-Key")
				if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
					t.Errorf("decode request body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status":          tc.respStatus,
					"event_id":        "evt_001",
					"idempotency_key": gotIdem,
				})
			}))
			defer srv.Close()
			setEventsAPI(t, srv.URL, "secret-api-key")

			args := []string{
				"send",
				"--source", "billing",
				"--type", "invoice.paid",
			}
			if tc.dataArg != "" {
				args = append(args, "--data", tc.dataArg)
			}
			if tc.uniqueID != "" {
				args = append(args, "--unique-id", tc.uniqueID)
			}

			cmd := newEventsCmd()
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("events send returned unexpected error: %v", err)
			}

			if gotMethod != http.MethodPost {
				t.Errorf("method = %q; want %q", gotMethod, http.MethodPost)
			}
			if gotPath != "/v1/events" {
				t.Errorf("path = %q; want /v1/events", gotPath)
			}
			if gotAuth != "Bearer secret-api-key" {
				t.Errorf("Authorization = %q; want Bearer secret-api-key", gotAuth)
			}
			if tc.wantKey != "" && gotIdem != tc.wantKey {
				t.Errorf("Idempotency-Key = %q; want %q", gotIdem, tc.wantKey)
			}
			if tc.wantKeyPref != "" && !strings.HasPrefix(gotIdem, tc.wantKeyPref) {
				t.Errorf("Idempotency-Key = %q; want prefix %q", gotIdem, tc.wantKeyPref)
			}
			if gotBody.Source != "billing" {
				t.Errorf("body.source = %q; want billing", gotBody.Source)
			}
			if gotBody.EventType != "invoice.paid" {
				t.Errorf("body.event_type = %q; want invoice.paid", gotBody.EventType)
			}
			if !reflect.DeepEqual(gotBody.Data, tc.wantData) {
				t.Errorf("body.data = %#v; want %#v", gotBody.Data, tc.wantData)
			}
		})
	}
}
