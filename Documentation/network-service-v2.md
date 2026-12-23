# Draft: CNI Network Service Interface v2

**Status:** Discussion draft

## Summary

Define a versioned, runtime-facing network service interface alongside the
existing CNI executable interface. The CNI project would own the protocol,
client library, and conformance tests. A service implementation and its
network providers are outside this proposal, just as individual CNI plugin
implementations are outside the CNI library.

The interface should preserve CNI's existing attachment lifecycle and
cleanup contract rather than introduce a second lifecycle model. The existing
executable interface remains supported; adopting the service interface is an
independent runtime choice.

This is a proposal for discussion, not a commitment that the interface is a
new CNI specification version or that gRPC is the final transport.

## Existing proof of concept

A separate containerd proof of concept exercises a local gRPC boundary with
basic status, setup, and removal calls and a small Linux veth provider. It is
useful as a runtime integration experiment, but its minimal protocol is not the
proposed v2 contract. It does not provide the durable journal, recovery,
multiple attachments, CDI/NRI integration, or restart guarantees described
here.

The proof of concept should remain an implementation experiment. Its current
RPC names and provider behavior should not constrain the CNI interface.

The POC is opt-in through containerd configuration and requires a dedicated
Linux test environment with `CAP_NET_ADMIN` and `CAP_SYS_ADMIN`. Its sample
provider creates one veth pair per sandbox with addresses from
`198.18.0.0/16`; it does not provide external routing, NAT, DNS connectivity,
or pod-to-pod networking, and it rejects port mappings and bandwidth limits.
The address range must not overlap networks used by the test host. Do not
enable this POC on production nodes, existing clusters, or shared hosts.
Build/run and privileged integration-test instructions belong with the
containerd POC, not in this protocol proposal.

## Motivation

Some runtimes need a persistent local service boundary for network operations,
instead of invoking plugin executables directly. A shared, versioned interface
could let runtimes use network services without coupling their integration to
a particular service or provider implementation.

The interface must preserve durable attachment inputs and results, support
cleanup after partial setup, and allow cleanup retries after runtime or service
restarts.

## Goals

- Define a runtime-independent interface for network attachment lifecycle
  operations.
- Preserve CNI's existing `ADD`, `DEL`, `CHECK`, and `GC` lifecycle semantics.
- Support one or multiple network attachments per sandbox.
- Allow explicitly network-isolated sandboxes to have zero attachments.
- Fail closed when required setup or readiness checks fail.
- Persist lifecycle state across service, runtime, and node restarts.
- Support durable service-side state through a journal abstraction, with a
  bbolt-backed implementation available.
- Return optional, typed device requirements for container creation.
- Keep runtime-owned attachment intent and service-owned operational state
  separate.
- Allow runtimes other than containerd to implement the protocol without
  depending on containerd metadata.
- Allow existing CNI executable-based networking to continue unchanged.

## Non-goals

- Implement a network service, dataplane, IPAM system, or provider in this
  repository.
- Automatically wrap or translate arbitrary CNI executables into service
  providers.
- Replace or change the existing CNI executable specification.
- Define Kubernetes or CRI API changes.
- Require exactly-once execution across RPC failures and network side effects.
- Define a new asynchronous cleanup handoff in which the runtime can forget an
  attachment before deletion succeeds.
- Automatically block traffic from already-running workloads when the network
  service fails.
- Define Windows support for the initial version.

## Architecture and ownership

```text
Kubelet / orchestrator
        |
        | existing runtime API
        v
Container runtime
  - sandbox lifecycle and namespace
  - durable attachment intent and CNI results
  - decides whether sandbox creation succeeds
        |
        | versioned network service protocol
        v
Network service
  - service-owned operation journal
  - recovery of its own work
        |
        v
Network provider(s)

Container creation -> runtime device policy -> CDI and/or NRI -> OCI spec
```

The runtime owns sandbox lifecycle, namespace creation/removal, its durable
attachment records, and the decision to report a sandbox ready. The service
owns network operations and its service-side journal. Provider selection,
dataplane behavior, and provider-specific state remain implementation details
of the service and its providers.

The initial protocol should support one attachment per lifecycle call. The
runtime coordinates multiple attachments and makes the sandbox ready only
when all required attachments succeed. An initial runtime may configure
attachments serially, provided it preserves the failure and cleanup contract.

The service boundary is intended to be local to a node in the first
implementation. The protocol must not rely on a particular runtime's internal
database, and a runtime identifier is not itself authentication. Access to the
service must be restricted by the transport and deployment.

