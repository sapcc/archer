<!--
SPDX-FileCopyrightText: 2025 SAP SE or an SAP affiliate company

SPDX-License-Identifier: Apache-2.0
-->

# Changelog

All notable changes to archerctl will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [2.9.3] - 2026-12-08

### Added

- archer-f5-agent: new `ERROR_CONFLICT` service status — set when a Neutron-allocated SelfIP or SNAT port conflicts with one of the service's own IP addresses (Neutron IPAM is unaware of service IPs, which live in the Archer DB rather than as Neutron ports). The affected service is skipped during provisioning while other services continue processing normally; it is not retried automatically and must be manually resolved by updating or recreating the service.

### Changed

- Updated `github.com/sethvargo/go-retry` to v0.7.0, which removed the `WithMaxDuration` backoff wrapper. Retry timeouts for F5 agent API calls and `archerctl` wait operations are now enforced via a context deadline (`context.WithTimeout`), which also cancels the in-flight request when the deadline is reached.

### Fixed

- archer-server: service creation and update now rejects IP addresses that conflict with an already-allocated SelfIP port (`device_owner: network:f5selfip`) on the same network, closing a gap where only SNAT port conflicts were checked.

## [2.9.2] - 2026-11-18

### Added

- archer-server: new `archer_audit_events_total` Prometheus counter (label `outcome`: `recorded`, `skipped_4xx`, `dropped_no_principal`, `dropped_invalid_principal`). It makes audit events dropped before they reach the message bus observable, e.g. when every event is dropped because no security principal is present (auth strategy `none` or requests without a token) — in that case the `audittools_*` submission counters stay at zero and look identical to "no traffic".

### Changed

- archer-server: `proxy_protocol` now defaults to `false` when creating a service. Previously it defaulted to `true`.
- archer-server: audit backend errors from go-bits' audittools (RabbitMQ publish and connection failures) are now routed through logrus, so they show up in the same structured format as the rest of Archer's logs instead of as plain stdlib log lines that log pipelines expecting logrus format can miss.

## [2.9.1] - 2026-10-26

### Fixed

- archer-server: `POST /service` no longer deadlocks when as many requests run at once as the database pool has connections. The query that picks the least-loaded agent ran on the pool instead of the open transaction, so each request held one connection and waited for a second one. With a pool of one connection, every post waited until its context ended.
- archer-f5-agent: Pool health checks via Prometheus now work correctly on devices where F5 truncates `ltmPoolMbrStatusPoolName` in the SNMP OID index (e.g. lb011). The agent joins against the `snmp_f5_ltmPoolMbrStatusPoolName` companion metric, which carries the full untruncated pool name, so pool UUIDs are matched correctly.
- archerctl: make `endpoint list --long` column ordering deterministic.

## [2.9.0] - 2026-10-14

### Added

- archer-ni-agent: Add `HealthScrapeLoop` that runs every minute and sets `health_status` to `ONLINE`, `OFFLINE`, or `UNCHECKED` based on whether each service's HAProxy instances are running.
- archer-server: Set `health_status = OFFLINE` on NI services immediately when the scheduler migrates them off a stale agent.
- archer-ni-agent: `DEBUG` environment variable to enable debug logging without editing the config file.

### Fixed

- archer-ni-agent: Set the default gateway in the endpoint's network namespace so traffic is reachable via a router (supports IPv4 and IPv6).
- archer-ni-agent: Fix second endpoint on the same network failing to start — `EnsureNetworkNamespace` was incorrectly validating the namespace by looking up the current endpoint's tap interface, which doesn't exist yet for new endpoints. Now checks for `veth0` inside the namespace instead.
- archer-ni-agent: Fix second service on the same network not being served — HAProxy config was generated for only the first service's ports. `AddInstance` now tracks all services per network and hot-reloads HAProxy (`-sf`) when a new service is added.
- archer-ni-agent: Fix endpoints unreachable for unicast traffic (ARP worked, ping/TCP failed) on linuxbridge deployments — the veth pair was created with the Neutron port MAC on both ends. The bridge then registered the port MAC as a local FDB entry for the tap, so the kernel delivered all unicast frames for the endpoint to the bridge's own stack and dropped them. The tap now keeps a random kernel-generated MAC; existing endpoints need their tap MAC changed (or the endpoint recreated) to recover.
- archer-f5-agent: Prometheus health scraping now correctly filters by `devicename` (active device) instead of `status=active` (a NetBox label carried by both HA peers). Previously the standby device's red pool member states caused worst-wins aggregation to return OFFLINE even when the active device was healthy. Also adds a per-service fallback to direct F5 device scraping when a service has no data in Prometheus, with a warning log.

