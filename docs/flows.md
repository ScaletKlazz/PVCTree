# PVC access and file operations

[简体中文](flows.zh-CN.md) · [README](../README.md)

These diagrams follow a request through a real gateway. Mount selection describes Kubernetes mode. In local mode, the gateway uses a configured Agent; the UI mock does not use either backend.

<a name="data-flow"></a>

## Where the data goes

```mermaid
flowchart LR
    B["Browser"] -->|Upload bytes| G["Gateway"]
    G -->|Upload stream| A["Serving Agent"]
    A -->|Write file| V[("PVC filesystem")]
    V -->|Read file| A
    A -->|Requested byte range| G
    G -->|Download stream| B
    A -.->|Directory entries| I["Directory index in gateway RAM"]
    I -.->|Page or search hits| G
```

Only the PVC holds the files. The gateway also keeps confirmed upload part numbers and job progress in memory. Restarting it loses those records; completed writes remain on the PVC. Cross-Agent copies take a different path, shown under [background jobs](#jobs).

<a name="access"></a>

## Open a PVC and inspect its consumers

```mermaid
flowchart TD
    T["Present access token"] --> L["List PVCs visible under the user's read grants"]
    L --> O["Select a PVC and operation"]
    O --> P{"Grant and PVC policy allow it?"}
    P -->|No| D["Return an error before file access"]
    P -->|Yes| Q{"What is requested?"}
    Q -->|Consumers| K["Read Kubernetes workload and mount metadata"]
    K --> R["Return workloads, Pods and mount paths"]
    Q -->|File operation| F["Use the directory index or a live Agent"]
```

PVC policy can narrow a user's grant. A write also requires a writable volume. Looking up consumers does not start an Agent or hold an existing mount open. [Request authorization](../internal/gateway/server.go) · [Consumer lookup](../internal/gateway/consumers.go)

<a name="browse"></a>

## Browse, search and refresh a directory

```mermaid
flowchart TD
    Q["Open a directory"] --> M{"First-page consistency"}
    M -->|index-only| I["Return cached entries or IndexMiss"]
    M -->|prefer-index| H{"Directory indexed?"}
    H -->|Yes| P["Return a page and a cursor if more entries exist"]
    H -->|No| S["Request a live directory scan"]
    M -->|live| S
    S -->|Agent available| U["Index the entries"] --> P
    S -->|Mount not ready| W["WaitingForMount"]
    F["Explicit refresh"] --> S
    N["Search by name"] --> X["Search indexed entries and return coverage"]
```

An index miss does not mean the directory is empty. A valid continuation cursor reads the indexed listing; it does not repeat the live scan for every page. An unbound PVC cannot be scanned, and browsing does not bind it. [Listing and search](../internal/gateway/files.go) · [Index query](../internal/indexer/indexer.go)

<a name="mount"></a>

## Select a mount and hand off a temporary Agent

```mermaid
flowchart TD
    E["PVC, PV, Pod or node mount report changes"] --> C["Coordinator reconciles the PVC"]
    C --> B{"Bound filesystem PVC with read access?"}
    B -->|No| N["No file route"]
    B -->|Yes| R{"Eligible workload mount reported?"}
    R -->|Yes| F["Fence the old route if one exists"]
    F -->|Safe to switch| A["Publish the Node Agent route at a new generation"]
    A --> D["Retire the old temporary Agent after drain or timeout"]
    R -->|No| T{"Demand and policy permit a temporary mount?"}
    T -->|Yes and safe| V["Start or reuse a per-PVC Agent"]
    T -->|No or busy| W["Remain unavailable or wait for the workload"]
```

For a single-node volume, a workload may need the temporary mount released before its own mount can appear. A live workload holding a `ReadWriteOncePod` volume is not reused. If an old Agent cannot be fenced and may still serve requests, the new route is not published. [Coordinator](../internal/coordinator/coordinator.go) · [Route leases](../internal/coordinator/lease.go)

<a name="upload"></a>

## Upload and resume a file

```mermaid
sequenceDiagram
    participant B as Browser
    participant G as Gateway
    participant A as Agent
    B->>G: Create an upload for path and size
    G-->>B: Session ID and part size
    loop Each missing part
        B->>G: Part number, bytes and SHA-256
        G->>A: Stream to the part offset on the PVC
        A-->>G: Confirm length and hash
        G-->>B: Mark part received
    end
    B->>G: Complete the upload
    G->>A: Finalize the file once all parts are present
    A-->>G: File entry and whole-file SHA-256
    G-->>B: Update index and return result
```

To resume, query the existing session and send only missing parts. Before completion the bytes are in `.pvcgw-uploads/` on the PVC. Small files that fit in one part can use one request without creating a session. [Session and forwarding](../internal/gateway/upload.go) · [Writes and verification](../internal/agent/upload.go)

<a name="download"></a>

## Download across a route change

```mermaid
sequenceDiagram
    participant B as Browser
    participant G as Gateway
    participant A as Current Agent
    B->>G: Request a signed link for a file
    G-->>B: URL and expiry
    B->>G: Open URL
    G->>G: Verify signature, expiry and current read grant
    loop Until the requested bytes are delivered
        G->>A: Resolve route, acquire lease, request byte range
        A-->>G: Bytes and file identity (ETag)
        G-->>B: Stream bytes and track delivered offset
    end
```

The browser receives one response. The gateway can retry from the first undelivered byte using a fresh route. It checks the known ETag on subsequent requests so it does not join pieces from different file versions. [Signed links and range requests](../internal/gateway/download.go)

<a name="jobs"></a>

## Copy, move and change permissions

```mermaid
flowchart TD
    J["Submit operation"] --> K{"Operation"}
    K -->|Copy or move| G["Check source grant and destination write grant"]
    G --> R{"Same PVC or same Agent?"}
    R -->|Yes| L["One Agent performs the transfer"]
    R -->|No| P["Destination Agent pulls file bytes from source Agent"]
    P --> M["On move, gateway requests source removal after transfer"]
    K -->|Recursive chmod| C["Agent walks paths and applies permissions"]
    L --> U["Gateway records job progress"]
    M --> U
    C --> U
    U --> B["Client polls status or requests cancellation"]
```

A copy needs source read access; a move needs source write access. Cross-Agent moves proceed file by file, not as an atomic directory operation. Nonrecursive permission changes return directly. Creating a directory, renaming or deleting a path also runs synchronously; the gateway updates the index after the Agent succeeds. [Jobs and transfer routing](../internal/gateway/jobs.go) · [Direct file operations](../internal/gateway/files.go)
