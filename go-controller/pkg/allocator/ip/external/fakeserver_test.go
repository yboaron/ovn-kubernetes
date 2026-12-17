// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package external

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeServer is an in-memory implementation of the subset of the OKEP-6831
// contract that the client uses. Tests run against it rather than against
// stubbed client methods, so the request shapes, path escaping and status-code
// semantics are all exercised for real.
//
// It really allocates: each pool tracks which addresses are taken, so
// idempotency, conflicts and exhaustion fall out of the behaviour instead of
// being scripted.
type fakeServer struct {
	*httptest.Server

	mu    sync.Mutex
	pools map[string]*fakePool

	// failNext, when set, makes the next matching request fail. Used for
	// the retry and error-mapping tests.
	failNext map[string]*fakeFailure

	// requests records every request as "METHOD path", in order.
	requests []string
}

type fakeFailure struct {
	status     int
	body       string
	retryAfter string
	// times is how many requests still fail; -1 means always.
	times int
}

type fakePool struct {
	subnets        []netip.Prefix
	excludeIPs     []netip.Addr
	excludeSubnets []netip.Prefix

	// allocations is keyed by workload_id.
	allocations map[string]*Allocation
	// taken maps an address to the workload holding it.
	taken map[netip.Addr]string
}

// poolKey scopes a pool by network and cluster, matching the contract's
// per-cluster registration.
func poolKey(network, cluster string) string { return network + "|" + cluster }

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	fake := &fakeServer{
		pools:    map[string]*fakePool{},
		failNext: map[string]*fakeFailure{},
	}
	fake.Server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.Close)
	return fake
}

// failOnce makes the next request to op fail with status, so a test can check
// that the client retries and then succeeds.
func (f *fakeServer) failOnce(op string, status int, retryAfter string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failNext[op] = &fakeFailure{status: status, retryAfter: retryAfter, times: 1}
}

func (f *fakeServer) recordedRequests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

func (f *fakeServer) allocationCount(network, cluster string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	pool := f.pools[poolKey(network, cluster)]
	if pool == nil {
		return 0
	}
	return len(pool.allocations)
}

func (f *fakeServer) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	f.mu.Unlock()

	// The client must send everything under the major-version prefix.
	if !strings.HasPrefix(r.URL.Path, "/v1/") {
		writeProblem(w, http.StatusNotFound, "unknown endpoint", r.URL.Path, "")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1/")

	if rest == "status" {
		writeJSON(w, http.StatusOK, Status{
			Ready:                true,
			APIVersion:           "v1",
			SupportedAPIVersions: []string{"v1"},
			Capabilities:         []string{"requested-ips"},
		})
		return
	}

	// networks/{network}/clusters/{cluster}[/allocations[/{workload_id}]]
	//
	// Split on the raw path so an escaped "/" inside a workload_id stays
	// one segment, then unescape, which is what the client relies on.
	segments := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/v1/"), "/")
	if len(segments) < 4 || segments[0] != "networks" || segments[2] != "clusters" {
		writeProblem(w, http.StatusNotFound, "unknown endpoint", r.URL.Path, "")
		return
	}
	network := unescape(segments[1])
	cluster := unescape(segments[3])

	switch {
	case len(segments) == 4:
		f.handleNetwork(w, r, network, cluster)
	case len(segments) == 5 && segments[4] == "allocations":
		f.handleAllocations(w, r, network, cluster)
	case len(segments) == 6 && segments[4] == "allocations":
		f.handleRelease(w, r, network, cluster, unescape(segments[5]))
	default:
		writeProblem(w, http.StatusNotFound, "unknown endpoint", r.URL.Path, "")
	}
}

// takeFailure consumes a scripted failure for op, if one is pending.
func (f *fakeServer) takeFailure(op string) *fakeFailure {
	f.mu.Lock()
	defer f.mu.Unlock()
	failure, ok := f.failNext[op]
	if !ok {
		return nil
	}
	if failure.times > 0 {
		failure.times--
		if failure.times == 0 {
			delete(f.failNext, op)
		}
	}
	return failure
}