## [2.8.0] - 2026-10-07

### Added

- archer-f5-agent: Prometheus-based health scraping and failover detection via `health_scrape_prometheus` config option. When configured, a single PromQL query replaces N per-service F5 API calls each scrape cycle, with automatic fallback to direct device polling on Prometheus unavailability.

### Changed

- archer-f5-agent: direct health scraping now fetches all pool stats in one bulk F5 API call (`ltm/pool/stats`) instead of one call per service port.
- archer-f5-agent: default `health_scrape_interval` reduced from 5m to 1m.
- archer-f5-agent: `SyncActiveDevice` scheduler job is staggered by half the scrape interval to avoid coinciding with `HealthScrapeLoop`.
- archer-f5-agent: removed synchronous `ProcessServices` call on startup; pending services are picked up by the existing `PendingSyncLoop` scheduler job instead.

### Fixed

- archer-server: the rate limit middleware is now actually enforced. Previously no IP lookup was configured on the tollbooth limiter, so tollbooth silently skipped rate limiting for every request (it cannot identify a client without one), and the `rate_limit` setting had no effect. The limiter now keys on `X-Forwarded-For` when `enable_proxy_headers_parsing` is set (behind an ingress), or on `RemoteAddr` for direct connections. The default `rate_limit` has been reduced from 100 to 30 requests per second.
- archer-f5-agent: gocron structured log arguments (key-value pairs) are now correctly forwarded to logrus as fields instead of being passed as `Printf` format args, which produced garbled `%!(EXTRA ...)` output.
- archer-f5-agent: `cleanupOrphanedTenants` no longer skips deleting an orphaned endpoint tenant partition (`net-<network>`) when an unrelated service on the same host happens to use that network. Previously such a service permanently protected the orphaned partition from cleanup.
- archer-f5-agent: REJECTED endpoints no longer keep their `net-<network>` tenant partition alive, and no longer render a dangling Virtual Server. A stale Virtual Server referencing a `Common/Shared` pool previously blocked that pool's deletion (AS3 error `01070265`), failing every `ProcessServices` run. Orphan cleanup now also runs before the Common post so the freed pool can be deleted in the same pass.

## [2.7.4] - 2026-09-25

### Fixed

- archer-ni-agent: endpoint ports (device_owner `network:archer`) are now deleted from Neutron when an owned endpoint is deleted, preventing permanent port leaks for the `cp` provider.
- archer-server: two `POST /endpoint` error paths (no agent found for host, no physical network segment found) now correctly delete the just-allocated Neutron port before returning 400.

### Changed

- archer-f5-agent: the proxy protocol v2 iRule is now declared once in `/Common/Shared` and referenced by endpoints, instead of being embedded into every endpoint declaration. `ProcessServices` runs synchronously on startup to ensure the shared iRule exists before any endpoint job references it.

## [2.7.3] - 2026-09-02

- archer-f5-agent: removed `timeout` metering from pp2 irule after performance adjustments

## [2.7.2] - 2026-09-02

### Changed

- archer-server: increased maximum number of ports per service from 8 to 10.

## [2.7.1] - 2026-08-25

### Fixed

- archer-f5-agent: `ProcessEndpoint` now deletes blocking endpoint rows when the parent service is `PENDING_DELETE`, unblocking service deletion that was previously stuck due to a foreign-key constraint.
- archer-server: reject `POST /endpoint` with 400 when the target service is in `PENDING_DELETE` state, preventing new endpoints from being created on a service being torn down.
- archer-f5-agent: advisory lock IDs are now derived per-host (FNV-1a hash of the agent hostname) so agents managing different F5 hosts no longer compete for the same PostgreSQL advisory lock, preventing lock starvation when one agent runs a long `ProcessServices` cycle.

## [2.7.0] - 2026-08-21

