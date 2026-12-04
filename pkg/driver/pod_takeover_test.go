//go:build linux

package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
)

// takeoverService is a fake mount service that answers /mounted, /mount,
// /unmount and /takeover, and records the mount and takeover requests. A
// takeover that it accepts makes it hold the mount.
type takeoverService struct {
	endpoint string

	mu        sync.Mutex
	takeovers []mountmanager.MountRequest
	mounts    []mountmanager.MountRequest
	held      map[string]bool
	// refuse fails the takeovers; notFound answers 404 like an older service.
	refuse, notFound bool
}

func startTakeoverService(t *testing.T) *takeoverService {
	t.Helper()
	svc := &takeoverService{held: map[string]bool{}}
	svc.endpoint = serveMountService(t, func(w http.ResponseWriter, r *http.Request) {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		switch r.URL.Path {
		case "/mounted":
			var req mountmanager.MountedRequest
			json.NewDecoder(r.Body).Decode(&req)
			json.NewEncoder(w).Encode(mountmanager.MountedResponse{Mounted: svc.held[req.TargetPath]})
		case "/mount", "/takeover":
			var req mountmanager.MountRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.URL.Path == "/mount" {
				svc.mounts = append(svc.mounts, req)
			} else {
				if svc.notFound {
					http.NotFound(w, r)
					return
				}
				svc.takeovers = append(svc.takeovers, req)
				if svc.refuse {
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprint(w, `{"error":"weed mount exited: takeover refused"}`)
					return
				}
			}
			svc.held[req.TargetPath] = true
			json.NewEncoder(w).Encode(mountmanager.MountResponse{LocalSocket: req.LocalSocket})
		case "/unmount":
			fmt.Fprint(w, "{}")
		default:
			http.NotFound(w, r)
		}
	})
	return svc
}

func (s *takeoverService) takeoverTargets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var targets []string
	for _, req := range s.takeovers {
		targets = append(targets, req.TargetPath)
	}
	return targets
}

func (s *takeoverService) mountTargets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var targets []string
	for _, req := range s.mounts {
		targets = append(targets, req.TargetPath)
	}
	return targets
}

// takeoverNode returns a node plugin that mounts through svc, takes mounts
// over, and restored the volume that stagedThrough staged, with the given
// pod mounts. Its socket directory is short: a handover socket's path is
// long.
func takeoverNode(t *testing.T, svc *takeoverService, stateDir, stage string, binds ...string) *NodeServer {
	t.Helper()
	ns := restartNodeServer(t, stateDir, svc.endpoint, stage, &fakeMounter{}, binds...)
	dir, err := os.MkdirTemp("", "ho")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	ns.Driver.volumeSocketDir = dir
	ns.Driver.CacheDir = t.TempDir()
	ns.Driver.MountTakeover = true
	ns.mounterFactory = newMounter
	return ns
}

