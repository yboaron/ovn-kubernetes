# External IPAM plugin wire contract (OKEP-6831)

This package implements the **client** side of the OVN-Kubernetes External IPAM
Plugin API. The wire contract is frozen and owned by the OKEP; this package must
not change paths, methods, status-code semantics, or payload field names.

Pinned at upstream commit `eff49d1be800fad372dade3d290255a4fe35a665`:

- OpenAPI (normative, single source of truth for the wire format):
  <https://github.com/ovn-kubernetes/ovn-kubernetes/blob/eff49d1be800fad372dade3d290255a4fe35a665/docs/okeps/okep-6831-external-ipam-plugin/openapi.yaml>
- OKEP (behaviour and rationale, defers wire details to the OpenAPI):
  <https://github.com/ovn-kubernetes/ovn-kubernetes/blob/eff49d1be800fad372dade3d290255a4fe35a665/docs/okeps/okep-6831-external-ipam-plugin/okep-6831-external-ipam-plugin.md>

## Operations implemented

All paths are relative to `{externalIPAM.url}/v1`.

| Operation | Method + path | Success | Notes |
|---|---|---|---|
| register | `PUT /networks/{network}/clusters/{cluster}` | `204` | Idempotent for identical subnets/exclusions; any mismatch is a terminal `409`. |
| deregister | `DELETE /networks/{network}/clusters/{cluster}` | `204` | Idempotent. `409` here means allocations still exist and is **retriable**, unlike every other `409`. |
| allocate | `POST /networks/{network}/clusters/{cluster}/allocations` | `201` new, `200` existing | Idempotent on `(network, cluster, workload_id)`. Omit `requested_ips` for next-available. |
| release | `DELETE /networks/{network}/clusters/{cluster}/allocations/{workload_id}` | `204` | Idempotent; `workload_id` is percent-encoded as a single path segment. |
| list | `GET /networks/{network}/clusters/{cluster}/allocations` | `200` | Paginated via `limit` / `continue`. Returns only the calling cluster's references. |
| status | `GET /status` | `200` | Returns `200` even when `ready` is false, so readiness is read from the body. |

## Status-code handling the client must preserve

- `200` vs `201` on allocate are both success. `201` means a new allocation,
  `200` means the existing one was returned (repeat request, or owner-based
  reclaim/co-hold). The client treats them identically apart from logging.
- `409` is **terminal** everywhere except deregister, where it means "your
  allocations have not drained yet" and is retriable.
- `429`, `500`, `503` and transport failures are retriable with backoff that
  honours `Retry-After` (delta-seconds or an HTTP-date).
- `503` on allocate covers both "not ready" and "pool exhausted"; both are
  retriable.
- `400`, `403` and `404` are terminal.
- Errors carry `application/problem+json` (RFC 9457). A body that is missing,
  truncated, or not valid problem+json must not mask the status code — the
  client falls back to the status code alone.

## Deliberate v1 gaps

- **No mTLS.** The OpenAPI declares `security: mutualTLS`. v1 wires
  `--external-ipam-cert-dir` through config but does not yet load a client
  certificate from it. Server-cert verification via `caBundle` is implemented.
- **No `owner`.** `owner` carries the IPAMClaim reference
  (`namespace/claim-name`) and enables same-cluster reclaim and cross-cluster
  co-hold. v1 always sends it empty, so every allocation is a plain pod
  allocation keyed only by `workload_id`.
- **No restart reconcile.** `list` is implemented and unit-tested, but nothing
  calls it yet to release orphaned allocations. See the TODO in `reconcile.go`.