## Lifecycle contract

The service interface should follow the lifecycle contract in the [CNI
specification](../SPEC.md):

- Within a runtime scope, an attachment is identified consistently with CNI's
  `(CNI_CONTAINERID, CNI_IFNAME)` identity.
- The runtime persists the configuration and successful result needed for
  later operations. The CNI spec already requires the `ADD` result to be
  stored persistently for `CHECK` and `DEL`.
- The runtime eventually invokes `DEL` after `ADD`, including when `ADD`
  fails. `DEL` may be invoked more than once.
- A failed or timed-out `ADD` does not prove that no resources were created.
  The runtime must retain enough information to issue `DEL`; it must not
  blindly retry an `ADD` whose outcome is unknown.
- A failed or timed-out `DEL` is not a completed cleanup. The runtime retains
  the cleanup obligation and retries. The service reports success only when
  the requested deletion is complete.
- The runtime owns removal of the network namespace. `DEL` must work when the
  namespace reference is absent, as permitted by the CNI contract.
- `CHECK` and `GC` retain their existing CNI purposes. `GC` may clean stale
  resources after loss of runtime state; it is not a replacement for successful
  per-attachment `DEL`.

An RPC timeout or lost response leaves the caller uncertain about the result.
The interface must document which operations are safe to repeat and how the
runtime recovers an unknown outcome. In particular, it must not imply that
transport-level retries make provider side effects exactly-once.

For a failed or uncertain `ADD`, the runtime retains the original attachment
configuration and attempts `DEL` rather than blindly repeating `ADD`. A
service may use its journal and provider-specific inspection to determine
whether setup completed, but it must not claim success or cleanup based only
on the RPC outcome. If cleanup cannot be confirmed, the runtime keeps the
attachment record and surfaces/retries the failure. There is no `ACCEPTED`
response that transfers cleanup ownership and permits the runtime to discard
its record.

Operations for the same attachment must not run concurrently. `GC` must be
serialized against `ADD` and `DEL` for the relevant runtime scope, consistent
with the CNI lifecycle rules. Different attachments may be processed
concurrently when the service and providers support it.

The RPC boundary also needs to prevent an old, delayed `ADD` from recreating
resources after a newer `DEL`. For each mutating `ADD` or `DEL`, the runtime
persists an operation ID and monotonically increasing per-attachment revision
before sending the request. Retries reuse the ID, revision, and payload;
reusing an ID with different content is an error. The service rejects stale
revisions and serializes all operations for an attachment. `CHECK` is
observational and does not advance the journal revision. A revision cannot
stop a provider side effect already in progress, so `DEL` is complete only
after earlier work has finished or has been reconciled.

## Ownership and persistence

The runtime remains authoritative for desired attachments and persists the
configuration, identity, desired state, and results needed to retry lifecycle
operations. It retains an attachment's cleanup obligation until `DEL` has
succeeded. If setup failed before returning a result, the runtime still
persists enough configuration and identity to issue `DEL`.

The service journal records enough service-side operation state to recover
incomplete work and safely process subsequent `DEL`, `CHECK`, or `GC`
requests. It is not a replacement for the runtime's durable attachment
records, and the runtime and service do not share a database transaction.
Journal records should distinguish at least pending setup, setup complete,
pending deletion, and deleted/forgettable state. A pending operation after a
crash is an unknown outcome until service recovery or provider inspection
resolves it.

The service commits a pending-operation record before invoking a provider and
commits the result/state transition before reporting success. If it crashes
after a side effect but before recording completion, recovery must treat the
operation as unknown rather than assume it failed or succeeded.

The journal is behind a storage interface. A bbolt-backed implementation
should be available for services that need a local persistent journal, but
bbolt is not part of the wire protocol and service implementations may use
another backend.

Each service process owns its writable journal. It must not share a writable
bbolt database file with a runtime or another service process. The service
journal is also separate from containerd's metadata database. Journal records
support recovery but cannot atomically commit a transaction with an external
provider side effect.

The journal format needs versioning and defined behavior for migration,
corruption, and unavailable storage. A service must not report itself ready
until its journal has been opened and recovered according to its policy.
The journal should retain operation data for as long as needed for retries and
diagnostics; retention of completed-operation tombstones is an implementation
policy to specify.

