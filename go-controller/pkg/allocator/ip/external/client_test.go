// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package external

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	testCluster = "cluster-a"
	testNetwork = "blue"
)

// fastBackoff keeps the retry tests from spending real seconds asleep while
// still going through the same retry path as production.
var fastBackoff = wait.Backoff{Duration: time.Millisecond, Factor: 1.0, Steps: 4}

func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	client, err := NewClient(ClientConfig{
		URL:         baseURL,
		ClusterName: testCluster,
		Timeout:     5 * time.Second,
		Backoff:     &fastBackoff,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(client.Close)
	return client
}

func registerTestPool(t *testing.T, client *Client) {
	t.Helper()
	err := client.RegisterNetwork(context.Background(), testNetwork, RegisterRequest{
		Subnets:        []string{"10.50.0.0/16"},
		ExcludeIPs:     []string{"10.50.0.1"},
		ExcludeSubnets: []string{"10.50.0.0/28"},
	})
	if err != nil {
		t.Fatalf("RegisterNetwork: %v", err)
	}
}

func TestNewClientValidation(t *testing.T) {
	tests := []struct {
		name    string
		cfg     ClientConfig
		wantErr string
	}{
		{
			name:    "cluster name is required",
			cfg:     ClientConfig{URL: "https://ipam.example.net:9500"},
			wantErr: "cluster name is required",
		},
		{
			name:    "scheme must be http or https",
			cfg:     ClientConfig{URL: "ftp://ipam.example.net", ClusterName: testCluster},
			wantErr: "scheme must be http or https",
		},
		{
			name:    "host is required",
			cfg:     ClientConfig{URL: "https://", ClusterName: testCluster},
			wantErr: "missing host",
		},
		{
			name:    "caBundle must contain a certificate",
			cfg:     ClientConfig{URL: "https://ipam.example.net", ClusterName: testCluster, CABundle: []byte("not a pem")},
			wantErr: "no valid PEM certificate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewClient(tt.cfg)
			if err == nil {
				t.Fatalf("expected an error containing %q, got none", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected an error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

// TestClientPathsUseVersionPrefix pins the paths down, since they are part of
// the frozen contract and a silent change would break every plugin.
func TestClientPathsUseVersionPrefix(t *testing.T) {
	fake := newFakeServer(t)
	client := newTestClient(t, fake.URL)
	ctx := context.Background()

	registerTestPool(t, client)
	if _, _, err := client.Allocate(ctx, testNetwork, AllocateRequest{WorkloadID: "ns/pod/uid"}); err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if err := client.Release(ctx, testNetwork, "ns/pod/uid"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, err := client.Status(ctx); err != nil {
		t.Fatalf("Status: %v", err)
	}

	want := []string{
		"PUT /v1/networks/blue/clusters/cluster-a",
		"POST /v1/networks/blue/clusters/cluster-a/allocations",
		// A workload_id containing "/" must stay a single path
		// segment, so the server can read it back whole.
		"DELETE /v1/networks/blue/clusters/cluster-a/allocations/ns/pod/uid",
		"GET /v1/status",
	}
	got := fake.recordedRequests()
	if len(got) != len(want) {
		t.Fatalf("expected %d requests, got %v", len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("request %d: got %q, want %q", i, got[i], want[i])
		}
	}
}

func TestNetworkLabel(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		// CUDN network names carry the "cluster_udn_" internal prefix,
		// which the contract's RFC 1123 pattern rejects.
		{"cluster_udn_blue-db", "cluster-udn-blue-db"},
		{"blue", "blue"},
		{"Cluster_UDN_X", "cluster-udn-x"},
		{"_leading_", "leading"},
		{"a..b", "a--b"},
		{"Upper-Case", "upper-case"},
	}
	for _, tt := range tests {
		if got := networkLabel(tt.in); got != tt.want {
			t.Errorf("networkLabel(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestNetworkNamesAreSanitizedOnTheWire(t *testing.T) {
	fake := newFakeServer(t)
	client := newTestClient(t, fake.URL)
	ctx := context.Background()

	// The internal network name is not an RFC 1123 label; every wire path
	// must carry the sanitized label instead, or a conforming plugin
	// rejects the request with 400.
	const internal = "cluster_udn_blue-db"
	const label = "cluster-udn-blue-db"

	if err := client.RegisterNetwork(ctx, internal, RegisterRequest{Subnets: []string{"10.50.0.0/16"}}); err != nil {
		t.Fatalf("RegisterNetwork: %v", err)
	}
	if _, _, err := client.Allocate(ctx, internal, AllocateRequest{WorkloadID: "ns/pod/uid"}); err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if err := client.Release(ctx, internal, "ns/pod/uid"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	want := []string{
		"PUT /v1/networks/" + label + "/clusters/cluster-a",
		"POST /v1/networks/" + label + "/clusters/cluster-a/allocations",
		"DELETE /v1/networks/" + label + "/clusters/cluster-a/allocations/ns/pod/uid",
	}
	got := fake.recordedRequests()
	if len(got) != len(want) {
		t.Fatalf("expected %d requests, got %v", len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("request %d: got %q, want %q", i, got[i], want[i])
		}
	}
}

func TestRegisterIsIdempotentAndConflictsOnMismatch(t *testing.T) {
	fake := newFakeServer(t)
	client := newTestClient(t, fake.URL)
	ctx := context.Background()

	registerTestPool(t, client)
	// Re-registering the same pool must succeed; cluster-manager does this
	// on every restart.
	registerTestPool(t, client)

	err := client.RegisterNetwork(ctx, testNetwork, RegisterRequest{Subnets: []string{"10.60.0.0/16"}})
	if err == nil {
		t.Fatal("expected a conflict when re-registering with different subnets")
	}
	if !IsConflict(err) {
		t.Fatalf("expected a 409 conflict, got %v", err)
	}
	if IsRetriable(err) {
		t.Fatal("a register conflict is terminal and must not be retriable")
	}
}

func TestAllocateDistinguishesCreatedFromExisting(t *testing.T) {
	fake := newFakeServer(t)
	client := newTestClient(t, fake.URL)
	ctx := context.Background()
	registerTestPool(t, client)

	first, created, err := client.Allocate(ctx, testNetwork, AllocateRequest{WorkloadID: "ns/pod/uid"})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if !created {
		t.Fatal("the first allocation must report created (201)")
	}
	if len(first.IPs) != 1 {
		t.Fatalf("expected one IP, got %v", first.IPs)
	}

	// The excluded gateway and the excluded /28 must both be skipped.
	if first.IPs[0] != "10.50.0.16/16" {
		t.Fatalf("expected the first address after the excluded range, got %v", first.IPs)
	}

	second, created, err := client.Allocate(ctx, testNetwork, AllocateRequest{WorkloadID: "ns/pod/uid"})
	if err != nil {
		t.Fatalf("repeat Allocate: %v", err)
	}
	if created {
		t.Fatal("a repeat for the same workload must report not-created (200)")
	}
	if second.IPs[0] != first.IPs[0] {
		t.Fatalf("a repeat must return the same address, got %v then %v", first.IPs, second.IPs)
	}
	if count := fake.allocationCount(testNetwork, testCluster); count != 1 {
		t.Fatalf("a repeat must not create a second allocation, got %d", count)
	}
}

func TestAllocateRequestedIPConflictIsTerminal(t *testing.T) {
	fake := newFakeServer(t)
	client := newTestClient(t, fake.URL)
	ctx := context.Background()
	registerTestPool(t, client)

	if _, _, err := client.Allocate(ctx, testNetwork, AllocateRequest{
		WorkloadID:   "ns/first/uid1",
		RequestedIPs: []string{"10.50.0.20/16"},
	}); err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	_, _, err := client.Allocate(ctx, testNetwork, AllocateRequest{
		WorkloadID:   "ns/second/uid2",
		RequestedIPs: []string{"10.50.0.20/16"},
	})
	if !IsConflict(err) {
		t.Fatalf("expected a 409 when another workload holds the address, got %v", err)
	}
	if IsRetriable(err) {
		t.Fatal("an allocate conflict is terminal and must not be retriable")
	}

	// An excluded address is a conflict too, not a silent substitution.
	_, _, err = client.Allocate(ctx, testNetwork, AllocateRequest{
		WorkloadID:   "ns/third/uid3",
		RequestedIPs: []string{"10.50.0.1/16"},
	})
	if !IsConflict(err) {
		t.Fatalf("expected a 409 for an excluded address, got %v", err)
	}
}

func TestRetriesRetriableStatusesAndHonoursRetryAfter(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		retryAfter string
	}{
		{name: "503 with Retry-After", status: http.StatusServiceUnavailable, retryAfter: "1"},
		{name: "500", status: http.StatusInternalServerError},
		{name: "429", status: http.StatusTooManyRequests, retryAfter: "1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeServer(t)
			client := newTestClient(t, fake.URL)
			// Retry-After is seconds-granular, and honouring a 1s
			// header is the behaviour under test, so give the
			// backoff room rather than racing it.
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			registerTestPool(t, client)
			fake.failOnce("allocate", tt.status, tt.retryAfter)

			start := time.Now()
			allocation, created, err := client.Allocate(ctx, testNetwork, AllocateRequest{WorkloadID: "ns/pod/uid"})
			if err != nil {
				t.Fatalf("expected the retry to succeed, got %v", err)
			}
			if !created || len(allocation.IPs) == 0 {
				t.Fatalf("expected a fresh allocation, got created=%v ips=%v", created, allocation.IPs)
			}
			if tt.retryAfter == "1" && time.Since(start) < time.Second {
				t.Fatal("Retry-After: 1 must delay the retry by at least a second")
			}
		})
	}
}

func TestTerminalStatusesAreNotRetried(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{name: "400 bad request", status: http.StatusBadRequest},
		{name: "403 forbidden", status: http.StatusForbidden},
		{name: "404 not found", status: http.StatusNotFound},
		{name: "409 conflict", status: http.StatusConflict},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var attempts int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts++
				writeProblem(w, tt.status, "nope", "terminal", "")
			}))
			defer server.Close()

			client := newTestClient(t, server.URL)
			_, _, err := client.Allocate(context.Background(), testNetwork, AllocateRequest{WorkloadID: "ns/pod/uid"})
			if err == nil {
				t.Fatal("expected an error")
			}
			if IsRetriable(err) {
				t.Fatalf("status %d must be terminal, got a retriable error: %v", tt.status, err)
			}
			if attempts != 1 {
				t.Fatalf("expected exactly one attempt for a terminal status, got %d", attempts)
			}
		})
	}
}

// TestDeregisterConflictIsRetriable covers the one place where 409 means
// "keep trying" rather than "give up": the pool still holds this cluster's
// allocations.
func TestDeregisterConflictIsRetriable(t *testing.T) {
	fake := newFakeServer(t)
	client := newTestClient(t, fake.URL)
	ctx := context.Background()
	registerTestPool(t, client)

	if _, _, err := client.Allocate(ctx, testNetwork, AllocateRequest{WorkloadID: "ns/pod/uid"}); err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	err := client.DeregisterNetwork(ctx, testNetwork)
	if err == nil {
		t.Fatal("expected deregister to fail while an allocation exists")
	}
	if !IsConflict(err) {
		t.Fatalf("expected a 409, got %v", err)
	}
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("expected an *APIError, got %T", err)
	}
	if !apiErr.Retriable {
		t.Fatal("deregister's 409 means allocations have not drained yet and must be retriable")
	}

	// Once the allocation is gone, deregister succeeds, and a repeat is a
	// no-op rather than an error.
	if err := client.Release(ctx, testNetwork, "ns/pod/uid"); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := client.DeregisterNetwork(ctx, testNetwork); err != nil {
		t.Fatalf("Deregister: %v", err)
	}
	if err := client.DeregisterNetwork(ctx, testNetwork); err != nil {
		t.Fatalf("repeat Deregister must be a no-op, got %v", err)
	}
}

// TestMalformedProblemBodyDoesNotMaskTheStatus is the point of parsing
// problem+json defensively: whatever the body looks like, the status code is
// what the caller acts on.
func TestMalformedProblemBodyDoesNotMaskTheStatus(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		contentType string
	}{
		{name: "truncated json", body: `{"title": "oops`},
		{name: "not json at all", body: "<html>502 Bad Gateway</html>", contentType: "text/html"},
		{name: "empty body", body: ""},
		{name: "json null", body: "null"},
		{name: "empty object", body: "{}"},
		{name: "wrong field types", body: `{"status": "409", "title": {"nested": true}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				contentType := tt.contentType
				if contentType == "" {
					contentType = "application/problem+json"
				}
				w.Header().Set("Content-Type", contentType)
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			client := newTestClient(t, server.URL)
			_, _, err := client.Allocate(context.Background(), testNetwork, AllocateRequest{WorkloadID: "ns/pod/uid"})
			if err == nil {
				t.Fatal("expected an error")
			}
			if !IsConflict(err) {
				t.Fatalf("the 409 must survive a %s body, got %v", tt.name, err)
			}
			if IsRetriable(err) {
				t.Fatalf("the 409 must stay terminal with a %s body", tt.name)
			}
			if !strings.Contains(err.Error(), "409") {
				t.Fatalf("the error must mention the status code, got %q", err.Error())
			}
		})
	}
}

func TestTransportFailureIsRetriable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := server.URL
	// Close it so nothing is listening; the client must treat the dial
	// failure as retriable rather than as a terminal answer.
	server.Close()

	client := newTestClient(t, url)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, _, err := client.Allocate(ctx, testNetwork, AllocateRequest{WorkloadID: "ns/pod/uid"})
	if err == nil {
		t.Fatal("expected an error against a closed server")
	}
	if !IsRetriable(err) {
		t.Fatalf("a transport failure must be retriable, got %v", err)
	}
}

func TestListPagesThroughAllAllocations(t *testing.T) {
	fake := newFakeServer(t)
	client := newTestClient(t, fake.URL)
	ctx := context.Background()
	registerTestPool(t, client)

	// The fake caps a page at two, so five allocations need three pages.
	want := map[string]bool{}
	for _, id := range []string{"ns/a/1", "ns/b/2", "ns/c/3", "ns/d/4", "ns/e/5"} {
		if _, _, err := client.Allocate(ctx, testNetwork, AllocateRequest{WorkloadID: id}); err != nil {
			t.Fatalf("Allocate %s: %v", id, err)
		}
		want[id] = true
	}

	var seen []string
	var token string
	pages := 0
	for {
		page, err := client.ListAllocations(ctx, testNetwork, 0, token)
		if err != nil {
			t.Fatalf("ListAllocations: %v", err)
		}
		pages++
		for _, allocation := range page.References {
			seen = append(seen, allocation.WorkloadID)
		}
		if page.Continue == "" {
			break
		}
		token = page.Continue
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}

	if pages != 3 {
		t.Fatalf("expected 3 pages for 5 allocations at 2 per page, got %d", pages)
	}
	if len(seen) != len(want) {
		t.Fatalf("expected %d allocations, got %v", len(want), seen)
	}
	for _, id := range seen {
		if !want[id] {
			t.Fatalf("unexpected allocation %q", id)
		}
	}
}

func TestStatusReportsVersionAndCapabilities(t *testing.T) {
	fake := newFakeServer(t)
	client := newTestClient(t, fake.URL)

	status, err := client.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !status.Ready {
		t.Fatal("expected the fake plugin to report ready")
	}
	if !status.SupportsAPIVersion() {
		t.Fatalf("expected v1 to be supported, got %v", status.SupportedAPIVersions)
	}
	if !status.HasCapability("requested-ips") {
		t.Fatalf("expected the requested-ips capability, got %v", status.Capabilities)
	}
	if status.HasCapability("owner-references") {
		t.Fatal("did not expect an unadvertised capability to be reported")
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "empty", value: "", want: 0},
		{name: "delta seconds", value: "7", want: 7 * time.Second},
		{name: "zero seconds", value: "0", want: 0},
		{name: "negative seconds", value: "-5", want: 0},
		{name: "http date in the future", value: now.Add(30 * time.Second).Format(http.TimeFormat), want: 30 * time.Second},
		{name: "http date in the past", value: now.Add(-30 * time.Second).Format(http.TimeFormat), want: 0},
		{name: "garbage", value: "soon", want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseRetryAfter(tt.value, now); got != tt.want {
				t.Fatalf("parseRetryAfter(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestContextCancellationStopsRetrying(t *testing.T) {
	var attempts int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		writeProblem(w, http.StatusServiceUnavailable, "not ready", "syncing", "60")
	}))
	defer server.Close()

	client := newTestClient(t, server.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, _, err := client.Allocate(ctx, testNetwork, AllocateRequest{WorkloadID: "ns/pod/uid"})
	if err == nil {
		t.Fatal("expected an error once the context expired")
	}
	if !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("expected the context error to be surfaced, got %v", err)
	}
	// A Retry-After of 60s must not be slept through past the deadline.
	if attempts > 2 {
		t.Fatalf("expected the client to stop quickly, got %d attempts", attempts)
	}
}