func (f *fakeServer) handleNetwork(w http.ResponseWriter, r *http.Request, network, cluster string) {
	switch r.Method {
	case http.MethodPut:
		if failure := f.takeFailure("register"); failure != nil {
			writeFailure(w, failure)
			return
		}
		var req RegisterRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeProblem(w, http.StatusBadRequest, "malformed body", err.Error(), "")
			return
		}
		if len(req.Subnets) == 0 {
			writeProblem(w, http.StatusBadRequest, "subnets is required", "", "")
			return
		}
		pool, err := newFakePool(req)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, "invalid pool", err.Error(), "")
			return
		}

		f.mu.Lock()
		defer f.mu.Unlock()
		if existing, ok := f.pools[poolKey(network, cluster)]; ok {
			// Re-registering an identical pool is a no-op; any
			// difference is a terminal conflict.
			if !existing.sameAs(pool) {
				writeProblem(w, http.StatusConflict, "pool mismatch",
					"the network is registered with different subnets or exclusions", "")
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		f.pools[poolKey(network, cluster)] = pool
		w.WriteHeader(http.StatusNoContent)

	case http.MethodDelete:
		if failure := f.takeFailure("deregister"); failure != nil {
			writeFailure(w, failure)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		pool, ok := f.pools[poolKey(network, cluster)]
		if !ok {
			// Idempotent: nothing to do.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if len(pool.allocations) > 0 {
			writeProblem(w, http.StatusConflict, "allocations still exist",
				fmt.Sprintf("%d allocation(s) remain", len(pool.allocations)), "1")
			return
		}
		delete(f.pools, poolKey(network, cluster))
		w.WriteHeader(http.StatusNoContent)

	default:
		writeProblem(w, http.StatusNotFound, "unknown method", r.Method, "")
	}
}

func (f *fakeServer) handleAllocations(w http.ResponseWriter, r *http.Request, network, cluster string) {
	switch r.Method {
	case http.MethodPost:
		if failure := f.takeFailure("allocate"); failure != nil {
			writeFailure(w, failure)
			return
		}
		var req AllocateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeProblem(w, http.StatusBadRequest, "malformed body", err.Error(), "")
			return
		}
		if req.WorkloadID == "" {
			writeProblem(w, http.StatusBadRequest, "workload_id is required", "", "")
			return
		}

		f.mu.Lock()
		defer f.mu.Unlock()
		pool, ok := f.pools[poolKey(network, cluster)]
		if !ok {
			writeProblem(w, http.StatusNotFound, "unknown network", network, "")
			return
		}
		status, allocation, problem := pool.allocate(network, cluster, req)
		if problem != nil {
			writeProblem(w, problem.Status, problem.Title, problem.Detail, retryAfterFor(problem.Status))
			return
		}
		writeJSON(w, status, allocation)

	case http.MethodGet:
		if failure := f.takeFailure("list"); failure != nil {
			writeFailure(w, failure)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		pool, ok := f.pools[poolKey(network, cluster)]
		if !ok {
			writeProblem(w, http.StatusNotFound, "unknown network", network, "")
			return
		}

		// Deterministic order so pagination is testable.
		ids := make([]string, 0, len(pool.allocations))
		for id := range pool.allocations {
			ids = append(ids, id)
		}
		sortStrings(ids)

		start := 0
		if token := r.URL.Query().Get("continue"); token != "" {
			parsed, err := strconv.Atoi(token)
			if err != nil || parsed < 0 || parsed > len(ids) {
				writeProblem(w, http.StatusBadRequest, "invalid continue token", token, "")
				return
			}
			start = parsed
		}
		limit := len(ids) - start
		if raw := r.URL.Query().Get("limit"); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 1 {
				writeProblem(w, http.StatusBadRequest, "invalid limit", raw, "")
				return
			}
			if parsed < limit {
				limit = parsed
			}
		}
		// Hand out at most two per page regardless, so the client's
		// paging loop is exercised even for small result sets.
		if limit > 2 {
			limit = 2
		}

		list := AllocationList{References: []Allocation{}}
		for _, id := range ids[start : start+limit] {
			list.References = append(list.References, *pool.allocations[id])
		}
		if start+limit < len(ids) {
			list.Continue = strconv.Itoa(start + limit)
		}
		writeJSON(w, http.StatusOK, list)

	default:
		writeProblem(w, http.StatusNotFound, "unknown method", r.Method, "")
	}
}