### Added

- F5 agent: services with `ports: [0]` (wildcard) are now supported for the tenant provider, representing all TCP ports. A wildcard service generates a single AS3 pool and virtual service instead of expanding the full port range, preventing AS3 declaration bloat and BIG-IP task-status timeouts.
- archerctl: `--all-ports` flag for `service create` as a convenience shorthand for `--port 0`.
- API: limit maximum number of ports per service to 8; use port 0 (wildcard) for all-ports instead of enumerating large ranges.
- archerctl: `service list` supports server-side filtering by `--host`, `--provider`, `--status`, `--availability-zone`, `--network`, `--visibility`, and `--enabled`/`--disabled`.
- archerctl: `endpoint list` supports server-side filtering by `--service`, `--network`, `--status`, and `--connection-mirroring`/`--no-connection-mirroring`.
- API: service responses include the number of associated endpoints in the optional `in_use` field; `archerctl service list` uses this field instead of issuing one request per service.

### Fixed

- archer-f5-agent: recover from panics in `go-bigip`'s `PostAs3Bigip` (nil interface conversion on malformed AS3 task-status response) instead of crashing the process and leaving the advisory lock stranded in the database.
- archer-server: reject service creation/update when the specified IP address conflicts with an already-allocated SNAT port on the same network, preventing unresolvable provisioning failures on the F5 agent.

## [2.6.0] - 2026-08-20

### Added

- archer-server, archer-f5-agent, archer-ni-agent: optional `net/http/pprof` profiling endpoints, enabled with `--pprof` (config `pprof`) and served on a dedicated listener configurable via `--pprof-listen` (config `pprof_listen`, default `127.0.0.1:6060`). Access is restricted to requests from localhost. In addition to the standard endpoints under `/debug/pprof/`, `GET /debug/pprof/exe` returns the running binary for use with `go tool pprof`.

### Changed

- archer-ni-agent: HAProxy log verbosity now follows the agent's log level — `--debug` surfaces HAProxy `debug` logs, otherwise it is capped at `info` (previously HAProxy defaulted to emitting all levels).

### Security

- archer-ni-agent: the data path between HAProxy and the upstream service is now proxied by `socat` (one process per port) instead of root goroutines inside the agent. socat is spawned per network only when an endpoint on that network needs it (endpoint-triggered, alongside HAProxy), runs in the pod network namespace, and drops to an unprivileged user via socat's `su-d` — so a compromise of the byte-forwarding component cannot reach the agent's netns/netlink/DB/Neutron access. Requires `SYS_CHROOT`, `SETUID`, `SETGID`, and `KILL` capabilities on the agent container.
- archer-ni-agent: HAProxy and socat runtime files are unified under a single per-network directory `/run/archer/<network>/` (HAProxy `haproxy.conf`/`haproxy.pid`/`haproxy-stats.sock` and the `<port>.sock` sockets together), replacing the previous flat `haproxy-<network>.*` files. HAProxy chroots into that per-network directory.
- archer-ni-agent: HAProxy no longer runs as root — it drops privileges to an unprivileged user/group and runs chrooted, so a compromised worker cannot act as root or reach the wider filesystem. The drop user/group are configurable (`--run-user`/`--run-group`, default `nobody`/`nogroup`) and shared with socat. The runtime directory moved from world-writable `/tmp` to root-owned `/run/archer` (mode `0700`, configurable via `--run-dir`; the former `--temp-dir` is a deprecated alias); the generated config is created `0600`. HAProxy's stdout/stderr is forwarded to the agent's own output instead of per-network log files, and the `haproxy` binary is resolved to an absolute path at spawn time.

## [2.5.4] - 2026-08-04

### Fixed

