// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package external

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

const (
	// apiVersionPath is the major-version prefix every operation sits
	// under. A new prefix is minted only for a breaking change.
	apiVersionPath = "v1"

	// DefaultTimeout bounds a single request when the CUDN does not set
	// externalIPAM.timeoutSeconds.
	DefaultTimeout = 5 * time.Second

	// maxErrorBodySize caps how much of an error body is read before
	// parsing, so a misbehaving or compromised plugin cannot make
	// cluster-manager buffer an unbounded response.
	maxErrorBodySize = 64 << 10

	// maxResponseBodySize caps a success body. A full allocation list page
	// is the largest thing the client reads.
	maxResponseBodySize = 8 << 20
)

// defaultBackoff is the retry schedule for retriable failures. It is bounded
// rather than infinite: the pod and IPAMClaim handlers already requeue on
// error, so a long-lived outage is retried by the controller's own retry
// framework instead of by a goroutine parked inside this client.
var defaultBackoff = wait.Backoff{
	Duration: 250 * time.Millisecond,
	Factor:   2.0,
	Jitter:   0.1,
	Steps:    5,
	Cap:      5 * time.Second,
}

// ClientConfig describes one plugin endpoint.
type ClientConfig struct {
	// URL is the plugin base URL from the CUDN, without the version
	// prefix. The client appends /v1.
	URL string

	// CABundle is a PEM bundle used to verify the plugin's server
	// certificate. Empty means the system trust store.
	CABundle []byte

	// Timeout bounds a single request. Zero means DefaultTimeout.
	Timeout time.Duration

	// ClusterName is this cluster's identity, from --cluster-name. It
	// appears in every path, and with mTLS the plugin rejects a request
	// whose path disagrees with the client certificate's Common Name.
	ClusterName string

	// CertDir holds the client certificate (tls.crt, tls.key) this cluster
	// presents. Empty means no client certificate, which a plugin
	// configured for mTLS will refuse at the handshake.
	CertDir string

	// Backoff overrides the retry schedule. Only set by tests, which would
	// otherwise spend real seconds sleeping between attempts.
	Backoff *wait.Backoff
}

// Client talks to one external IPAM plugin endpoint on behalf of one cluster.
//
// It is safe for concurrent use. The underlying transport pools keep-alive
// connections, which matters because allocate sits on the pod-startup path:
// without pooling every pod would pay a fresh TLS handshake.
type Client struct {
	// baseURL already includes the version prefix and has no trailing
	// slash, e.g. https://ipam.example.net:9500/v1
	baseURL string
	cluster string
	http    *http.Client
	backoff wait.Backoff
}

// NewClient builds a client for the given endpoint.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.ClusterName == "" {
		return nil, fmt.Errorf("cluster name is required for external IPAM; set --cluster-name")
	}
	parsed, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid external IPAM URL %q: %w", cfg.URL, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("invalid external IPAM URL %q: scheme must be http or https", cfg.URL)
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("invalid external IPAM URL %q: missing host", cfg.URL)
	}

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	if len(cfg.CABundle) > 0 || cfg.CertDir != "" {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
		if len(cfg.CABundle) > 0 {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(cfg.CABundle) {
				return nil, fmt.Errorf("external IPAM caBundle contains no valid PEM certificate")
			}
			tlsConfig.RootCAs = pool
		}
		if cfg.CertDir != "" {
			reloader, err := loadClientCertificate(cfg.CertDir, cfg.ClusterName)
			if err != nil {
				return nil, err
			}
			// Through the callback, not Certificates, so that a rotated
			// certificate is picked up without a restart.
			tlsConfig.GetClientCertificate = reloader.get
		}
		transport.TLSClientConfig = tlsConfig
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	backoff := defaultBackoff
	if cfg.Backoff != nil {
		backoff = *cfg.Backoff
	}

	return &Client{
		baseURL: strings.TrimSuffix(parsed.String(), "/") + "/" + apiVersionPath,
		cluster: cfg.ClusterName,
		http:    &http.Client{Transport: transport, Timeout: timeout},
		backoff: backoff,
	}, nil
}

// Close releases pooled connections. Called when the network goes away.
func (c *Client) Close() {
	c.http.CloseIdleConnections()
}

// Cluster returns the cluster identity this client sends in every path.
func (c *Client) Cluster() string {
	return c.cluster
}

// path builds a URL under the version prefix, escaping each element so a
// workload_id containing "/" stays a single path segment.
func (c *Client) path(elems ...string) string {
	escaped := make([]string, 0, len(elems))
	for _, elem := range elems {
		escaped = append(escaped, url.PathEscape(elem))
	}
	return c.baseURL + "/" + strings.Join(escaped, "/")
}