func (f *fakeServer) handleRelease(w http.ResponseWriter, r *http.Request, network, cluster, workloadID string) {
	if r.Method != http.MethodDelete {
		writeProblem(w, http.StatusNotFound, "unknown method", r.Method, "")
		return
	}
	if failure := f.takeFailure("release"); failure != nil {
		writeFailure(w, failure)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	pool, ok := f.pools[poolKey(network, cluster)]
	if !ok {
		writeProblem(w, http.StatusNotFound, "unknown network", network, "")
		return
	}
	pool.release(workloadID)
	// Idempotent whether or not anything was there.
	w.WriteHeader(http.StatusNoContent)
}

func newFakePool(req RegisterRequest) (*fakePool, error) {
	pool := &fakePool{
		allocations: map[string]*Allocation{},
		taken:       map[netip.Addr]string{},
	}
	for _, raw := range req.Subnets {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid subnet %q: %w", raw, err)
		}
		pool.subnets = append(pool.subnets, prefix)
	}
	for _, raw := range req.ExcludeIPs {
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid exclude_ip %q: %w", raw, err)
		}
		pool.excludeIPs = append(pool.excludeIPs, addr)
	}
	for _, raw := range req.ExcludeSubnets {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid exclude_subnet %q: %w", raw, err)
		}
		pool.excludeSubnets = append(pool.excludeSubnets, prefix)
	}
	return pool, nil
}

func (p *fakePool) sameAs(other *fakePool) bool {
	return prefixesEqual(p.subnets, other.subnets) &&
		addrsEqual(p.excludeIPs, other.excludeIPs) &&
		prefixesEqual(p.excludeSubnets, other.excludeSubnets)
}

func (p *fakePool) excluded(addr netip.Addr) bool {
	for _, exc := range p.excludeIPs {
		if exc == addr {
			return true
		}
	}
	for _, exc := range p.excludeSubnets {
		if exc.Contains(addr) {
			return true
		}
	}
	return false
}

// allocate implements the contract's allocate semantics: idempotent per
// workload, exact when requested_ips is set, next-available otherwise.
func (p *fakePool) allocate(network, cluster string, req AllocateRequest) (int, *Allocation, *Problem) {
	if existing, ok := p.allocations[req.WorkloadID]; ok {
		if len(req.RequestedIPs) > 0 && !sameIPSet(existing.IPs, req.RequestedIPs) {
			return 0, nil, &Problem{
				Status: http.StatusConflict,
				Title:  "workload already holds different addresses",
				Detail: strings.Join(existing.IPs, ","),
			}
		}
		return http.StatusOK, existing, nil
	}

	var ips []string
	if len(req.RequestedIPs) > 0 {
		for _, raw := range req.RequestedIPs {
			prefix, err := netip.ParsePrefix(raw)
			if err != nil {
				return 0, nil, &Problem{Status: http.StatusBadRequest, Title: "invalid requested_ip", Detail: raw}
			}
			addr := prefix.Addr()
			if !p.inPool(addr) {
				return 0, nil, &Problem{Status: http.StatusConflict, Title: "requested IP is outside the pool", Detail: raw}
			}
			if p.excluded(addr) {
				return 0, nil, &Problem{Status: http.StatusConflict, Title: "requested IP is excluded", Detail: raw}
			}
			if holder, ok := p.taken[addr]; ok && holder != req.WorkloadID {
				return 0, nil, &Problem{Status: http.StatusConflict, Title: "requested IP is held by another workload", Detail: holder}
			}
			ips = append(ips, raw)
		}
	} else {
		for _, prefix := range p.subnets {
			addr, ok := p.nextFree(prefix)
			if !ok {
				// Exhaustion is retriable, not a conflict:
				// another workload may free an address.
				return 0, nil, &Problem{Status: http.StatusServiceUnavailable, Title: "pool exhausted", Detail: prefix.String()}
			}
			ips = append(ips, netip.PrefixFrom(addr, prefix.Bits()).String())
		}
	}

	allocation := &Allocation{
		WorkloadID: req.WorkloadID,
		Network:    network,
		IPs:        ips,
		Owner:      req.Owner,
		References: []Reference{{WorkloadID: req.WorkloadID, Cluster: cluster}},
	}
	for _, raw := range ips {
		prefix, _ := netip.ParsePrefix(raw)
		p.taken[prefix.Addr()] = req.WorkloadID
	}
	p.allocations[req.WorkloadID] = allocation
	return http.StatusCreated, allocation, nil
}