- archer-server: reject migrating a service that is already `PENDING_UPDATE`. `POST /service/{id}/migrate` returns 400 and the scheduler skips it, so a retry cannot reset an in-flight migration and ping-pong the service between hosts.
- archer-f5-agent: `ProcessEndpoint` defers its AS3 post until the owning service is `AVAILABLE`, avoiding a 422 for the not-yet-created `Common/Shared` snatpool when an endpoint run races ahead of the service during migration.
- archer-f5-agent, archer-ni-agent: `ProcessServices` and `ProcessEndpoint` status writes are now guarded on the status the run acted on (via shared `db` helpers), so a delete (or other API change) arriving mid-reconcile is no longer clobbered back to `AVAILABLE` — the change survives and reconciles on the next notification.
- archer-f5-agent: a `ProcessServices` run skipped because another holds the serialization lock now reschedules after a short delay instead of logging an error-level `Job FAILED` or waiting for the next sync interval, so a migration whose notification loses the lock race still converges within seconds.
- archer-f5-agent: `ProcessServices` enqueues are coalesced — a burst of service notifications collapses to at most one queued run (with one guaranteed follow-up for signals arriving mid-run) instead of queueing one full reconcile per notification.
- archer-f5-agent: an unexpected error resolving one service no longer aborts a `ProcessServices` run — the `Common` tenant is still re-posted (pruning migrated-away services) and healthy services' statuses are persisted before the error is returned for retry.
- archer-f5-agent: the F5OS token is refreshed 60s before its JWT expiry and its access is mutex-guarded, removing recurring 401s and re-auth backoff that slowed VCMP reconciles.
- archer-f5-agent: `ProcessServices` and `ProcessEndpoint` no longer hold `FOR UPDATE OF service` / `FOR UPDATE OF endpoint` row locks across the BigIP/Neutron I/O of a reconcile cycle. The agent now serializes its own runs with a transaction-scoped advisory lock (which carries no `service`/`endpoint` row locks), reads the rows without `FOR UPDATE`, performs all external I/O with no open write transaction, and persists status transitions in a short, status-guarded final transaction. This stops the agent — which can stay `idle in transaction` for seconds while waiting on BigIP/Neutron — from blocking the API's `FOR UPDATE` handlers into a `lock_timeout` and spurious HTTP 503 on `DELETE /service`.
- API handlers that lock a service row with `FOR UPDATE` (service delete, service migrate, endpoint create) now bound the lock wait with a 5s `lock_timeout` instead of blocking until the 30s request deadline. When the lock is held by another operation (e.g. an agent mid-reconcile), the handler now returns HTTP 503 with a `Retry-After` header, and logs the blocking session — its PID, `application_name`, state, how long it has held the lock, and its running query — so the actual lock holder can be identified from the logs.
- Requests whose context is cancelled or times out (e.g. the client disconnects or the request deadline is hit while waiting on a `FOR UPDATE` row lock) no longer surface as HTTP 500 with an error-level stack trace. The recovery middleware now detects context-cancellation panics and returns HTTP 499 (Client Closed Request), logged at info level. Such panics are also filtered out in Sentry via `BeforeSend`, so client disconnects no longer create Sentry issues.

## [2.5.3] - 2026-07-10

### Added

- Audit: POST and PUT request bodies (JSON only, capped at 64 KiB) are now included in CADF audit events as a `request_body` attachment, so audit trails record what changed, not just that something changed.

### Changed

- Audit: 4xx responses (auth rejections, missing resources, validation failures) are no longer recorded as audit events. These represent requests that never took effect and were polluting the audit trail with non-state-changing noise. 2xx/3xx successes and 5xx server errors continue to be audited.
- Audit: `NewAuditController` now returns an error instead of panicking when the audit backend configuration is invalid, so the caller can decide how to handle audit-config problems at startup.

### Fixed