The initial Go journal contract is in `networkservice/v2/journal`. Its bbolt
backend writes a versioned schema and stores operation request/result bytes.
It requires an absolute database path, opens new files with mode `0600`, and
rejects unknown schema versions. Initial records use `ADD_PENDING`, `READY`,
`DEL_PENDING`, and `DELETED` states. `Put` atomically validates operation
identity, revision ordering, and legal state transitions. Repeating an
identical record write is idempotent; stale revisions and conflicting
operation data are rejected. Provider calls remain outside the transaction.
Deleted records are retained as revision tombstones; compaction/retention
policy remains to be designed.

The CNI specification requires runtimes to persist the successful `ADD`
result for later `CHECK` and `DEL`. The existing libcni cache is an
implementation detail, not a shared database format or service protocol.
Implementations must not depend on libcni's on-disk cache layout.

Neither a bbolt transaction nor a runtime metadata transaction can atomically
commit a response and external provider side effects. Durable records make
recovery possible; they do not guarantee exactly-once execution.

## Network protocol

The protocol should expose CNI lifecycle operations along with version and
capability discovery and service status:

| Operation | Purpose |
| --- | --- |
| `ADD` | Configure one attachment and return its CNI result and optional typed device requirements. |
| `DEL` | Remove one attachment; the network namespace reference may be absent. |
| `CHECK` | Verify an existing attachment where supported by the negotiated CNI capability/version. |
| `GC` | Ask the service/provider to clean stale resources using a complete list of valid attachments. |
| `GetStatus` | Report service availability, capabilities, journal recovery, and readiness. |
| `GetAttachment` | Report journaled state/result for one attachment when resolving an unknown operation outcome. |

Requests identify the runtime and attachment, carry the network configuration
and runtime arguments, and include the namespace reference when available.
Results carry the CNI result data needed by the runtime, including interfaces,
addresses, routes, and DNS where applicable. A service result may also include
typed device requirements; those requirements are inputs to runtime policy,
not authorization to expose a device.

The initial transport proposal is local gRPC over a Unix-domain socket, with
version and capability negotiation. RPC names and field encodings remain
illustrative until CNI maintainers agree on API ownership. Errors must
distinguish malformed requests, unsupported versions/capabilities, service
unavailability, and operation failures. Missing, stale, or failed status
responses are not ready. A `NOT_FOUND` response from `GetAttachment` means the
service has no journal record; it does not prove that a provider side effect
never occurred. The runtime still uses CNI cleanup semantics for unknown
`ADD` outcomes.

The protocol should carry network configuration in a stable, language-neutral
form and preserve the CNI version/result conversion contract. Provider-specific
configuration may be opaque, but its format must be identified. Configuration
and attachment identity must remain stable from `ADD` through `DEL`.

The initial Go implementation places the protobuf and generated gRPC client
and server contracts in `networkservice/v2`. Its `Dial` helper connects to an
absolute Unix-domain socket path. Service implementations supply the provider
and implement the generated server interface. Regenerate the bindings with
`go generate ./networkservice/v2` after installing `protoc`,
`protoc-gen-go`, and `protoc-gen-go-grpc`.

The package also provides a runtime-facing `Client`, constructed with
`NewClient`, with typed `Add`, `Del`, `Check`, `GC`, `GetStatus`,
`GetCapabilities`, and `GetAttachment` methods. Callers provide contexts,
stable operation IDs and revisions, and persist the original request and
cleanup obligation; the client neither retries RPCs nor persists lifecycle
state. `NewClient` connects lazily, so callers must check `GetStatus` before
relying on readiness. A not-ready status is returned as data, while RPC errors
are wrapped with their original gRPC status preserved.

The client translates protobuf results into Go values, parsing addresses and
routes as `netip` types and preserving device targets. This is not yet a
lossless conversion to the existing CNI `types.Result`: the illustrative
protocol omits some CNI result fields, including interface sandbox and PCI
metadata. The protocol and a complete conversion need to be resolved before
an integration can rely on CNI result compatibility.

For `GC`, callers must explicitly provide a complete inventory; a nil slice is
rejected while an explicitly empty slice represents no valid attachments. The
caller is responsible for serializing lifecycle operations and GC as required
by the CNI contract.

### Illustrative protobuf

The following is a shape sketch, not a finalized API or compatibility
commitment. In particular, the encoding of configuration and results needs
review:

