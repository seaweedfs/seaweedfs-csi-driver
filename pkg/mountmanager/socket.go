package mountmanager

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
)

// DefaultSocketDir is the default directory for volume sockets.
const DefaultSocketDir = "/var/lib/seaweedfs-mount"

// LocalSocketPath returns the unix socket path used to communicate with the weed mount process.
// The baseDir parameter should be the directory where sockets are stored (e.g., derived from mountEndpoint).
// Uses SHA256 hash (first 16 hex chars = 64 bits) to minimize collision risk.
func LocalSocketPath(baseDir, volumeID string) string {
	if baseDir == "" {
		baseDir = DefaultSocketDir
	}
	h := sha256.Sum256([]byte(volumeID))
	hashStr := hex.EncodeToString(h[:8]) // 16 hex chars = 64 bits
	return filepath.Join(baseDir, fmt.Sprintf("seaweedfs-mount-%s.sock", hashStr))
}

// HandoverSocketPath returns the unix socket on which a weed mount that
// listens on localSocket answers a new weed mount that wants to take its
// mount over. It is the local socket with ".handover.sock" for ".sock".
func HandoverSocketPath(localSocket string) string {
	return strings.TrimSuffix(localSocket, ".sock") + ".handover.sock"
}
