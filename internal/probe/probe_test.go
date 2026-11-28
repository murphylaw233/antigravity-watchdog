package probe

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProbeCheckEndpointsAndTracker(t *testing.T) {
	srv404 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("expected HEAD request, got %s", r.Method)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv404.Close()

	srv200 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("expected HEAD request, got %s", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv200.Close()

	// Both endpoints healthy (404 + 200 both count as reachable).
	ok, summary := CheckEndpointsWithTransport(
		context.Background(),
		[]string{srv404.URL, srv200.URL},
		srv404.Client().Transport,
		2*time.Second,
	)
	if !ok || summary != "" {
		t.Fatalf("expected reachable=true, summary=\"\", got (%v, %q)", ok, summary)
	}

	// Close srv200; srv404 alone returning 404 still yields reachable=true.
	srv200.Close()
	ok, summary = CheckEndpointsWithTransport(
		context.Background(),
		[]string{srv404.URL, srv200.URL},
		srv404.Client().Transport,
		2*time.Second,
	)
	if !ok || summary != "" {
		t.Fatalf("expected reachable=true with one 404 endpoint alive, got (%v, %q)", ok, summary)
	}

	// Slow failing sibling must not delay fast succeeding endpoint.
	slowSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer slowSrv.Close()

	start := time.Now()
	ok, summary = CheckEndpointsWithTransport(
		context.Background(),
		[]string{slowSrv.URL, srv404.URL},
		srv404.Client().Transport,
		2*time.Second,
	)
	elapsed := time.Since(start)
	if !ok || summary != "" {
		t.Fatalf("expected fast success despite slow sibling, got (%v, %q)", ok, summary)
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("expected early return when first endpoint succeeds, took %v", elapsed)
	}

	// Close remaining endpoint; both fail -> reachable=false with non-empty summary.
	srv404.Close()
	ok, summary = CheckEndpointsWithTransport(
		context.Background(),
		[]string{srv404.URL, srv200.URL},
		srv404.Client().Transport,
		time.Second,
	)
	if ok {
		t.Fatal("expected reachable=false when both endpoints are closed")
	}
	if strings.TrimSpace(summary) == "" {
		t.Fatal("expected non-empty error summary when all endpoints fail")
	}

	// Tracker state machine tests.
	tr := NewTracker(3)

	// Idle / cooldown (inFlight=false) must NEVER emit TransitionSignal.
	for i := 0; i < 4; i++ {
		out := tr.Record(ok, false)
		if out.Reachable {
			t.Fatalf("iteration %d: expected Reachable=false", i)
		}
		if out.TransitionSignal != "" {
			t.Fatalf("iteration %d: expected empty TransitionSignal when inFlight=false, got %q", i, out.TransitionSignal)
		}
	}

	// Active turn (inFlight=true):
	// Fail #1 -> PROBE_EDGE_FAIL
	out := tr.Record(false, true)
	if out.TransitionSignal != "PROBE_EDGE_FAIL" {
		t.Fatalf("expected PROBE_EDGE_FAIL on 1st in-flight failure, got %q", out.TransitionSignal)
	}
	// Fail #2 -> ""
	out = tr.Record(false, true)
	if out.TransitionSignal != "" {
		t.Fatalf("expected empty signal on 2nd in-flight failure, got %q", out.TransitionSignal)
	}
	// Fail #3 -> PROBE_SUSTAINED_FAIL
	out = tr.Record(false, true)
	if out.TransitionSignal != "PROBE_SUSTAINED_FAIL" {
		t.Fatalf("expected PROBE_SUSTAINED_FAIL on 3rd in-flight failure, got %q", out.TransitionSignal)
	}
	// Fail #4 -> "" (sustained signal fires once per failing streak)
	out = tr.Record(false, true)
	if out.TransitionSignal != "" {
		t.Fatalf("expected empty signal on 4th consecutive failure, got %q", out.TransitionSignal)
	}

	// Recovery resets streak and updates LastSuccessAt.
	out = tr.Record(true, true)
	if !out.Reachable || out.ConsecutiveFails != 0 || out.TransitionSignal != "" || out.LastSuccessAt.IsZero() {
		t.Fatalf("unexpected recovery outcome: %+v", out)
	}

	// Subsequent failure after recovery re-emits PROBE_EDGE_FAIL.
	out = tr.Record(false, true)
	if out.TransitionSignal != "PROBE_EDGE_FAIL" {
		t.Fatalf("expected PROBE_EDGE_FAIL after recovery then failure, got %q", out.TransitionSignal)
	}
}

func TestTrackerDefaultSustainedCount(t *testing.T) {
	tr := NewTracker(0)
	if out := tr.Record(false, true); out.TransitionSignal != "PROBE_EDGE_FAIL" {
		t.Fatalf("expected PROBE_EDGE_FAIL on fail #1, got %q", out.TransitionSignal)
	}
	if out := tr.Record(false, true); out.TransitionSignal != "" {
		t.Fatalf("expected empty signal on fail #2, got %q", out.TransitionSignal)
	}
	if out := tr.Record(false, true); out.TransitionSignal != "PROBE_SUSTAINED_FAIL" {
		t.Fatalf("expected PROBE_SUSTAINED_FAIL on default fail #3, got %q", out.TransitionSignal)
	}
}

func TestCheckEndpointsProxyWiringAndEmptyList(t *testing.T) {
	ok, summary := CheckEndpoints(context.Background(), nil, nil, time.Second)
	if ok || summary == "" {
		t.Fatalf("expected false + error summary for empty endpoints, got (%v, %q)", ok, summary)
	}

	var sawConnect atomic.Bool
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			sawConnect.Store(true)
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxySrv.Close()

	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}

	ok, summary = CheckEndpoints(
		context.Background(),
		[]string{"https://127.0.0.1:1"},
		proxyURL,
		time.Second,
	)
	if ok {
		t.Fatal("expected reachable=false when proxy rejects CONNECT")
	}
	if !sawConnect.Load() {
		t.Fatal("expected CheckEndpoints to route HTTPS probe via configured proxyURL")
	}
	if summary == "" {
		t.Fatal("expected non-empty summary")
	}
}

