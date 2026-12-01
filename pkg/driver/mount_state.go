package driver

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
	"github.com/seaweedfs/seaweedfs/weed/glog"
	"k8s.io/mount-utils"
)

type mountState struct {
	VolumeID     string            `json:"volumeId"`
	StagingPath  string            `json:"stagingPath"`
	Context      map[string]string `json:"volumeContext"`
	ReadOnly     bool              `json:"readOnly"`
	PublishPaths map[string]bool   `json:"publishPaths,omitempty"`
	// MountEndpoint is the mount service that started the staging mount.
	// A record written before this field existed has none, and neither
	// has the record of a mount that was adopted without a record.
	MountEndpoint string `json:"mountEndpoint,omitempty"`
	// PodMounts lists the publish paths that are mounts of their own, each
	// with the mount service that started it.
	PodMounts map[string]string `json:"podMounts,omitempty"`
	// QuotaFailed lists the pod mounts that got no quota and could not be
	// stopped either. They are kept even before a publish succeeds.
	QuotaFailed []string `json:"quotaFailed,omitempty"`
	// DeadMountDevices lists the publish paths whose repair has not
	// finished, each with the device of the dead mount that the pod's
	// containers still show.
	DeadMountDevices map[string]string `json:"deadMountDevices,omitempty"`
	// BootID is the boot of the node the record was written in. No
	// container shows a dead mount of an earlier boot.
	BootID string `json:"bootID,omitempty"`
}

// bootIDFn returns the id of the node's current boot. Overridable in tests.
var bootIDFn = func() string {
	id, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(id))
}

func mountStateName(volumeID string) string {
	return fmt.Sprintf("%x.json", sha256.Sum256([]byte(volumeID)))
}

// saveMountState is called under the volume lock. An atomic rename lets a
// replacement node plugin read a complete record even if the old Pod exits
// while changing the mount.
func (ns *NodeServer) saveMountState(vol *Volume) error {
	err := ns.writeMountState(vol)
	// A volume whose state could not be written stays marked, and the
	// health monitor saves it again.
	vol.mountStateStale.Store(err != nil)
	return err
}

func (ns *NodeServer) writeMountState(vol *Volume) error {
	dir := ns.Driver.MountStateDir
	if dir == "" {
		return nil
	}
	state := mountState{
		VolumeID:      vol.VolumeId,
		StagingPath:   vol.StagedPath,
		Context:       vol.volContext,
		ReadOnly:      vol.readOnly,
		PublishPaths:  make(map[string]bool),
		MountEndpoint: vol.mountEndpoint,
		BootID:        bootIDFn(),
	}
	vol.publishPaths.Range(func(path, readOnly any) bool {
		state.PublishPaths[path.(string)] = readOnly.(bool)
		return true
	})
	vol.podMounts.Range(func(path, pm any) bool {
		if state.PodMounts == nil {
			state.PodMounts = make(map[string]string)
		}
		state.PodMounts[path.(string)] = pm.(*podMount).mountEndpoint
		if pm.(*podMount).quotaFailed {
			state.QuotaFailed = append(state.QuotaFailed, path.(string))
		}
		return true
	})

	vol.deadMountDevices.Range(func(path, device any) bool {
		if state.DeadMountDevices == nil {
			state.DeadMountDevices = make(map[string]string)
		}
		state.DeadMountDevices[path.(string)] = device.(string)
		return true
	})

	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".mount-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	encodeErr := json.NewEncoder(f).Encode(state)
	if err := errors.Join(encodeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, mountStateName(vol.VolumeId)))
}

// validRecordedEndpoint reports whether a record names no mount service, or
// one that a client can be built for.
func validRecordedEndpoint(endpoint string) bool {
	if endpoint == "" {
		return true
	}
	_, err := mountmanager.NewClient(endpoint)
	return err == nil
}

// validEndpoints reports whether that holds for the mount service of the
// staging mount and of every pod mount.
func (state *mountState) validEndpoints() bool {
	for _, endpoint := range state.PodMounts {
		if !validRecordedEndpoint(endpoint) {
			return false
		}
	}
	return validRecordedEndpoint(state.MountEndpoint)
}

