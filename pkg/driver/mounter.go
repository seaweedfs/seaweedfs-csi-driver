package driver

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/datalocality"
	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
	"github.com/seaweedfs/seaweedfs/weed/glog"
)

type Unmounter interface {
	Unmount() error
}

type Mounter interface {
	Mount(target string) (Unmounter, error)
	// MountForPod mounts the volume once more, at the publish target of a
	// single pod. The mount gets a local socket and a cache dir of its own,
	// so it can run next to the other mounts of the volume on the node.
	MountForPod(target string) (Unmounter, error)
}

// takeoverMounter is a Mounter that can also move a live mount of another
// mount service to the current one.
type takeoverMounter interface {
	Mounter
	// Takeover is Mount for a target that is a live mount of another mount
	// service: the weed mount of the current service takes it over.
	Takeover(target string) (Unmounter, error)
	// TakeoverForPod is MountForPod for the pod mount of another mount
	// service at target.
	TakeoverForPod(target string) (Unmounter, error)
}

var _ takeoverMounter = (*mountServiceMounter)(nil)

type mountServiceMounter struct {
	driver     *SeaweedFsDriver
	volumeID   string
	readOnly   bool
	volContext map[string]string
	client     *mountmanager.Client
}

type mountServiceUnmounter struct {
	client     *mountmanager.Client
	volumeID   string
	targetPath string
	// retired is set for a mount of a mount service other than the one
	// the node plugin now mounts through.
	retired bool
}

func newMounter(volumeID string, readOnly bool, driver *SeaweedFsDriver, volContext map[string]string) (Mounter, error) {
	client, err := mountmanager.NewClient(driver.mountEndpoint)
	if err != nil {
		return nil, err
	}

	contextCopy := make(map[string]string, len(volContext))
	for k, v := range volContext {
		contextCopy[k] = v
	}

	return &mountServiceMounter{
		driver:     driver,
		volumeID:   volumeID,
		readOnly:   readOnly,
		volContext: contextCopy,
		client:     client,
	}, nil
}

func (m *mountServiceMounter) Mount(target string) (Unmounter, error) {
	return m.mount(target, m.volumeID)
}

func (m *mountServiceMounter) MountForPod(target string) (Unmounter, error) {
	return m.mount(target, podMountName(m.volumeID, target))
}

// podMountName is what the local socket and the cache dir of a pod's own
// mount are named after. Those of the staging mount are named after the
// volume ID alone.
func podMountName(volumeID, target string) string {
	return volumeID + "\x00" + filepath.Clean(target)
}

func (m *mountServiceMounter) Takeover(target string) (Unmounter, error) {
	return m.takeover(target, m.volumeID)
}

func (m *mountServiceMounter) TakeoverForPod(target string) (Unmounter, error) {
	return m.takeover(target, podMountName(m.volumeID, target))
}

// mount asks the mount service for a mount of the volume at target. The
// mount's local socket and cache dir are named after name.
func (m *mountServiceMounter) mount(target, name string) (Unmounter, error) {
	req, err := m.mountRequest(target, name)
	if err != nil {
		return nil, err
	}
	if _, err = m.client.Mount(req); err != nil {
		return nil, err
	}
	return m.unmounter(target), nil
}

// takeover asks the mount service to take over the live mount at target,
// with the request that mount would send for a new mount of that name.
func (m *mountServiceMounter) takeover(target, name string) (Unmounter, error) {
	req, err := m.mountRequest(target, name)
	if err != nil {
		return nil, err
	}
	if _, err = m.client.Takeover(req); err != nil {
		return nil, err
	}
	return m.unmounter(target), nil
}

func (m *mountServiceMounter) unmounter(target string) Unmounter {
	return &mountServiceUnmounter{
		client:     m.client,
		volumeID:   m.volumeID,
		targetPath: target,
	}
}

// mountRequest builds the request for a mount of the volume at target. The
// mount's local socket and cache dir are named after name.
func (m *mountServiceMounter) mountRequest(target, name string) (*mountmanager.MountRequest, error) {
	if target == "" {
		return nil, fmt.Errorf("target path is required")
	}

	filers := make([]string, len(m.driver.filers))
	for i, address := range m.driver.filers {
		filers[i] = string(address)
	}

	cacheDir := GetCacheDir(m.driver.CacheDir, name)
	localSocket := GetLocalSocket(m.driver.volumeSocketDir, name)

	args, err := m.buildMountArgs(target, cacheDir, localSocket, filers)
	if err != nil {
		return nil, err
	}

	return &mountmanager.MountRequest{
		VolumeID:    m.volumeID,
		TargetPath:  target,
		CacheDir:    cacheDir,
		MountArgs:   args,
		LocalSocket: localSocket,
	}, nil
}

func (u *mountServiceUnmounter) Unmount() error {
	_, err := u.client.Unmount(&mountmanager.UnmountRequest{VolumeID: u.volumeID, TargetPath: u.targetPath})
	if err != nil && u.retired && isNotListening(err) {
		// A request to the current mount service is retried until the
		// service is back. A retired one that no longer listens may never
		// be, and it can stop nothing. The callers go on to check the mount
		// on the host, as they do after a mount service restart.
		glog.Warningf("the mount service that mounted volume %s at %s is gone: %v", u.volumeID, u.targetPath, err)
		return nil
	}
	return err
}

// isNotListening reports whether a mount service request failed because
// its socket is missing or nothing accepts connections on it.
func isNotListening(err error) bool {
	return errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)
}