func TestParseWinINETProxyServer(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "empty", input: "", want: ""},
		{name: "whitespace", input: "   ", want: ""},
		{name: "host_port", input: "127.0.0.1:7890", want: "http://127.0.0.1:7890"},
		{name: "explicit_http_url", input: "http://127.0.0.1:7890", want: "http://127.0.0.1:7890"},
		{name: "semicolon_prefers_https", input: "http=127.0.0.1:8080;https=127.0.0.1:8443;ftp=127.0.0.1:21", want: "http://127.0.0.1:8443"},
		{name: "semicolon_fallback_http", input: "ftp=127.0.0.1:21;http=127.0.0.1:8080", want: "http://127.0.0.1:8080"},
		{name: "semicolon_spaces_case", input: " HTTPS = 127.0.0.1:7890 ; HTTP = 127.0.0.1:7891 ; ", want: "http://127.0.0.1:7890"},
		{name: "https_entry_explicit_scheme", input: "https=https://secure-proxy.local:8443", want: "https://secure-proxy.local:8443"},
		{name: "socks_entry", input: "socks=127.0.0.1:1080", want: "socks5://127.0.0.1:1080"},
		{name: "ipv6_host_port", input: "[::1]:7890", want: "http://[::1]:7890"},
		{name: "ftp_only_unsupported", input: "ftp=127.0.0.1:21", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseWinINETProxyServer(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got %v", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.input, err)
			}
			if tc.want == "" {
				if got != nil {
					t.Fatalf("expected nil URL, got %v", got)
				}
				return
			}
			if got == nil || got.String() != tc.want {
				t.Fatalf("ParseWinINETProxyServer(%q) = %v, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestReadUserProxyFromHKULogicAndMissingSID(t *testing.T) {
	if _, err := ReadUserProxyFromHKU(""); err == nil {
		t.Fatal("expected error for empty userSID")
	}
	if _, err := ReadUserProxyFromHKU("S-1-5-21-0-0-0-999999999"); err == nil {
		t.Fatal("expected error for nonexistent HKU SID")
	}

	// Verify HKU reader helper logic cleanly without mutating live Registry.
	u, err := interpretWinINETSettings(
		func(name string) (uint64, error) { return 0, nil },
		func(name string) (string, error) { return "127.0.0.1:7890", nil },
	)
	if err != nil || u != nil {
		t.Fatalf("ProxyEnable=0 should return (nil, nil), got (%v, %v)", u, err)
	}

	u, err = interpretWinINETSettings(
		func(name string) (uint64, error) { return 0, errors.New("not exist") },
		func(name string) (string, error) { return "127.0.0.1:7890", nil },
	)
	if err == nil || u != nil {
		t.Fatalf("unexpected non-ErrNotExist error should propagate, got (%v, %v)", u, err)
	}

	u, err = interpretWinINETSettings(
		func(name string) (uint64, error) { return 1, nil },
		func(name string) (string, error) { return "https=127.0.0.1:7890;http=127.0.0.1:7891", nil },
	)
	if err != nil || u == nil || u.String() != "http://127.0.0.1:7890" {
		t.Fatalf("expected http://127.0.0.1:7890, got (%v, %v)", u, err)
	}
}