```proto
syntax = "proto3";

package cni.network.v2;

service NetworkService {
  rpc GetCapabilities(GetCapabilitiesRequest) returns (GetCapabilitiesResponse);
  rpc GetStatus(StatusRequest) returns (StatusResponse);
  rpc Add(AddRequest) returns (AddResponse);
  rpc Del(DelRequest) returns (DelResponse);
  rpc Check(CheckRequest) returns (CheckResponse);
  rpc GC(GCRequest) returns (GCResponse);
  rpc GetAttachment(GetAttachmentRequest) returns (GetAttachmentResponse);
}

message GetCapabilitiesRequest {}
message GetCapabilitiesResponse {
  repeated string supported_versions = 1;
  repeated string capabilities = 2;
}

message StatusRequest {
  string runtime_id = 1;
}
message StatusResponse {
  bool ready = 1;
  string reason = 2;
  string message = 3;
}

message Attachment {
  string runtime_id = 1;
  string container_id = 2;
  string interface_name = 3;
}

message Operation {
  Attachment attachment = 1;
  // Stable across retries of the same operation.
  string operation_id = 2;
  // Monotonically increasing per attachment.
  uint64 revision = 3;
}

message Sandbox {
  string id = 1;
  string name = 2;
  string namespace = 3;
  string uid = 4;
  string network_namespace_path = 5;
  map<string, string> labels = 6;
  map<string, string> annotations = 7;
  DNSConfig dns = 8;
  repeated PortMapping port_mappings = 9;
  Bandwidth bandwidth = 10;
  string cgroup_parent = 11;
}

message PortMapping {
  string host_ip = 1;
  uint32 host_port = 2;
  uint32 container_port = 3;
  PortProtocol protocol = 4;
}
enum PortProtocol {
  PORT_PROTOCOL_UNSPECIFIED = 0;
  PORT_PROTOCOL_TCP = 1;
  PORT_PROTOCOL_UDP = 2;
  PORT_PROTOCOL_SCTP = 3;
}

message Bandwidth {
  uint64 ingress_bits_per_second = 1;
  uint64 egress_bits_per_second = 2;
}

message NetworkConfig {
  string cni_version = 1;
  string network_name = 2;
  string config_type = 3;
  bytes config = 4;
}

message RuntimeConfig {
  map<string, string> cni_args = 1;
  map<string, bytes> capability_args = 2;
}

message AddRequest {
  Operation operation = 1;
  Sandbox sandbox = 2;
  NetworkConfig network = 3;
  RuntimeConfig runtime = 4;
}
message AddResponse {
  NetworkResult result = 1;
}

message DelRequest {
  Operation operation = 1;
  // Empty when the network namespace no longer exists.
  string network_namespace_path = 2;
  // May be empty when ADD failed before producing a result.
  NetworkResult previous_result = 3;
  Sandbox sandbox = 4;
  NetworkConfig network = 5;
  RuntimeConfig runtime = 6;
}
message DelResponse {}

message CheckRequest {
  Attachment attachment = 1;
  Sandbox sandbox = 2;
  NetworkConfig network = 3;
  RuntimeConfig runtime = 4;
  NetworkResult previous_result = 5;
}
message CheckResponse {}

message GCRequest {
  string runtime_id = 1;
  repeated ValidAttachment valid_attachments = 2;
}
message ValidAttachment {
  Attachment attachment = 1;
  NetworkConfig network = 2;
  RuntimeConfig runtime = 3;
}
message GCResponse {}

message GetAttachmentRequest {
  Attachment attachment = 1;
}
message GetAttachmentResponse {
  AttachmentState state = 1;
  uint64 revision = 2;
  NetworkResult result = 3;
  string reason = 4;
}
enum AttachmentState {
  ATTACHMENT_STATE_UNSPECIFIED = 0;
  ATTACHMENT_STATE_ADD_PENDING = 1;
  ATTACHMENT_STATE_READY = 2;
  ATTACHMENT_STATE_DEL_PENDING = 3;
  ATTACHMENT_STATE_DELETED = 4;
  ATTACHMENT_STATE_UNKNOWN = 5;
}

message NetworkResult {
  repeated NetworkInterface interfaces = 1;
  repeated IPAddress addresses = 2;
  repeated Route routes = 3;
  DNSConfig dns = 4;
  repeated DeviceRequirement devices = 5;
}
message NetworkInterface {
  string name = 1;
  string mac_address = 2;
  uint32 mtu = 3;
}
message IPAddress {
  string interface_name = 1;
  string cidr = 2;
  string gateway = 3;
}
message Route {
  string destination_cidr = 1;
  string gateway = 2;
  string interface_name = 3;
}
message DNSConfig {
  repeated string servers = 1;
  repeated string search_domains = 2;
  repeated string options = 3;
}

message DeviceRequirement {
  repeated string cdi_devices = 1;
  oneof target {
    ContainerNames container_names = 2;
    bool all_containers = 3;
  }
}
message ContainerNames {
  repeated string names = 1;
}
```