// pathExists reports whether path is there, also as a dead mount.
func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil || mount.IsCorruptedMnt(err)
}

func (ns *NodeServer) removeMountState(volumeID string) error {
	if ns.Driver.MountStateDir == "" {
		return nil
	}
	err := os.Remove(filepath.Join(ns.Driver.MountStateDir, mountStateName(volumeID)))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// restoreMountState indexes the mount table once, without reading from FUSE.
// A dead but still attached mount must be tracked for the monitor to repair it.
func (ns *NodeServer) restoreMountState(listMounts func() (map[string]string, error)) error {
	dir := ns.Driver.MountStateDir
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	entries = slices.DeleteFunc(entries, func(entry os.DirEntry) bool {
		return !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".json")
	})
	if len(entries) == 0 {
		return nil
	}
	mounts, err := listMounts()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			glog.Warningf("mount state: cannot read %s: %v", entry.Name(), err)
			continue
		}
		var state mountState
		if err := json.Unmarshal(data, &state); err != nil || state.VolumeID == "" ||
			state.StagingPath == "" ||
			entry.Name() != mountStateName(state.VolumeID) || state.Context == nil ||
			!state.validEndpoints() {
			glog.Warningf("mount state: invalid record %s", entry.Name())
			continue
		}
		stagingPath := filepath.Clean(state.StagingPath)
		deadDevices := make(map[string]string)
		for target, device := range state.DeadMountDevices {
			if device != "" && state.BootID == bootIDFn() {
				deadDevices[filepath.Clean(target)] = device
			}
		}
		// A target keeps a dead or older FUSE bind when recovery failed
		// part way; tracking it lets the health monitor bind it again.
		published := make(map[string]bool)
		for target, readOnly := range state.PublishPaths {
			target = filepath.Clean(target)
			// The target of a repair that had not finished may have no
			// mount, and not even a directory: stopping a mount that gets
			// no quota removes it. Its pod's containers still show the
			// dead mount. Kubelet creates the directory that holds the
			// target with the pod's volume and removes it with the pod's
			// volume, so the pod is still there while that exists.
			if _, pending := deadDevices[target]; mounts[target] != "" || pending && pathExists(filepath.Dir(target)) {
				published[target] = readOnly
			}
		}
		quotaFailed := make(map[string]bool)
		for _, target := range state.QuotaFailed {
			if target = filepath.Clean(target); mounts[target] != "" {
				quotaFailed[target] = true
			}
		}
		if mounts[stagingPath] == "" && len(published) == 0 && len(quotaFailed) == 0 {
			// A journal may outlive a node reboot or an unstage. Never
			// recreate a staging mount from a record alone.
			continue
		}
		vol, err := ns.rebuildVolumeFromStaging(state.VolumeID, stagingPath, state.MountEndpoint)
		if err != nil {
			return err
		}
		vol.volContext = state.Context
		vol.readOnly = state.ReadOnly
		vol.stagingLost = mounts[stagingPath] == ""
		for target, readOnly := range published {
			vol.AddPublishPath(target, readOnly)
		}
		for target, device := range deadDevices {
			if _, ok := published[target]; ok {
				vol.deadMountDevices.Store(target, device)
			}
		}
		for target, mountEndpoint := range state.PodMounts {
			target = filepath.Clean(target)
			if _, ok := published[target]; !ok && !quotaFailed[target] {
				continue
			}
			unmounter, err := ns.existingMountUnmounter(state.VolumeID, target, mountEndpoint)
			if err != nil {
				return err
			}
			vol.podMounts.Store(target, &podMount{
				unmounter:     unmounter,
				mountEndpoint: mountEndpoint,
				localSocket:   GetLocalSocket(ns.Driver.volumeSocketDir, podMountName(state.VolumeID, target)),
				device:        mounts[target],
				quotaFailed:   quotaFailed[target],
			})
		}
		ns.volumes.Store(state.VolumeID, vol)
		glog.Infof("mount state: restored tracking for volume %s at %s", state.VolumeID, stagingPath)
	}
	return nil
}
