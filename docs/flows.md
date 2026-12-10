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

<a name="upload"></a>

## Upload and resume a file

![Upload and resume a file](diagrams/en/upload.png)

To resume, query the existing session and send only missing parts. Before completion the bytes are in `.pvcgw-uploads/` on the PVC. Small files that fit in one part can use one request without creating a session. [Session and forwarding](../internal/gateway/upload.go) · [Writes and verification](../internal/agent/upload.go)

<a name="download"></a>

## Download across a route change

![Download across a route change](diagrams/en/download.png)

The browser receives one response. The gateway can retry from the first undelivered byte using a fresh route. It checks the known ETag on subsequent requests so it does not join pieces from different file versions. [Signed links and range requests](../internal/gateway/download.go)

<a name="jobs"></a>

## Copy, move and change permissions

![Copy, move and change permissions](diagrams/en/jobs.png)

A copy needs source read access; a move needs source write access. Cross-Agent moves proceed file by file, not as an atomic directory operation. Nonrecursive permission changes return directly. Creating a directory, renaming or deleting a path also runs synchronously; the gateway updates the index after the Agent succeeds. [Jobs and transfer routing](../internal/gateway/jobs.go) · [Direct file operations](../internal/gateway/files.go)