`GC` must receive a complete inventory for the relevant scope; a partial or
interrupted request must not be interpreted as permission to delete omitted
attachments. Whether this operation belongs in the runtime protocol or should
remain internal to service/provider recovery is an open question. CNI's
versioned result representation and the protobuf result above must have a
defined, tested conversion contract.

## Sandbox setup

For a sandbox requiring a pod network:

1. The runtime creates a sandbox record and network namespace.
2. It persists intent and configuration for each requested attachment.
3. It invokes `ADD` and waits for each required attachment to succeed.
4. It validates and persists the result, including primary/additional IPs and
   any applicable device requirements.
5. Only then may sandbox creation complete successfully.

If setup fails, times out, or returns invalid data, the runtime returns an
error and initiates `DEL`. The cleanup obligation remains durable even when
setup returned no result, because the service/provider may have allocated
resources before the error or timeout.

For explicitly network-isolated sandboxes, the runtime skips provider setup
and performs required local namespace initialization. Host-network sandboxes
are distinct and have no pod network namespace to configure. An unavailable
service or absent configuration must never silently convert a networked
sandbox into an isolated sandbox.

For multiple attachments, the runtime coordinates ordering, identity, partial
failure, rollback, and IP selection. Serial setup is acceptable initially.
The runtime must define which attachment's result supplies the primary pod IP
and how additional IPs are reported.

## Sandbox teardown

The runtime stops workload containers and the sandbox, then records `DEL`
intent and requests network cleanup. Stopping workloads must not depend on the
network service being available. When possible, it requests `DEL` before
removing the network namespace; the service must also support `DEL` when the
namespace has already disappeared. The runtime owns namespace removal.

Attachments are deleted individually. If a service internally executes a CNI
plugin chain for an attachment, it executes that chain in reverse order for
`DEL`; attachment ordering across networks is runtime policy. A failed
deletion remains recorded by the runtime and is retried; the service must not
report success until cleanup is complete. Repeated deletion is supported
according to CNI semantics. Sandbox removal must not discard the final
cleanup record while `DEL` remains unresolved.

## Recovery and readiness

On service or runtime restart:

1. The service opens and recovers its journal. It does not report ready while
   required journal recovery is incomplete or unresolved.
2. The runtime recovers sandbox and attachment records, including pending
   cleanup and results needed for `CHECK`/`DEL`.
3. The runtime verifies active attachment state where supported, and retries
   pending `DEL` operations. A lost setup response is not treated as proof
   that setup did not happen.
4. The runtime reports network readiness only after the configured service
   and recovery conditions hold.

The baseline uses durable per-attachment state and CNI lifecycle operations;
it does not require session fencing or a whole-runtime snapshot protocol. If
per-attachment checks and service journal recovery cannot safely handle
reconnect/restart cases, define the smallest additional reconciliation
operation needed.

After a node reboot, a persisted namespace path may no longer be valid.
Recovery must check the actual sandbox and namespace state rather than
recreating networking for a presumed-live sandbox solely from old metadata.
Unresolvable inconsistencies remain visible and block the affected operation;
the effect on node-wide readiness must be specified.

`NetworkReady` is a service/recovery signal, not traffic enforcement. Existing
workloads may continue to have network access when the service is down.
Fail-closed behavior for already-running workloads requires a separate
enforcement design.

## Device requirements and container creation

Some attachments require container-level device access, such as RDMA devices.
The network result may return typed CDI device references and the intended
container targets. The runtime validates the requested targets and CDI
references against its own allocation/authorization policy before injection.
A provider response alone is not authorization to expose a device to an
arbitrary container.

Container creation applies authorized requirements through CDI, potentially
with NRI. A missing or unresolved required device must fail container
creation. Persisted CDI references are not CDI definitions; if a service
generates CDI specification files, it must own their lifecycle and regenerate
volatile files after restart. Shared files must be updated and removed safely.

The design must define how multiple attachments' device requirements
interact, how Kubernetes allocation/scheduling participates, and whether a
required NRI plugin gates container creation. NRI teardown notifications are
not a substitute for durable network `DEL`.

The target must be explicit. `all_containers` is valid only when explicitly
true; an unset target or false value must not expand eligibility. The runtime
validates target names against containers belonging to the sandbox and
authorized allocation policy.