- archer-server: panic-induced HTTP 500 responses are now correctly labelled `code="500"` in the Prometheus `http_requests_total`, `http_request_duration_seconds`, and `http_response_size_bytes` metrics. Previously, the panic-recovery middleware ran outside the Prometheus instrumentation, so these requests were recorded with `code="0"` instead.
- Audit: fixed a nil-pointer panic in the audit response wrapper when the security principal was missing from the request context (e.g. requests rejected before the auth middleware attached a token). Failing to audit now logs an error instead of crashing the HTTP handler.
- Audit: `WriteHeader` is now idempotent — a second call (from an error renderer, or the stdlib's implicit call from `Write`) no longer produces a duplicate audit event.

### Removed

- archer-server: dropped the `github.com/dre1080/recovr` dependency in favor of a small in-tree panic recovery middleware. Panic responses are now a plain `500 Internal Server Error` with no panic details in the body (the previous recovr middleware leaked the panic message, file, and line number into the HTML/JSON response). Stack traces are still logged server-side.

## [2.5.2] - 2026-07-06

### Fixed

- F5 agent: `ProcessServices` now provisions a SelfIP on the service subnet again. The 2.5.1 fix removed the call under the assumption that only endpoints need SelfIPs, but the AS3 SnatPool addresses and pool members are pinned to the service's route domain and require the BIG-IP to have L3 presence on the service VLAN — otherwise ARP for SNAT IPs and health monitors against pool members fail. The nil-pointer hardening in `EnsureSelfIPs` from 2.5.1 is retained; the new call runs with `dryRun=false` so the Neutron port is materialized and the SelfIP is created on the device.

## [2.5.1] - 2026-07-01

### Fixed

- F5 agent: `ProcessServices` no longer panics with a nil-pointer dereference in `EnsureSelfIPs` when a subnet has no matching Neutron SelfIP ports yet. Services don't need per-device SelfIPs (only endpoints do, and `ProcessEndpoint` already ensures them), so the redundant call has been removed. `EnsureSelfIPs` now also skips (rather than dereferences) devices with no port when invoked in dry-run.

## [2.5.0] - 2026-06-22

### Changed

- Service: F5/tenant services now always allocate a dedicated Neutron SNAT port pool. The `snat_pool_size` field defaults to 1 and is no longer optional in storage. **Upgrade impact:** existing services that previously used per-device SelfIP addresses for SNAT will be reallocated dedicated SNAT ports on the next agent sync. In-flight connections through the old SNAT addresses will be reset.

### Fixed

- Server: immediate notification job no longer captures the HTTP request context, so the DB lookup and Campfire send no longer fail with "context canceled" once the handler returns
- Scheduler: leader election now recovers when its dedicated PostgreSQL connection dies (server restart, proxy cycling, idle timeout) — previously the elector logged `failed to deallocate cached statement(s): conn closed` on every tick and the instance could never become leader again until restart

### Added

- Service: `snat_pool_size` field on services to scale outbound SNAT capacity (f5 provider only, range 1-8, default 1). The controller allocates service-scoped Neutron ports synchronously on create/update.
- IPv6 address support for service `ip_addresses` and endpoint `ip_address` fields
- Network Injection agent: IPv6 support for proxy and HAProxy configuration
- F5 agent: IPv6 support for Proxy Protocol v2 iRule (dual-stack AF_INET/AF_INET6 detection)
- Network Injection agent: Proxy Protocol v2 support via HAProxy `send-proxy-v2`

## [2.4.1] - 2026-04-30

### Fixed

- Replace LICENSE symlink with regular file for compatibility with license detection tools

## [2.4.0] - 2026-04-27

### Added

- `--cascade` flag to `service delete` command to delete all associated endpoints along with the service

### Fixed

- Server: use request context for database queries to prevent connection pool exhaustion when requests time out
- F5 agent: optimize `populateEndpointPorts` with O(n+m) map-based lookups and handle missing ports gracefully
- F5 agent: retain Neutron ports on rejection to enable re-acceptance without port recreation
- NI agent: `DisableInjection` no longer fetches port from Neutron, allowing cleanup even if port was manually deleted
- Server: log error when notification host lookup fails in accept/reject handler
- Agent: ensure endpoints are deleted before their services by scheduling pending endpoint deletions first

## [2.3.1] - 2026-04-22

### Fixed

- Server: accept rejected endpoints as PENDING_UPDATE (not PENDING_CREATE) since the Neutron port already exists
- Server: restrict accept/reject to only valid endpoint statuses to prevent agent lock contention

## [2.3.0] - 2026-04-20

### Added

- `--no-proxy-protocol` flag to `service create` and `service set` commands

### Fixed

- F5 agent: tolerate missing Neutron ports when endpoints are pending deletion/rejection
- Agent: fix DB notification thread reconnection - properly re-acquire connection when lost
- Agent: clarify log field names (`job_id`, `endpoint_ids`) for better debugging
- `service create` no longer defaults `require_approval`, `enabled`, and `proxy_protocol` when flags are not specified; the server defaults now apply

## [2.2.0] - 2026-04-16

### Added

- `connection_mirroring` field to endpoint resources for BIG-IP HA failover support
- `--connection-mirroring` flag to `endpoint create` and `endpoint set` commands
- `--no-connection-mirroring` flag to `endpoint set` command

## [2.1.0] - 2026-04-14

### Added

- `service create` and `service set` now support `--no-require-approval` flag to explicitly disable require-approval
- Commands now accept names in addition to IDs for services, endpoints, and networks (errors if multiple entities share the same name)

## [2.0.0] - 2026-04-03

### Added

- Add `service migrate` command to migrate a service to another agent
- Add `agent list` and `agent show` commands for viewing registered agents

## [1.9.0] - 2026-04-01

### Added

- Health status monitoring for services (ONLINE, DEGRADED, OFFLINE, UNCHECKED)
- Terminal colorization for CLI output

## [1.8.0] - 2026-03-31

### Added

- Support token-based authentication via `--os-token`/`OS_TOKEN`

## [1.7.0] - 2026-03-23

### Changed

- Internal config option fix for service visibility

## [1.6.0] - 2026-03-23

### Added

- Add IN_USE column for service list

## [1.5.0] - 2026-03-23

### Added

- Improve display of portrange (e.g. \[0, 4000-4031])

## [1.4.1] - 2025-11-17

### Changed

- Re-Release with goreleaser

[Unreleased]: https://github.com/sapcc/archer/compare/v2.9.3...HEAD

[2.9.3]: https://github.com/sapcc/archer/compare/v2.9.2...v2.9.3

[2.9.2]: https://github.com/sapcc/archer/compare/v2.9.1...v2.9.2

[2.9.1]: https://github.com/sapcc/archer/compare/v2.9.0...v2.9.1

[2.9.0]: https://github.com/sapcc/archer/compare/v2.8.0...v2.9.0

[2.8.0]: https://github.com/sapcc/archer/compare/v2.7.4...v2.8.0

[2.7.4]: https://github.com/sapcc/archer/compare/v2.7.3...v2.7.4

[2.7.3]: https://github.com/sapcc/archer/compare/v2.7.2...v2.7.3

[2.7.2]: https://github.com/sapcc/archer/compare/v2.7.1...v2.7.2

[2.7.1]: https://github.com/sapcc/archer/compare/v2.7.0...v2.7.1

[2.7.0]: https://github.com/sapcc/archer/compare/v2.6.0...v2.7.0

[2.6.0]: https://github.com/sapcc/archer/compare/v2.5.4...v2.6.0

[2.5.4]: https://github.com/sapcc/archer/compare/v2.5.3...v2.5.4

[2.5.3]: https://github.com/sapcc/archer/compare/v2.5.2...v2.5.3

[2.5.2]: https://github.com/sapcc/archer/compare/v2.5.1...v2.5.2

[2.5.1]: https://github.com/sapcc/archer/compare/v2.5.0...v2.5.1

[2.5.0]: https://github.com/sapcc/archer/compare/v2.4.1...v2.5.0

[2.4.1]: https://github.com/sapcc/archer/compare/v2.4.0...v2.4.1

[2.4.0]: https://github.com/sapcc/archer/compare/v2.3.1...v2.4.0

[2.3.1]: https://github.com/sapcc/archer/compare/v2.3.0...v2.3.1

[2.3.0]: https://github.com/sapcc/archer/compare/v2.2.0...v2.3.0

[2.2.0]: https://github.com/sapcc/archer/compare/v2.1.0...v2.2.0

[2.1.0]: https://github.com/sapcc/archer/compare/v2.0.0...v2.1.0

[2.0.0]: https://github.com/sapcc/archer/compare/v1.9.0...v2.0.0

[1.9.0]: https://github.com/sapcc/archer/compare/v1.8.0...v1.9.0

[1.8.0]: https://github.com/sapcc/archer/compare/v1.7.0...v1.8.0

[1.7.0]: https://github.com/sapcc/archer/compare/v1.6.0...v1.7.0

[1.6.0]: https://github.com/sapcc/archer/compare/v1.5.0...v1.6.0

[1.5.0]: https://github.com/sapcc/archer/compare/v1.4.1...v1.5.0

[1.4.1]: https://github.com/sapcc/archer/releases/tag/v1.4.1