func (m *mountServiceMounter) buildMountArgs(targetPath, cacheDir, localSocket string, filers []string) ([]string, error) {
	if err := ValidateMountArgs(m.driver.MountExtraArgs); err != nil {
		return nil, err
	}

	volumeContext := m.volContext
	if volumeContext == nil {
		volumeContext = map[string]string{}
	}

	var filerPath string
	if path.IsAbs(m.volumeID) {
		// path already resolved in controller and passed as volumeID
		filerPath = m.volumeID
	} else {
		// non-absolute-path volume ID, volume is either legacy or this is a static provision
		contextPath := volumeContext["path"]
		if contextPath == "" {
			// Backward-compatibility for legacy volume ID
			filerPath = path.Join("/buckets", m.volumeID)
		} else {
			// This is a static provision
			// Always use the context path parameter as filerPath
			filerPath = contextPath
		}
	}

	collection := volumeContext["collection"]
	if collection == "" {
		// Use path basename when collection is not set
		collection = path.Base(filerPath)
	}

	args := []string{
		"-logtostderr=true",
		"mount",
		"-dirAutoCreate=true",
		"-umask=000",
		fmt.Sprintf("-dir=%s", targetPath),
		fmt.Sprintf("-localSocket=%s", localSocket),
		fmt.Sprintf("-cacheDir=%s", cacheDir),
	}

	if m.readOnly {
		args = append(args, "-readOnly")
	}

	argsMap := map[string]string{
		"collection":         collection,
		"collectionQuotaMB":  initialCollectionQuotaMB(volumeContext[volumeCapacityKey]),
		"filer":              strings.Join(filers, ","),
		"filer.path":         filerPath,
		"cacheCapacityMB":    strconv.Itoa(m.driver.CacheCapacityMB),
		"cacheMetaTtlSec":    strconv.Itoa(m.driver.CacheMetaTtlSec),
		"concurrentReaders":  strconv.Itoa(m.driver.ConcurrentReaders),
		"concurrentWriters":  strconv.Itoa(m.driver.ConcurrentWriters),
		"map.uid":            m.driver.UidMap,
		"map.gid":            m.driver.GidMap,
		"disk":               "",
		"dataCenter":         "",
		"replication":        "",
		"ttl":                "",
		"chunkSizeLimitMB":   "",
		"volumeServerAccess": "",
		"readRetryTime":      "",
		// Per-volume mount tunables (overridable via volumeContext /
		// StorageClass parameters) for workload profiles that need
		// writeback semantics — e.g. regenerable dev workspaces.
		"writebackCache":       "",
		"metadataFlushSeconds": "",
		"dlm":                  "",
	}

	dataLocality := m.driver.DataLocality
	if contextLocality, ok := volumeContext["dataLocality"]; ok && contextLocality != "" {
		if dl, ok := datalocality.FromString(contextLocality); ok {
			dataLocality = dl
		} else {
			return nil, fmt.Errorf("invalid volumeContext dataLocality: %s", contextLocality)
		}
	}

	dataCenter := m.driver.DataCenter
	if contextDataCenter, ok := volumeContext["dataCenter"]; ok && contextDataCenter != "" {
		dataCenter = contextDataCenter
	}
	if err := CheckDataLocality(&dataLocality, &dataCenter); err != nil {
		return nil, err
	}

	switch dataLocality {
	case datalocality.Write_preferLocalDc:
		argsMap["dataCenter"] = dataCenter
	}

	parameterArgMap := map[string]string{
		"uidMap":   "map.uid",
		"gidMap":   "map.gid",
		"diskType": "disk",
	}

	ignoredArgs := map[string]struct{}{
		"collectionQuotaMB": {},
		"dataLocality":      {},
		"path":              {},
		"parentDir":         {},
		"volumeName":        {},
		volumeCapacityKey:   {},
	}

	for key, value := range volumeContext {
		if _, ignored := ignoredArgs[key]; ignored {
			continue
		}
		if mapped, ok := parameterArgMap[key]; ok {
			key = mapped
		}
		if _, ok := argsMap[key]; !ok {
			glog.Warningf("VolumeContext '%s' ignored", key)
			continue
		}
		if value != "" {
			argsMap[key] = value
		}
	}

	for key, value := range argsMap {
		if value == "" {
			continue
		}
		args = append(args, fmt.Sprintf("-%s=%s", key, value))
	}

	return append(args, m.driver.MountExtraArgs...), nil
}

func initialCollectionQuotaMB(capacityBytes string) string {
	capacity, err := strconv.ParseInt(capacityBytes, 10, 64)
	if err != nil || capacity <= 1 {
		return ""
	}

	const bytesPerMiB = int64(1024 * 1024)
	capacityMB := capacity / bytesPerMiB
	if capacity%bytesPerMiB != 0 {
		capacityMB++
	}
	return strconv.FormatInt(capacityMB, 10)
}

func ValidateMountArgs(args []string) error {
	for _, arg := range args {
		name, _, _ := strings.Cut(strings.TrimPrefix(arg, "-"), "=")
		if !strings.HasPrefix(arg, "-") || name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n") {
			return fmt.Errorf("invalid mount argument %q: use -name=value or boolean -name", arg)
		}
		switch name {
		case "dir", "dirAutoCreate", "localSocket", "cacheDir", "readOnly", "filer", "filer.path", "collection", "collectionQuotaMB":
			return fmt.Errorf("mount argument %q is managed by the CSI driver", name)
		}
	}
	return nil
}