## Runtime API impact

The baseline does not require a CRI API or protobuf change. A containerd
integration would:

- invoke network `ADD` before completing `RunPodSandbox` and fail if required
  setup fails;
- coordinate durable `DEL` cleanup with `StopPodSandbox` and removal;
- retain sandbox/attachment metadata when cleanup fails so deletion can be
  retried after restart;
- report the existing `NetworkReady` condition from service and recovery
  state;
- populate existing primary and additional pod IP status fields; and
- preserve support for explicitly isolated sandboxes and advertise any
  required runtime feature support.

This assumes attachment selection can be supplied by runtime or service
configuration, or another existing integration. CRI's single node-wide
`NetworkReady` condition does not expose typed per-provider readiness, and
existing network status does not describe full per-attachment topology.
Typed per-pod attachment requests or richer standardized status could require
CRI and possibly Kubernetes API changes.

Pod annotations are available to runtimes, but CRI says they generally should
not influence runtime behavior and recommends typed fields where possible.
They must be preserved unmodified and are not assumed to be a standardized or
trusted attachment-selection API in this proposal.

## Compatibility, security, and rollout

- Keep the existing executable CNI backend as the default until an explicit
  migration decision; enable the service separately.
- Identify which backend owns each existing attachment. Never send a legacy
  attachment to a different backend during cleanup without a migration
  contract.
- Define upgrade, rollback, coexistence, and cleanup behavior before enabling
  the service on existing nodes.
- Negotiate protocol versions and capabilities; version persistent journal
  records.
- Keep protocol and journal versioning independent from CNI specification
  versions unless maintainers choose to couple them.
- Restrict the local socket, journal, and CDI files to trusted components.
  Network providers and device injection have privileged host effects.
- Authenticate/authorize service clients; a `runtime_id` in a request is an
  identifier, not authorization.
- Coordinate protocol scope and API review with CNI and containerd
  maintainers. Containerd's scope places network interface management outside
  its core scope.

## Alternatives

1. **CNI executable-to-service adapter:** lets runtimes reuse existing
   executable integrations but does not by itself define service journal,
   restart readiness, or runtime cleanup behavior.
2. **Containerd-owned journal:** keeps intent close to sandbox state but is
   runtime-specific and cannot atomically commit provider side effects. It may
   coexist with a service journal only with explicit ownership.
3. **NRI-only integration:** useful for container adjustments, but not a
   replacement for durable network lifecycle cleanup.
4. **Continue using executable CNI only:** avoids a new protocol but does not
   provide a shared service boundary for runtimes that need one.

## Validation

- Verify `ADD` results are persisted and reused for `CHECK` and `DEL`.
- Verify `DEL` is attempted after partial or failed `ADD`, and is safe to
  repeat.
- Verify cleanup works when the network namespace no longer exists.
- Test journal locking, corruption, disk-full behavior, schema upgrades, and
  recovery.
- Verify `GC` behavior for stale resources without treating it as successful
  per-attachment teardown.
- Verify that the existing executable CNI path remains unchanged.
- Exercise isolated, host-network, single-attachment, and multi-attachment
  sandboxes in a runtime integration.
- Inject failures before and after each journal commit and provider side
  effect, including lost responses and concurrent setup/teardown.
- Restart the service, runtime, and node during each lifecycle phase.
- Verify readiness, fail-closed setup, CDI regeneration, missing devices, and
  NRI unavailability.
- Test upgrades, rollback, and coexistence with legacy CNI-managed sandboxes.

## Open questions

1. Is this a new CNI protocol, a new CNI specification version, or a parallel
   interface maintained by the CNI project?
2. Is local gRPC over a Unix socket the required transport and security
   boundary?
3. Should the initial journal abstraction and bbolt backend remain in
   `networkservice/v2/journal`, and which additional backends are needed?
4. What exact CNI configuration, runtime arguments, and result representation
   cross the service boundary?
5. How does the protocol express runtime and provider capabilities while
   preserving CNI version conversion?
6. What readiness conditions are service-local, attachment-specific, and
   node-wide?
7. Is per-attachment `CHECK` plus service journal recovery sufficient after
   reconnect, or is a runtime inventory/reconciliation RPC required?
8. Does `GC` belong in the runtime protocol, and what inventory/ownership
   rules prevent deleting another runtime's attachments?
9. Which containers may receive device requirements, and how do Kubernetes
   allocation and scheduling participate?
10. Which conformance tests can be defined without prescribing a service or
    provider implementation?