// networkLabel converts an OVN-K internal network name into the RFC 1123
// label the contract requires for the {network} path parameter
// (^[a-z0-9]([-a-z0-9]*[a-z0-9])?$), e.g. "cluster_udn_blue-db" becomes
// "cluster-udn-blue-db". The mapping is deterministic, so every cluster
// sharing a network derives the same pool key; the plugin only ever sees
// the label. Callers keep passing the internal name, so in-process name
// comparisons against NetInfo are unaffected.
func networkLabel(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func (c *Client) networkPath(network string) string {
	return c.path("networks", networkLabel(network), "clusters", c.cluster)
}

func (c *Client) allocationsPath(network string) string {
	return c.networkPath(network) + "/allocations"
}

// RegisterNetwork registers, or confirms the registration of, a network pool
// for this cluster.
//
// Idempotent for an identical pool. A pool that differs in subnets or
// exclusions comes back as a terminal 409: the contract requires a deregister
// and re-register for that, since changing a live pool under allocations that
// were handed out of it is not something the plugin can do safely.
func (c *Client) RegisterNetwork(ctx context.Context, network string, req RegisterRequest) error {
	_, err := c.do(ctx, request{
		op:              "register",
		method:          http.MethodPut,
		url:             c.networkPath(network),
		body:            req,
		expectedStatus:  []int{http.StatusNoContent},
		retriableStatus: retriableStatus,
	}, nil)
	return err
}

// DeregisterNetwork drops this cluster's registration for the network. The
// shared pool survives for other clusters and is reaped when the last one
// leaves.
//
// 409 here is retriable, not terminal: it means allocations for this cluster
// have not drained yet. The caller keeps releasing workloads and retries.
func (c *Client) DeregisterNetwork(ctx context.Context, network string) error {
	_, err := c.do(ctx, request{
		op:             "deregister",
		method:         http.MethodDelete,
		url:            c.networkPath(network),
		expectedStatus: []int{http.StatusNoContent},
		retriableStatus: func(code int) bool {
			return code == http.StatusConflict || retriableStatus(code)
		},
	}, nil)
	return err
}

// Allocate asks for an address for a workload.
//
// created distinguishes 201 (a new allocation) from 200 (the existing one was
// returned, because this workload already had it or the owner is reclaiming
// it). Both are success; the distinction is only worth logging.
func (c *Client) Allocate(ctx context.Context, network string, req AllocateRequest) (allocation *Allocation, created bool, err error) {
	allocation = &Allocation{}
	status, err := c.do(ctx, request{
		op:              "allocate",
		method:          http.MethodPost,
		url:             c.allocationsPath(network),
		body:            req,
		expectedStatus:  []int{http.StatusOK, http.StatusCreated},
		retriableStatus: retriableStatus,
	}, allocation)
	if err != nil {
		return nil, false, err
	}
	if len(allocation.IPs) == 0 {
		return nil, false, fmt.Errorf("external IPAM allocate for workload %q on network %q returned no IPs",
			req.WorkloadID, network)
	}
	return allocation, status == http.StatusCreated, nil
}

// Release removes this cluster's reference for a workload, freeing the
// address once the last reference is gone. Idempotent, so releasing something
// already gone succeeds.
func (c *Client) Release(ctx context.Context, network, workloadID string) error {
	_, err := c.do(ctx, request{
		op:              "release",
		method:          http.MethodDelete,
		url:             c.allocationsPath(network) + "/" + url.PathEscape(workloadID),
		expectedStatus:  []int{http.StatusNoContent},
		retriableStatus: retriableStatus,
	}, nil)
	return err
}

// ListAllocations returns one page of this cluster's allocations for the
// network. The plugin never includes another cluster's references, which is
// what makes a reconcile driven off this listing safe.
//
// limit of 0 lets the plugin choose the page size; an empty continue token
// asks for the first page.
func (c *Client) ListAllocations(ctx context.Context, network string, limit int, continueToken string) (*AllocationList, error) {
	target := c.allocationsPath(network)
	query := url.Values{}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	if continueToken != "" {
		query.Set("continue", continueToken)
	}
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	list := &AllocationList{}
	if _, err := c.do(ctx, request{
		op:              "list",
		method:          http.MethodGet,
		url:             target,
		expectedStatus:  []int{http.StatusOK},
		retriableStatus: retriableStatus,
	}, list); err != nil {
		return nil, err
	}
	return list, nil
}

// Status reports readiness, served versions, capabilities and pool
// aggregates. It answers 200 even when the plugin is not ready, so readiness
// has to be read from the body.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	status := &Status{}
	if _, err := c.do(ctx, request{
		op:              "status",
		method:          http.MethodGet,
		url:             c.baseURL + "/status",
		expectedStatus:  []int{http.StatusOK},
		retriableStatus: retriableStatus,
	}, status); err != nil {
		return nil, err
	}
	return status, nil
}