// answerHandover makes a handover socket of the old weed for the mount that
// is named after name.
func answerHandover(t *testing.T, ns *NodeServer, name string) {
	t.Helper()
	l, err := net.Listen("unix", mountmanager.HandoverSocketPath(GetLocalSocket(ns.Driver.volumeSocketDir, name)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
}

func stagedThroughOld(t *testing.T) (oldEndpoint, stage, stateDir string) {
	t.Helper()
	oldEndpoint, _ = startFakeMountService(t)
	stage, stateDir, _ = stagedThrough(t, oldEndpoint)
	return oldEndpoint, stage, stateDir
}

// A pod that is published while another service holds the staging mount
// finds it taken over, and binds it: no mount of its own.
func TestPublishTakesOverBeforePodMount(t *testing.T) {
	oldEndpoint, stage, stateDir := stagedThroughOld(t)
	svc := startTakeoverService(t)
	ns := takeoverNode(t, svc, stateDir, stage)
	answerHandover(t, ns, stagedVolumeID)
	binds := recordBinds(t, ns)

	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(context.Background(), publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := svc.takeoverTargets(); !slices.Equal(got, []string{stage}) {
		t.Fatalf("takeovers of %v, want the staging mount %s", got, stage)
	}
	if got := svc.mountTargets(); len(got) != 0 {
		t.Fatalf("mounts of %v, want none", got)
	}
	if !slices.Equal(*binds, []string{target}) {
		t.Fatalf("bound %v, want the staging mount at %s", *binds, target)
	}
	req := svc.takeovers[0]
	for _, arg := range []string{"-dir=" + stage, "-localSocket=" + GetLocalSocket(ns.Driver.volumeSocketDir, stagedVolumeID)} {
		if !slices.Contains(req.MountArgs, arg) {
			t.Errorf("the takeover request lacks %s: %v", arg, req.MountArgs)
		}
	}
	state := readMountState(t, stateDir)
	if state.MountEndpoint != svc.endpoint || state.MountEndpoint == oldEndpoint {
		t.Errorf("the staging mount is recorded for %q, want the current service %q", state.MountEndpoint, svc.endpoint)
	}
	if len(state.PodMounts) != 0 {
		t.Errorf("recorded pod mounts %v", state.PodMounts)
	}
	tracked, _ := ns.volumes.Load(stagedVolumeID)
	if tracked.(*Volume).mountEndpoint != svc.endpoint {
		t.Error("the volume still routes to the old service")
	}
}

// A takeover that the old weed refuses leaves the staging mount where it is,
// gives the pod a mount of its own as before, and backs the volume off.
func TestRefusedTakeoverFallsBackToPodMountAndBacksOff(t *testing.T) {
	oldEndpoint, stage, stateDir := stagedThroughOld(t)
	svc := startTakeoverService(t)
	svc.refuse = true // set before the service is used
	ns := takeoverNode(t, svc, stateDir, stage)
	answerHandover(t, ns, stagedVolumeID)
	// The staging mount is the old service's: the current service holds
	// only what it took over, and a refused takeover is none.
	ns.mountedFn = func(_, target string) (bool, error) { return false, nil }

	first := filepath.Join(t.TempDir(), "first")
	if _, err := ns.NodePublishVolume(context.Background(), publishRequest(stage, first)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := svc.takeoverTargets(); !slices.Equal(got, []string{stage}) {
		t.Fatalf("takeovers of %v, want one of %s", got, stage)
	}
	if got := svc.mountTargets(); !slices.Equal(got, []string{first}) {
		t.Fatalf("mounts of %v, want the pod mount at %s", got, first)
	}
	if got := readMountState(t, stateDir); got.MountEndpoint != oldEndpoint || got.PodMounts[first] != svc.endpoint {
		t.Errorf("recorded staging by %q and pod mounts %v, want staging by %s and a pod mount at %s", got.MountEndpoint, got.PodMounts, oldEndpoint, first)
	}
	if !ns.inTakeoverBackoff(stagedVolumeID) {
		t.Fatal("the volume is not in a backoff")
	}

	// No new attempt while the backoff lasts, by publish or by the loop.
	second := filepath.Join(t.TempDir(), "second")
	if _, err := ns.NodePublishVolume(context.Background(), publishRequest(stage, second)); err != nil {
		t.Fatalf("second publish: %v", err)
	}
	if held := ns.takeoverTick(); !held {
		t.Error("the loop reports that nothing is left held although the takeover was refused")
	}
	if got := svc.takeoverTargets(); len(got) != 1 {
		t.Errorf("takeovers of %v, want only the first", got)
	}

	// Once the backoff is over the volume is tried again.
	ns.takeoverBackoffs.Store(stagedVolumeID, time.Now().Add(-time.Second))
	ns.takeoverTick()
	if got := svc.takeoverTargets(); len(got) != 2 {
		t.Errorf("takeovers of %v, want a second attempt after the backoff", got)
	}
}

// The mount service that holds the staging mount predates takeovers: it would
// unmount the mount right after its weed handed it over, so none is asked for,
// the pod gets a mount of its own, and the volume is not backed off.
func TestNoTakeoverFromAServiceThatPredatesIt(t *testing.T) {
	old := startTakeoverService(t)
	old.notFound = true // set before the service is used
	stage, stateDir, _ := stagedThrough(t, old.endpoint)
	svc := startTakeoverService(t)
	ns := takeoverNode(t, svc, stateDir, stage)
	answerHandover(t, ns, stagedVolumeID)
	ns.mountedFn = func(_, target string) (bool, error) { return false, nil }

	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(context.Background(), publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := svc.takeoverTargets(); len(got) != 0 {
		t.Fatalf("takeovers of %v from a service that predates them", got)
	}
	if got := svc.mountTargets(); !slices.Equal(got, []string{target}) {
		t.Fatalf("mounts of %v, want the pod mount at %s", got, target)
	}
	if ns.inTakeoverBackoff(stagedVolumeID) {
		t.Error("the volume is in a backoff although no takeover was tried")
	}
}

// Without an answer on the handover socket the old weed has no handover, and
// a new weed mount would unmount the live mount: no takeover is asked for.
func TestNoTakeoverWhenTheOldWeedDoesNotAnswer(t *testing.T) {
	_, stage, stateDir := stagedThroughOld(t)
	svc := startTakeoverService(t)
	ns := takeoverNode(t, svc, stateDir, stage)
	ns.mountedFn = func(_, target string) (bool, error) { return false, nil }

	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(context.Background(), publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := svc.takeoverTargets(); len(got) != 0 {
		t.Fatalf("takeovers of %v although nothing answers on the handover socket", got)
	}
	if got := svc.mountTargets(); !slices.Equal(got, []string{target}) {
		t.Fatalf("mounts of %v, want the pod mount at %s", got, target)
	}
	if ns.inTakeoverBackoff(stagedVolumeID) {
		t.Error("a missing handover socket puts the volume in a backoff")
	}
	if held := ns.takeoverTick(); !held {
		t.Error("the loop reports the mount as moved although nothing could be done")
	}
}

// A mount service that does not know the request turns takeovers off.
func TestUnsupportedTakeoverTurnsTakeoversOff(t *testing.T) {
	_, stage, stateDir := stagedThroughOld(t)
	svc := startTakeoverService(t)
	svc.notFound = true
	ns := takeoverNode(t, svc, stateDir, stage)
	answerHandover(t, ns, stagedVolumeID)
	ns.mountedFn = func(_, target string) (bool, error) { return false, nil }

	for _, name := range []string{"a", "b"} {
		target := filepath.Join(t.TempDir(), name)
		if _, err := ns.NodePublishVolume(context.Background(), publishRequest(stage, target)); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	if !ns.takeoverUnsupported.Load() || ns.takeoverEnabled() {
		t.Fatal("takeovers are still on")
	}
	svc.mu.Lock()
	asked := len(svc.takeovers)
	svc.mu.Unlock()
	if asked != 0 { // the 404 is not recorded; a second request would be
		t.Fatalf("recorded %d takeovers", asked)
	}
	if ns.inTakeoverBackoff(stagedVolumeID) {
		t.Error("an unsupported takeover puts the volume in a backoff")
	}
	if got := len(svc.mountTargets()); got != 2 {
		t.Errorf("%d pod mounts, want 2", got)
	}
}

func TestTakeoversOffByFlag(t *testing.T) {
	_, stage, stateDir := stagedThroughOld(t)
	svc := startTakeoverService(t)
	ns := takeoverNode(t, svc, stateDir, stage)
	ns.Driver.MountTakeover = false
	answerHandover(t, ns, stagedVolumeID)
	ns.mountedFn = func(_, target string) (bool, error) { return false, nil }

	if _, err := ns.NodePublishVolume(context.Background(), publishRequest(stage, filepath.Join(t.TempDir(), "t"))); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := svc.takeoverTargets(); len(got) != 0 {
		t.Fatalf("takeovers of %v with --mountTakeover=false", got)
	}
}

// previousSetup stages the volume through an old service and publishes two
// pods through a middle one, so that a node plugin on a third service finds
// a staging mount held by the old service and two pod mounts held by the
// middle one, the first of them read-only.
func previousSetup(t *testing.T) (svc *takeoverService, ns *NodeServer, stage, ro, rw, stateDir string) {
	t.Helper()
	ctx := context.Background()
	_, stage, stateDir = stagedThroughOld(t)
	// The middle service has to answer: a takeover is only asked for a mount
	// whose service leaves it alone after its weed handed it over.
	middleEndpoint, _ := startFakeMountService(t)
	middle := restartNodeServer(t, stateDir, middleEndpoint, stage, &fakeMounter{})
	middle.mountedFn = func(string, string) (bool, error) { return false, nil }
	ro, rw = filepath.Join(t.TempDir(), "ro"), filepath.Join(t.TempDir(), "rw")
	roRequest := publishRequest(stage, ro)
	roRequest.Readonly = true
	if _, err := middle.NodePublishVolume(ctx, roRequest); err != nil {
		t.Fatalf("publish %s: %v", ro, err)
	}
	if _, err := middle.NodePublishVolume(ctx, publishRequest(stage, rw)); err != nil {
		t.Fatalf("publish %s: %v", rw, err)
	}

	svc = startTakeoverService(t)
	ns = takeoverNode(t, svc, stateDir, stage, ro, rw)
	ns.Driver.PreviousMountEndpoint = middleEndpoint
	// The old service holds the staging mount, the middle one the pods'.
	ns.mountedFn = func(_, target string) (bool, error) {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return svc.held[target], nil
	}
	answerHandover(t, ns, stagedVolumeID)
	answerHandover(t, ns, podMountName(stagedVolumeID, ro))
	answerHandover(t, ns, podMountName(stagedVolumeID, rw))
	ns.listMountsFn = honestPreviousService(ns)
	return svc, ns, stage, ro, rw, stateDir
}

// honestPreviousService answers the question for the mounts of a mount
// service with the pod mounts that the node plugin still records for it.
func honestPreviousService(ns *NodeServer) func(string) ([]mountmanager.ListedMount, error) {
	return func(endpoint string) ([]mountmanager.ListedMount, error) {
		var mounts []mountmanager.ListedMount
		tracked, _ := ns.volumes.Load(stagedVolumeID)
		tracked.(*Volume).podMounts.Range(func(target, pm any) bool {
			if pm.(*podMount).mountEndpoint == endpoint {
				mounts = append(mounts, mountmanager.ListedMount{VolumeID: stagedVolumeID, TargetPath: target.(string)})
			}
			return true
		})
		return mounts, nil
	}
}

// The line that the previous service holds nothing comes only from that
// service's own answer: a mount it holds that the node plugin has no record
// of, or a question it does not answer, keeps the line back.
func TestTakeoverLoopWaitsForThePreviousServiceToHoldNothing(t *testing.T) {
	_, ns, _, _, _, _ := previousSetup(t)
	var logged []string
	ns.takeoverLogf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	honest := honestPreviousService(ns)
	untracked := mountmanager.ListedMount{VolumeID: "unknown", TargetPath: "/var/lib/kubelet/plugins/x/globalmount"}
	answer := func(endpoint string) ([]mountmanager.ListedMount, error) {
		mounts, _ := honest(endpoint)
		return append(mounts, untracked), nil
	}
	ns.listMountsFn = answer

	idle := false
	for range 5 {
		idle = ns.takeoverStep(idle)
	}
	if idle || len(logged) != 0 {
		t.Fatalf("idle %v, logged %q, while the previous service holds a mount without a record", idle, logged)
	}
	if _, ok := ns.untrackedLogged.Load(untracked.TargetPath); !ok {
		t.Error("the mount without a record was not logged")
	}

	ns.listMountsFn = func(string) ([]mountmanager.ListedMount, error) { return nil, errors.New("connection refused") }
	if idle = ns.takeoverStep(idle); idle || len(logged) != 0 {
		t.Fatalf("idle %v, logged %q, although the previous service did not answer", idle, logged)
	}

	ns.listMountsFn = honest
	if idle = ns.takeoverStep(idle); !idle || len(logged) != 1 {
		t.Fatalf("idle %v, logged %q, want the line once the previous service holds nothing", idle, logged)
	}
}

// A mount of the previous service without a record is logged at once, also
// while a tracked mount cannot move: the warning says why that service has to
// stay.
func TestTakeoverLoopLogsAnUntrackedMountWhileOthersAreHeld(t *testing.T) {
	_, ns, _, _, _, _ := previousSetup(t)
	// A pod mount whose weed has no handover socket: it cannot move.
	ns.podMountsForTest(stagedVolumeID, "late", ns.Driver.PreviousMountEndpoint)
	honest := honestPreviousService(ns)
	untracked := mountmanager.ListedMount{VolumeID: "unknown", TargetPath: "/var/lib/kubelet/plugins/y/globalmount"}
	ns.listMountsFn = func(endpoint string) ([]mountmanager.ListedMount, error) {
		mounts, _ := honest(endpoint)
		return append(mounts, untracked), nil
	}
	if idle := ns.takeoverStep(false); idle {
		t.Fatal("idle while mounts are held")
	}
	if _, ok := ns.untrackedLogged.Load(untracked.TargetPath); !ok {
		t.Fatal("the mount without a record was not logged while others are held")
	}
}

// A staging mount that another service is recorded for counts as held while
// the current service cannot say whether it holds it.
func TestTakeoverLoopCountsAnUnansweredOwnerAsHeld(t *testing.T) {
	_, stage, stateDir := stagedThroughOld(t)
	svc := startTakeoverService(t)
	ns := takeoverNode(t, svc, stateDir, stage)
	answerHandover(t, ns, stagedVolumeID)
	ns.mountedFn = func(string, string) (bool, error) { return false, errors.New("connection refused") }
	if held := ns.takeoverTick(); !held {
		t.Fatal("a mount whose holder could not be asked counts as moved")
	}
	if got := svc.takeoverTargets(); len(got) != 0 {
		t.Fatalf("takeovers of %v while the current service did not answer", got)
	}
}

// A pod mount that the record gives to another service, which the current
// service holds already (a takeover that finished before the record was
// written), is recorded for the current service without another takeover.
func TestTakeoverLoopFollowsAPodMountTheCurrentServiceHolds(t *testing.T) {
	svc, ns, stage, ro, _, stateDir := previousSetup(t)
	// The current service holds the staging mount and the pod mount at ro, so
	// that this tick gets to the pod mounts without moving anything first.
	ns.mountedFn = func(_, target string) (bool, error) { return target == ro || target == stage, nil }
	ns.takeoverStep(false)
	tracked, _ := ns.volumes.Load(stagedVolumeID)
	pm, _ := tracked.(*Volume).podMounts.Load(ro)
	if got := pm.(*podMount).mountEndpoint; got != svc.endpoint {
		t.Fatalf("the pod mount at %s is recorded for %s, want the current service", ro, got)
	}
	for _, target := range svc.takeoverTargets() {
		if target == ro {
			t.Fatalf("the pod mount at %s was taken over again", ro)
		}
	}
	if state := readMountState(t, stateDir); state.PodMounts[ro] != svc.endpoint {
		t.Errorf("recorded pod mounts %v", state.PodMounts)
	}
}

// The loop takes one mount over per tick, the staging mount and then each pod
// mount, and says once that the previous service holds nothing.
func TestTakeoverLoopMovesOneMountPerTick(t *testing.T) {
	svc, ns, stage, ro, rw, stateDir := previousSetup(t)
	var logged []string
	ns.takeoverLogf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }

	idle := false
	var steps [][]string
	for range 6 {
		idle = ns.takeoverStep(idle)
		steps = append(steps, svc.takeoverTargets())
	}
	wantSteps := [][]string{{stage}, {stage, ro}, {stage, ro, rw}, {stage, ro, rw}, {stage, ro, rw}, {stage, ro, rw}}
	for i := range wantSteps {
		if !slices.Equal(steps[i], wantSteps[i]) {
			t.Fatalf("after tick %d the service took over %v, want %v", i+1, steps[i], wantSteps[i])
		}
	}
	if len(logged) != 1 || logged[0] != "the previous mount service "+ns.Driver.PreviousMountEndpoint+" holds no mounts on this node" {
		t.Fatalf("logged %q, want the idle line once", logged)
	}
	roReq, rwReq := svc.takeovers[1], svc.takeovers[2]
	if !slices.Contains(roReq.MountArgs, "-readOnly") || slices.Contains(rwReq.MountArgs, "-readOnly") {
		t.Errorf("read-only arguments: ro pod %v, rw pod %v", roReq.MountArgs, rwReq.MountArgs)
	}
	if want := GetLocalSocket(ns.Driver.volumeSocketDir, podMountName(stagedVolumeID, ro)); roReq.LocalSocket != want {
		t.Errorf("the pod mount is taken over with the local socket %s, want %s", roReq.LocalSocket, want)
	}
	state := readMountState(t, stateDir)
	if state.MountEndpoint != svc.endpoint || state.PodMounts[ro] != svc.endpoint || state.PodMounts[rw] != svc.endpoint {
		t.Errorf("recorded staging by %q and pod mounts %v, want all by %s", state.MountEndpoint, state.PodMounts, svc.endpoint)
	}

	// New pods of the previous service can appear during a switch.
	ns.podMountsForTest(stagedVolumeID, "late", ns.Driver.PreviousMountEndpoint)
	logged = nil
	idle = ns.takeoverStep(idle)
	if idle {
		t.Error("a mount of the previous service that appeared later is not seen")
	}
	idle = ns.takeoverStep(idle)
	if idle || len(logged) != 0 {
		t.Errorf("idle %v, logged %q; the late mount has no handover socket and stays held", idle, logged)
	}
}

// The loop starts only when takeovers are on and a previous service is named,
// and keeps going on its own until the node plugin stops.
func TestTakeoverLoopRunsInTheBackground(t *testing.T) {
	svc, ns, stage, ro, rw, _ := previousSetup(t)
	idleLine := make(chan string, 4)
	ns.takeoverLogf = func(format string, args ...any) { idleLine <- fmt.Sprintf(format, args...) }
	ns.stopCh = make(chan struct{})

	previous := ns.Driver.PreviousMountEndpoint
	ns.Driver.MountTakeover = false
	ns.startTakeoverLoop(5 * time.Millisecond)
	ns.Driver.MountTakeover = true
	ns.Driver.PreviousMountEndpoint = ""
	ns.startTakeoverLoop(5 * time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	if got := svc.takeoverTargets(); len(got) != 0 {
		t.Fatalf("the loop ran without takeovers on or a previous service: %v", got)
	}

	ns.Driver.PreviousMountEndpoint = previous
	ns.startTakeoverLoop(5 * time.Millisecond)
	select {
	case <-idleLine:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not finish moving the mounts")
	}
	time.Sleep(100 * time.Millisecond)
	if got := svc.takeoverTargets(); !slices.Equal(got, []string{stage, ro, rw}) {
		t.Errorf("takeovers of %v, want %v", got, []string{stage, ro, rw})
	}
	select {
	case line := <-idleLine:
		t.Errorf("the idle line was logged again: %s", line)
	default:
	}
	close(ns.stopCh)
	ns.takeoverWg.Wait()
}

// After a restart in the middle of a takeover the current service holds the
// mount already: the loop records that and does not take it over again.
func TestTakeoverLoopFindsMountTheCurrentServiceHolds(t *testing.T) {
	_, stage, stateDir := stagedThroughOld(t)
	svc := startTakeoverService(t)
	ns := takeoverNode(t, svc, stateDir, stage)
	ns.Driver.PreviousMountEndpoint = "unix:///tmp/old-mount-service.sock"
	answerHandover(t, ns, stagedVolumeID)
	svc.mu.Lock()
	svc.held[stage] = true
	svc.mu.Unlock()

	if held := ns.takeoverTick(); held {
		t.Error("the loop reports a mount held by another service")
	}
	if got := svc.takeoverTargets(); len(got) != 0 {
		t.Errorf("took %v over again", got)
	}
	if got := readMountState(t, stateDir).MountEndpoint; got != svc.endpoint {
		t.Errorf("the staging mount is recorded for %q, want %q", got, svc.endpoint)
	}
}

// podMountsForTest adds a pod mount held by endpoint to a tracked volume.
func (ns *NodeServer) podMountsForTest(volumeID, name, endpoint string) {
	tracked, _ := ns.volumes.Load(volumeID)
	tracked.(*Volume).podMounts.Store("/pods/"+name, &podMount{mountEndpoint: endpoint})
}

// A staging mount that no pod uses, of another service, is not stopped for a
// stage through the current service while that service is still taking it
// over: the stage would be refused after the old mount was gone. The pod gets
// a mount of its own instead.
func TestNoRestageWhileTheCurrentServiceTakesTheStagingMountOver(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, oldUnmounts := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	ns.mountedFn = func(string, string) (bool, error) { return false, nil }
	ns.fuseMountsFn = func() (map[string]string, error) {
		return map[string]string{stage: "0:12"}, nil
	}
	ns.takeoverPendingFn = func(_, target string) (bool, error) { return target == stage, nil }

	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	select {
	case req := <-oldUnmounts:
		t.Fatalf("the staging mount was stopped while the current service takes it over: %+v", req)
	default:
	}
	if mounter.mountCalls != 0 || !slices.Equal(mounter.podMounts, []string{target}) {
		t.Fatalf("staged %d times and mounted for pods at %v, want only a pod mount at %s", mounter.mountCalls, mounter.podMounts, target)
	}
}

// The loop asks the current service once about a staging mount and goes by
// that answer: a second question that fails cannot turn a mount of another
// service into a moved one.
func TestTakeoverLoopGoesByOneAnswerAboutTheStagingMount(t *testing.T) {
	_, stage, stateDir := stagedThroughOld(t)
	svc := startTakeoverService(t)
	ns := takeoverNode(t, svc, stateDir, stage)
	answerHandover(t, ns, stagedVolumeID)
	calls := 0
	ns.mountedFn = func(string, string) (bool, error) {
		calls++
		if calls > 1 {
			return false, errors.New("connection refused")
		}
		return false, nil
	}
	if held := ns.takeoverTick(); !held {
		t.Fatal("the staging mount of another service counts as moved")
	}
	if got := svc.takeoverTargets(); !slices.Equal(got, []string{stage}) {
		t.Fatalf("takeovers of %v, want the staging mount %s", got, stage)
	}
}

// A takeover that timed out may finish before a publish gets to restage: the
// current service holds the staging mount then. It is not stopped for a
// restage; it is recorded for the current service and bound.
func TestNoRestageOfAStagingMountTheCurrentServiceHoldsByNow(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, oldUnmounts := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	calls := 0
	// Not the current service's at the first question, its own afterwards.
	ns.mountedFn = func(string, string) (bool, error) {
		calls++
		return calls > 1, nil
	}
	ns.fuseMountsFn = func() (map[string]string, error) {
		return map[string]string{stage: "0:12"}, nil
	}
	binds := recordBinds(t, ns)

	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	select {
	case req := <-oldUnmounts:
		t.Fatalf("the staging mount was stopped for a restage although the current service holds it: %+v", req)
	default:
	}
	if mounter.mountCalls != 0 || len(mounter.podMounts) != 0 || !slices.Equal(*binds, []string{target}) {
		t.Fatalf("staged %d times, mounted for pods at %v and bound %v, want the staging mount bound", mounter.mountCalls, mounter.podMounts, *binds)
	}
	if state := readMountState(t, stateDir); state.MountEndpoint != currentEndpoint {
		t.Errorf("the staging mount is recorded for %q, want the current service", state.MountEndpoint)
	}
}

// A failed question to the current service about the staging mount leaves
// the mount alone: that service may serve it by now.
func TestNoRestageWithoutAnAnswerFromTheCurrentService(t *testing.T) {
	ctx := context.Background()
	oldEndpoint, oldUnmounts := startFakeMountService(t)
	stage, stateDir, _ := stagedThrough(t, oldEndpoint)
	mounter := &fakeMounter{}
	ns := restartNodeServer(t, stateDir, currentEndpoint, stage, mounter)
	calls := 0
	ns.mountedFn = func(string, string) (bool, error) {
		calls++
		if calls > 1 {
			return false, errors.New("connection reset")
		}
		return false, nil
	}
	ns.fuseMountsFn = func() (map[string]string, error) {
		return map[string]string{stage: "0:12"}, nil
	}

	target := filepath.Join(t.TempDir(), "target")
	if _, err := ns.NodePublishVolume(ctx, publishRequest(stage, target)); err != nil {
		t.Fatalf("publish: %v", err)
	}
	select {
	case req := <-oldUnmounts:
		t.Fatalf("the staging mount was stopped although the current service did not answer: %+v", req)
	default:
	}
	if mounter.mountCalls != 0 || !slices.Equal(mounter.podMounts, []string{target}) {
		t.Fatalf("staged %d times and mounted for pods at %v, want only a pod mount", mounter.mountCalls, mounter.podMounts)
	}
}

// A panic while the loop works on a volume leaves the volume's lock free.
func TestTakeoverLoopReleasesTheVolumeLockOnPanic(t *testing.T) {
	_, ns, _, _, _, _ := previousSetup(t)
	ns.mountedFn = func(string, string) (bool, error) { panic("boom") }
	if held := ns.runTakeoverTick(); !held {
		t.Fatal("a tick that panicked counts as one with nothing held")
	}
	mutex := ns.getVolumeMutex(stagedVolumeID)
	if !mutex.TryLock() {
		t.Fatal("the volume lock stayed taken after a panic")
	}
	mutex.Unlock()
}
