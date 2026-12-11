# PVC access and file operations

[简体中文](flows.zh-CN.md) · [README](../README.md)

These diagrams follow a request through a real gateway. Mount selection describes Kubernetes mode. In local mode, the gateway uses a configured Agent; the UI mock does not use either backend.

[Editable diagram sources](diagrams/en)

<a name="data-flow"></a>

## Where the data goes

![Where the data goes](diagrams/en/data-flow.png)

Only the PVC holds the files. The gateway also keeps confirmed upload part numbers and job progress in memory. Restarting it loses those records; completed writes remain on the PVC. Cross-Agent copies take a different path, shown under [background jobs](#jobs).

<a name="access"></a>

## Open a PVC and inspect its consumers

![Open a PVC and inspect its consumers](diagrams/en/access.png)

PVC policy can narrow a user's grant. A write also requires a writable volume. Looking up consumers does not start an Agent or hold an existing mount open. [Request authorization](../internal/gateway/server.go) · [Consumer lookup](../internal/gateway/consumers.go)

<a name="browse"></a>

## Browse, search and refresh a directory

![Browse, search and refresh a directory](diagrams/en/browse.png)

An index miss does not mean the directory is empty. A valid continuation cursor reads the indexed listing; it does not repeat the live scan for every page. An unbound PVC cannot be scanned, and browsing does not bind it. [Listing and search](../internal/gateway/files.go) · [Index query](../internal/indexer/indexer.go)

<a name="mount"></a>

## Select a mount and hand off a temporary Agent

![Select a mount and hand off a temporary Agent](diagrams/en/mount.png)

For a single-node volume, a workload may need the temporary mount released before its own mount can appear. A live workload holding a `ReadWriteOncePod` volume is not reused. If an old Agent cannot be fenced and may still serve requests, the new route is not published. [Coordinator](../internal/coordinator/coordinator.go) · [Route leases](../internal/coordinator/lease.go)

Before publishing, the coordinator reads authenticated generation high-water marks from the participating Agents, advances beyond them, and fences both endpoints. A gateway restart therefore does not reset a surviving Agent to generation 1. All transfer write endpoints use the same fencing and cancellation guard; a cross-volume copy or move is registered against both volumes for release.

<a name="upload"></a>

## Upload and resume a file

![Upload and resume a file](diagrams/en/upload.png)

To resume, query the existing session and send only missing parts. Before completion the bytes are in `.pvcgw-uploads/` on the PVC. Small files that fit in one part can use one request without creating a session. [Session and forwarding](../internal/gateway/upload.go) · [Writes and verification](../internal/agent/upload.go)

Different parts remain parallel, but overlapping retries of one part return `429`; completion cannot race an active part. Each Agent stages and verifies a part before touching the shared upload. After a confirmed or ambiguous attempt, retries must retain the same SHA-256; changed content needs a new session. Status uses a per-session snapshot and sorts outside its lock, without holding the upload registry lock. Staging adds temporary disk I/O, not a part-sized gateway memory buffer.

<a name="download"></a>

## Download across a route change

![Download across a route change](diagrams/en/download.png)

The browser receives one response. The gateway can retry from the first undelivered byte using a fresh route. It checks the known ETag on subsequent requests so it does not join pieces from different file versions. [Signed links and range requests](../internal/gateway/download.go)

<a name="jobs"></a>

## Copy, move and change permissions

![Copy, move and change permissions](diagrams/en/jobs.png)

A copy needs source read access; a move needs source write access. Cross-Agent moves proceed file by file, not as an atomic directory operation. Nonrecursive permission changes return directly. Creating a directory, renaming or deleting a path also runs synchronously; the gateway updates the index after the Agent succeeds. [Jobs and transfer routing](../internal/gateway/jobs.go) · [Direct file operations](../internal/gateway/files.go)

Running jobs recheck current user grants, PVC policy and PV identity before operations and progress reads. A one-second watchdog also cancels silent in-flight requests after a denial becomes visible to the gateway; completed changes are not rolled back. Source deletion is checked again before a move removes a file. For a cross-Agent file move with `skip`, an existing destination is sufficient: keep the destination and delete the source. A failed checksum read is an error and cannot authorize source deletion.

Cross-Agent file pulls use a source-file-scoped read lease, valid for 60 seconds and renewed by the gateway every 20 seconds while the job remains authorized. This removes the fixed one-minute total transfer limit without issuing a long-lived volume-wide bearer token. File bytes still flow directly between Agents. Lease renewal failure cancels the pull; completion or cancellation revokes the lease. [Source lease](../internal/agent/read_lease.go) · [Renewal](../internal/gateway/read_lease.go)

These internal protocol changes require matching Gateway and Agent versions. Upgrade Node Agents and existing per-PVC Agents as well as the Gateway; older Agents lack generation discovery and read-lease endpoints, and are rejected rather than silently bypassing the safety checks.
