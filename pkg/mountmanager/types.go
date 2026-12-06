package mountmanager

// MountRequest contains all information needed to start a weed mount process.
type MountRequest struct {
	VolumeID    string   `json:"volumeId"`
	TargetPath  string   `json:"targetPath"`
	CacheDir    string   `json:"cacheDir"`
	MountArgs   []string `json:"mountArgs"`
	LocalSocket string   `json:"localSocket"`
}

// MountResponse is returned after a successful mount request.
type MountResponse struct {
	LocalSocket string `json:"localSocket"`
}

// UnmountRequest contains the information needed to stop a weed mount process.
type UnmountRequest struct {
	VolumeID string `json:"volumeId"`
	// TargetPath names the mount to stop. Without it the volume's only
	// mount is stopped; a volume mounted at several targets needs it.
	TargetPath string `json:"targetPath,omitempty"`
}

// UnmountResponse is the response of a successful unmount request.
type UnmountResponse struct{}

// MountedRequest asks whether the service holds a mount of a volume at a
// target.
type MountedRequest struct {
	VolumeID   string `json:"volumeId"`
	TargetPath string `json:"targetPath"`
}

// MountedResponse tells whether the service runs a weed mount process for
// the volume at the target.
type MountedResponse struct {
	Mounted bool `json:"mounted"`
	// TakingOver is set while a weed mount process of the service is still
	// taking the mount at the target over (Mounted is false then): the
	// target is not the service's yet, and not free either.
	TakingOver bool `json:"takingOver,omitempty"`
}

// ListRequest asks for the mounts the service holds.
type ListRequest struct{}

// ListedMount is a mount that the service runs a weed mount process for.
type ListedMount struct {
	VolumeID   string `json:"volumeId"`
	TargetPath string `json:"targetPath"`
	// WeedBinary is the file that the weed mount process of the mount runs:
	// the resolved path, after symlinks. Once that process has exited, it is
	// the file of its successor while the successor lives, whether or not the
	// successor serves the mount yet.
	WeedBinary string `json:"weedBinary,omitempty"`
	// Replacing is set while a weed mount process of another binary is
	// taking the mount over.
	Replacing bool `json:"replacing,omitempty"`
}

// ListResponse lists the mounts the service holds.
type ListResponse struct {
	Mounts []ListedMount `json:"mounts"`
	// WeedBinary is the file that a new weed mount process would run now.
	// It is empty when the weed binary cannot be found.
	WeedBinary string `json:"weedBinary,omitempty"`
}

// ErrorResponse is returned when the mount service encounters a failure.
type ErrorResponse struct {
	Error string `json:"error"`
}

const (
	// DefaultWeedBinary is the default executable name used to spawn weed mount processes.
	DefaultWeedBinary = "weed"
)