func (p *fakePool) release(workloadID string) {
	allocation, ok := p.allocations[workloadID]
	if !ok {
		return
	}
	for _, raw := range allocation.IPs {
		if prefix, err := netip.ParsePrefix(raw); err == nil {
			delete(p.taken, prefix.Addr())
		}
	}
	delete(p.allocations, workloadID)
}

func (p *fakePool) inPool(addr netip.Addr) bool {
	for _, prefix := range p.subnets {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// nextFree walks the subnet for an address that is neither excluded nor taken.
// It skips the network address, and for IPv4 the broadcast address, the same
// way the built-in allocator does.
func (p *fakePool) nextFree(prefix netip.Prefix) (netip.Addr, bool) {
	addr := prefix.Masked().Addr().Next()
	for prefix.Contains(addr) {
		if addr.Is4() && isIPv4Broadcast(prefix, addr) {
			return netip.Addr{}, false
		}
		if !p.excluded(addr) {
			if _, taken := p.taken[addr]; !taken {
				return addr, true
			}
		}
		addr = addr.Next()
	}
	return netip.Addr{}, false
}

func isIPv4Broadcast(prefix netip.Prefix, addr netip.Addr) bool {
	ones := prefix.Bits()
	masked := prefix.Masked().Addr().As4()
	hostBits := 32 - ones
	value := uint32(masked[0])<<24 | uint32(masked[1])<<16 | uint32(masked[2])<<8 | uint32(masked[3])
	if hostBits < 32 {
		value |= (1 << hostBits) - 1
	}
	broadcast := netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)})
	return addr == broadcast
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeProblem(w http.ResponseWriter, status int, title, detail, retryAfter string) {
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(Problem{Type: "about:blank", Title: title, Status: status, Detail: detail})
}

func writeFailure(w http.ResponseWriter, failure *fakeFailure) {
	if failure.retryAfter != "" {
		w.Header().Set("Retry-After", failure.retryAfter)
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(failure.status)
	if failure.body != "" {
		_, _ = w.Write([]byte(failure.body))
		return
	}
	_ = json.NewEncoder(w).Encode(Problem{Title: "injected failure", Status: failure.status})
}

func retryAfterFor(status int) string {
	if status == http.StatusServiceUnavailable {
		return "1"
	}
	return ""
}

func unescape(segment string) string {
	decoded, err := url.PathUnescape(segment)
	if err != nil {
		return segment
	}
	return decoded
}

func sameIPSet(a []string, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for _, want := range b {
		var found bool
		for _, got := range a {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func prefixesEqual(a, b []netip.Prefix) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func addrsEqual(a, b []netip.Addr) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// mustCIDR parses a CIDR into the host-address-plus-mask form the allocator
// interface uses.
func mustCIDR(t *testing.T, cidr string) *net.IPNet {
	t.Helper()
	ip, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatalf("invalid CIDR %q: %v", cidr, err)
	}
	return &net.IPNet{IP: ip, Mask: ipNet.Mask}
}