// SupportsAPIVersion reports whether the plugin can serve the major version
// this client speaks. During a vN to vN+1 transition the server advertises
// both, so an older cluster keeps working until it is upgraded.
func (s *Status) SupportsAPIVersion() bool {
	for _, version := range s.SupportedAPIVersions {
		if version == apiVersionPath {
			return true
		}
	}
	return false
}

// HasCapability reports whether the plugin advertises an optional feature.
func (s *Status) HasCapability(capability string) bool {
	for _, c := range s.Capabilities {
		if c == capability {
			return true
		}
	}
	return false
}

// request describes one call, including how to classify its failures. The
// per-request retriableStatus hook exists because deregister's 409 means the
// opposite of everyone else's.
type request struct {
	op              string
	method          string
	url             string
	body            any
	expectedStatus  []int
	retriableStatus func(int) bool
}

// do performs a request, retrying retriable failures with backoff that honours
// Retry-After. out, when non-nil, receives the decoded success body.
func (c *Client) do(ctx context.Context, req request, out any) (int, error) {
	var encoded []byte
	if req.body != nil {
		var err error
		encoded, err = json.Marshal(req.body)
		if err != nil {
			return 0, fmt.Errorf("external IPAM %s: failed to encode request: %w", req.op, err)
		}
	}

	backoff := c.backoff
	var lastErr error
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return 0, fmt.Errorf("external IPAM %s: %w (last error: %v)", req.op, err, lastErr)
			}
			return 0, fmt.Errorf("external IPAM %s: %w", req.op, err)
		}

		status, err := c.attempt(ctx, req, encoded, out)
		if err == nil {
			return status, nil
		}
		lastErr = err

		if !IsRetriable(err) || backoff.Steps <= 0 {
			return status, err
		}

		delay := backoff.Step()
		if apiErr, ok := err.(*APIError); ok && apiErr.RetryAfter > delay {
			delay = apiErr.RetryAfter
		}
		klog.V(4).Infof("External IPAM %s failed (attempt %d), retrying in %s: %v", req.op, attempt+1, delay, err)

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return status, fmt.Errorf("external IPAM %s: %w (last error: %v)", req.op, ctx.Err(), lastErr)
		case <-timer.C:
		}
	}
}

// attempt performs a single request without retrying.
func (c *Client) attempt(ctx context.Context, req request, encoded []byte, out any) (int, error) {
	var bodyReader io.Reader
	if encoded != nil {
		bodyReader = bytes.NewReader(encoded)
	}
	httpReq, err := http.NewRequestWithContext(ctx, req.method, req.url, bodyReader)
	if err != nil {
		// A bad method or URL is a programming error, never worth a retry.
		return 0, &APIError{Op: req.op, Retriable: false, Problem: &Problem{
			Title:  "invalid request",
			Detail: err.Error(),
		}}
	}
	if encoded != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpReq.Header.Set("Accept", "application/json, application/problem+json")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		// Transport failures are retriable; a plugin restart or a brief
		// network blip must not fail pod startup outright.
		return 0, fmt.Errorf("external IPAM %s: %w", req.op, err)
	}
	defer func() {
		// Drain before closing so the connection can go back to the
		// idle pool instead of being torn down.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodySize))
		resp.Body.Close()
	}()

	for _, expected := range req.expectedStatus {
		if resp.StatusCode == expected {
			if out == nil {
				return resp.StatusCode, nil
			}
			decoder := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBodySize))
			if err := decoder.Decode(out); err != nil {
				return resp.StatusCode, fmt.Errorf("external IPAM %s: failed to decode response: %w", req.op, err)
			}
			return resp.StatusCode, nil
		}
	}

	return resp.StatusCode, &APIError{
		Op:         req.op,
		StatusCode: resp.StatusCode,
		Problem:    parseProblem(resp),
		RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()),
		Retriable:  req.retriableStatus(resp.StatusCode),
	}
}

// parseProblem reads an RFC 9457 error body. It returns nil rather than
// failing when the body is absent, truncated, or not problem+json, because the
// status code is what the caller acts on and a bad body must not mask it.
func parseProblem(resp *http.Response) *Problem {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodySize))
	if err != nil || len(body) == 0 {
		return nil
	}
	problem := &Problem{}
	if err := json.Unmarshal(body, problem); err != nil {
		return nil
	}
	if *problem == (Problem{}) {
		// Valid JSON carrying none of the fields we report, such as a
		// bare "null" or "{}". Nothing to add to the status code.
		return nil
	}
	return problem
}
