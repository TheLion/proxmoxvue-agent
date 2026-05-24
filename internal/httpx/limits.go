// Package httpx — shared HTTP utilities for the agent.
package httpx

// MaxBodyBytesMetadata bounds response bodies for endpoints that return
// small metadata (auth-tokens, pending-command lists, version-info). 2MB
// is comfortably above any healthy payload and well below the OOM-cliff
// on small Proxmox hosts (I5).
const MaxBodyBytesMetadata int64 = 2 * 1024 * 1024

// MaxBodyBytesPayload bounds response bodies for endpoints that may
// return larger payloads (cluster/resources snapshots, log dumps). 16MB.
const MaxBodyBytesPayload int64 = 16 * 1024 * 1024
