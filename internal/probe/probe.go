package probe

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// SignalEdgeFail is emitted once when an in-flight probe transitions from healthy to failing.
	SignalEdgeFail = "PROBE_EDGE_FAIL"
	// SignalSustainedFail is emitted once per failing streak when consecutive in-flight failures reach threshold.
	SignalSustainedFail = "PROBE_SUSTAINED_FAIL"

	defaultSustainedCount = 3
	defaultProbeTimeout   = 6 * time.Second
)

// Outcome captures the result of recording one probe check against Tracker.
type Outcome struct {
	Reachable        bool
	TransitionSignal string // "" | "PROBE_EDGE_FAIL" | "PROBE_SUSTAINED_FAIL"
	ConsecutiveFails int
	LastSuccessAt    time.Time
	ErrorSummary     string
}

// Tracker tracks upstream probe reachability and emits gated edge/sustained failure signals
// only while at least one conversation is in flight.
type Tracker struct {
	mu               sync.Mutex
	sustainedCount   int
	consecutiveFails int
	inFlightFails    int
	edgeEmitted      bool
	sustainedEmitted bool
	lastSuccessAt    time.Time
	nowFn            func() time.Time
}

// NewTracker constructs a Tracker whose sustained failure threshold defaults to 3 if <= 0.
func NewTracker(sustainedCount int) *Tracker {
	if sustainedCount <= 0 {
		sustainedCount = defaultSustainedCount
	}
	return &Tracker{
		sustainedCount: sustainedCount,
		nowFn:          time.Now,
	}
}

// Record updates the probe state machine for one probe observation.
func (t *Tracker) Record(reachable bool, inFlight bool) Outcome {
	return t.RecordWithSummary(reachable, inFlight, "")
}

// RecordWithSummary updates the probe state machine and attaches an optional error summary.
func (t *Tracker) RecordWithSummary(reachable bool, inFlight bool, errorSummary string) Outcome {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.sustainedCount <= 0 {
		t.sustainedCount = defaultSustainedCount
	}
	if t.nowFn == nil {
		t.nowFn = time.Now
	}

	if reachable {
		t.lastSuccessAt = t.nowFn().UTC()
		t.consecutiveFails = 0
		t.inFlightFails = 0
		t.edgeEmitted = false
		t.sustainedEmitted = false
		return Outcome{
			Reachable:        true,
			TransitionSignal: "",
			ConsecutiveFails: 0,
			LastSuccessAt:    t.lastSuccessAt,
		}
	}

	t.consecutiveFails++
	signal := ""
	if inFlight {
		t.inFlightFails++
		switch {
		case !t.sustainedEmitted && t.inFlightFails >= t.sustainedCount:
			signal = SignalSustainedFail
			t.edgeEmitted = true
			t.sustainedEmitted = true
		case !t.edgeEmitted && t.inFlightFails == 1:
			signal = SignalEdgeFail
			t.edgeEmitted = true
		}
	}

	return Outcome{
		Reachable:        false,
		TransitionSignal: signal,
		ConsecutiveFails: t.consecutiveFails,
		LastSuccessAt:    t.lastSuccessAt,
		ErrorSummary:     errorSummary,
	}
}

// CheckEndpoints concurrently probes endpoints via HEAD requests using proxyURL (or direct if nil).
// Any valid HTTP response (including 2xx/3xx/4xx/5xx) counts as reachable and returns (true, "").
func CheckEndpoints(ctx context.Context, endpoints []string, proxyURL *url.URL, timeout time.Duration) (bool, string) {
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	tr := newDirectTransport(timeout)
	if proxyURL != nil {
		tr.Proxy = http.ProxyURL(proxyURL)
	}
	defer tr.CloseIdleConnections()
	return CheckEndpointsWithTransport(ctx, endpoints, tr, timeout)
}

// CheckEndpointsWithTransport concurrently probes endpoints via HEAD requests using the caller's transport.
// Passing a custom RoundTripper allows offline testing with httptest.NewTLSServer.
func CheckEndpointsWithTransport(ctx context.Context, endpoints []string, transport http.RoundTripper, timeout time.Duration) (bool, string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}

	targets := make([]string, 0, len(endpoints))
	for _, ep := range endpoints {
		trimmed := strings.TrimSpace(ep)
		if trimmed != "" {
			targets = append(targets, trimmed)
		}
	}
	if len(targets) == 0 {
		return false, "no valid probe endpoints configured"
	}

	if transport == nil {
		tr := newDirectTransport(timeout)
		defer tr.CloseIdleConnections()
		transport = tr
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		// Do not chase cross-host redirects; receiving 3xx confirms TLS + HTTP reachability.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	type attempt struct {
		idx int
		err error
	}
	results := make(chan attempt, len(targets))

	for i, target := range targets {
		go func(idx int, rawURL string) {
			req, err := http.NewRequestWithContext(probeCtx, http.MethodHead, rawURL, nil)
			if err != nil {
				results <- attempt{idx: idx, err: err}
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				results <- attempt{idx: idx, err: err}
				return
			}
			_ = resp.Body.Close()
			results <- attempt{idx: idx}
		}(i, target)
	}

	errs := make([]string, len(targets))
	for completed := 0; completed < len(targets); completed++ {
		res := <-results
		if res.err == nil {
			cancel()
			return true, ""
		}
		errs[res.idx] = fmt.Sprintf("%s: %v", targets[res.idx], res.err)
	}

	return false, strings.Join(errs, "; ")
}

func newDirectTransport(timeout time.Duration) *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
	}
}
