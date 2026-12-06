//go:build linux && podman && soak

package soak_test

import (
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/state"
)

const (
	netnsHelperEnvKey     = "SUBLET_NETNS_HELPER"
	netnsSettleInterval   = 300 * time.Millisecond
	netnsNSFSMagic        = 0x6e736673
	netnsAttrHeaderSize   = 4
	netnsIfInfoIndexOff   = 4
	netnsRTGenMsgAligned  = 4
	netnsRecvBufferBytes  = 64 * 1024
	netnsHelperSubprocEnv = netnsHelperEnvKey + "=1"
)

type netnsHelperRequest struct {
	RuntimeUID int                 `json:"runtime_uid"`
	RuntimeDir string              `json:"runtime_dir"`
	BridgeName string              `json:"bridge_name"`
	Containers []ContainerIdentity `json:"containers"`
}

type rawNetlinkLink struct {
	Name           string
	InfoKind       string
	IfIndex        int32
	IfLink         int32
	HasIfLink      bool
	MasterIndex    int32
	HasMaster      bool
	PeerNetNSID    int32
	HasPeerNetNSID bool
}

type openContainerNS struct {
	id  ContainerIdentity
	fd  int
	ino uint64
}

// TestNetNSParityHelper is a short-lived privileged subprocess invoked via sudo
// by collectAppNetNSParity. It is skipped during normal `go test` runs unless
// SUBLET_NETNS_HELPER=1 is set in the environment.
func TestNetNSParityHelper(t *testing.T) {
	if os.Getenv(netnsHelperEnvKey) != "1" {
		t.Skip("internal netns parity helper; requires SUBLET_NETNS_HELPER=1")
	}

	rawReq, err := io.ReadAll(os.Stdin)
	if err != nil {
		emitNetNSHelperResponse(t, netnsHelperResponse{Err: fmt.Sprintf("read helper stdin: %v", err)})
		return
	}
	var req netnsHelperRequest
	if err := json.Unmarshal(rawReq, &req); err != nil {
		emitNetNSHelperResponse(t, netnsHelperResponse{Err: fmt.Sprintf("decode helper request: %v", err)})
		return
	}
	emitNetNSHelperResponse(t, executeNetNSHelper(req))
}

func emitNetNSHelperResponse(t *testing.T, resp netnsHelperResponse) {
	t.Helper()
	payload, err := json.Marshal(resp)
	if err != nil {
		payload = fmt.Appendf(nil, `{"err":%q}`, err.Error())
	}
	_, _ = os.Stdout.WriteString(frameNetNSHelperJSON(payload))
}

func executeNetNSHelper(req netnsHelperRequest) netnsHelperResponse {
	if req.BridgeName == "" || req.RuntimeDir == "" || req.RuntimeUID <= 0 || len(req.Containers) == 0 {
		return netnsHelperResponse{Err: "invalid netns helper request: missing bridge, runtime info, or containers"}
	}

	opened, err := openContainerNetNamespaces(req.Containers)
	if err != nil {
		return netnsHelperResponse{Err: err.Error()}
	}
	defer closeOpenContainerNS(opened)

	containers, err := inspectContainerEth0Links(opened)
	if err != nil {
		return netnsHelperResponse{Err: err.Error()}
	}

	resp := netnsHelperResponse{Containers: containers}
	seenInodes := make(map[uint64]struct{})

	if liveFD, liveIno, ok := openLiveRootlessNetNS(req.RuntimeDir); ok {
		seenInodes[liveIno] = struct{}{}
		liveNS := inspectBridgeNamespace(liveFD, liveIno, "live", req.BridgeName, opened)
		_ = unix.Close(liveFD)
		resp.BridgeNamespaces = append(resp.BridgeNamespaces, liveNS)

		// Performance fast path: if the live rootless-netns accounts for every required
		// container, skip enumerating old aardvark-dns candidate namespaces.
		if liveNS.Complete && allContainersMatchBridge(containers, liveNS) {
			return resp
		}
	}

	for _, pid := range findRuntimeAardvarkPIDs(req.RuntimeUID) {
		nsPath := filepath.Join("/proc", strconv.Itoa(pid), "ns", "net")
		fd, ino, err := openNetNSFD(nsPath)
		if err != nil {
			continue
		}
		if _, dup := seenInodes[ino]; dup {
			_ = unix.Close(fd)
			continue
		}
		seenInodes[ino] = struct{}{}
		ns := inspectBridgeNamespace(fd, ino, fmt.Sprintf("aardvark:%d", pid), req.BridgeName, opened)
		_ = unix.Close(fd)
		resp.BridgeNamespaces = append(resp.BridgeNamespaces, ns)
	}
	return resp
}

func allContainersMatchBridge(containers []ContainerNetInfo, ns BridgeNSInfo) bool {
	if len(containers) == 0 {
		return false
	}
	for _, c := range containers {
		if !containerMatchesBridgeNS(c, ns) {
			return false
		}
	}
	return true
}

func openContainerNetNamespaces(ids []ContainerIdentity) ([]openContainerNS, error) {
	opened := make([]openContainerNS, 0, len(ids))
	for _, id := range ids {
		nsPath := filepath.Join("/proc", strconv.Itoa(id.PID), "ns", "net")
		fd, ino, err := openNetNSFD(nsPath)
		if err != nil {
			closeOpenContainerNS(opened)
			return nil, fmt.Errorf("open container netns %s (pid=%d): %w", id.Unit, id.PID, err)
		}
		opened = append(opened, openContainerNS{id: id, fd: fd, ino: ino})
	}
	return opened, nil
}

func closeOpenContainerNS(opened []openContainerNS) {
	for _, c := range opened {
		if c.fd >= 0 {
			_ = unix.Close(c.fd)
		}
	}
}

func openNetNSFD(path string) (int, uint64, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, 0, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, 0, err
	}
	return fd, st.Ino, nil
}

// openLiveRootlessNetNS opens sublet-runtime's live rootless-netns bind mount
// through the pause process root, verifying it is a real nsfs mount (not an
// unmounted tmpfs stub and never /proc/<pause_pid>/ns/net).
func openLiveRootlessNetNS(runtimeDir string) (int, uint64, bool) {
	pausePIDPath := filepath.Join(runtimeDir, "libpod", "tmp", "pause.pid")
	raw, err := os.ReadFile(pausePIDPath) // #nosec G304 -- fixed runtime path under /run/user/<uid>
	if err != nil {
		return -1, 0, false
	}
	pausePID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pausePID <= 0 {
		return -1, 0, false
	}
	hostPath := filepath.Join(runtimeDir, "containers", "networks", "rootless-netns", "rootless-netns")
	relNetNS := strings.TrimPrefix(hostPath, "/")
	nsPath := filepath.Join("/proc", strconv.Itoa(pausePID), "root", relNetNS)

	fd, err := unix.Open(nsPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, 0, false
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, 0, false
	}
	var fsSt unix.Statfs_t
	if err := unix.Fstatfs(fd, &fsSt); err != nil || uint64(fsSt.Type) != netnsNSFSMagic {
		_ = unix.Close(fd)
		return -1, 0, false
	}
	var hostSt unix.Stat_t
	if err := unix.Stat(hostPath, &hostSt); err == nil && st.Dev == hostSt.Dev {
		_ = unix.Close(fd)
		return -1, 0, false
	}
	return fd, st.Ino, true
}

func findRuntimeAardvarkPIDs(wantUID int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var pids []int
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(ent.Name())
		if err != nil || pid <= 0 {
			continue
		}
		pidDir := filepath.Join("/proc", ent.Name())
		comm, err := os.ReadFile(filepath.Join(pidDir, "comm")) // #nosec G304 -- /proc/<pid>/comm
		if err != nil || strings.TrimSpace(string(comm)) != "aardvark-dns" {
			continue
		}
		if !procHasRealUID(pidDir, wantUID) {
			continue
		}
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	return pids
}

func procHasRealUID(pidDir string, wantUID int) bool {
	status, err := os.ReadFile(filepath.Join(pidDir, "status")) // #nosec G304 -- /proc/<pid>/status
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(status), "\n") {
		rest, ok := strings.CutPrefix(line, "Uid:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return false
		}
		uid, pErr := strconv.Atoi(fields[0])
		return pErr == nil && uid == wantUID
	}
	return false
}

func inspectContainerEth0Links(opened []openContainerNS) ([]ContainerNetInfo, error) {
	out := make([]ContainerNetInfo, 0, len(opened))
	for _, c := range opened {
		var eth0IfLink int32
		var hasIfLink bool
		err := runInNetNS(c.fd, func(nlFD int) error {
			links, dumpErr := dumpNetlinkLinks(nlFD)
			if dumpErr != nil {
				return dumpErr
			}
			for _, lnk := range links {
				if lnk.Name == "eth0" {
					eth0IfLink = lnk.IfLink
					hasIfLink = lnk.HasIfLink
					break
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("inspect container %s (pid=%d): %w", c.id.Unit, c.id.PID, err)
		}
		out = append(out, ContainerNetInfo{
			Unit:          c.id.Unit,
			ContainerID:   c.id.ContainerID,
			ContainerName: c.id.ContainerName,
			PID:           c.id.PID,
			NetNSInode:    c.ino,
			Eth0IfLink:    eth0IfLink,
			HasEth0IfLink: hasIfLink,
		})
	}
	return out, nil
}

func inspectBridgeNamespace(
	bridgeNSFD int,
	bridgeIno uint64,
	label string,
	bridgeName string,
	containers []openContainerNS,
) BridgeNSInfo {
	info := BridgeNSInfo{
		NetNSInode:        bridgeIno,
		Label:             label,
		BridgeName:        bridgeName,
		ResolvedPeerNSIDs: make(map[uint64]int32, len(containers)),
	}
	err := runInNetNS(bridgeNSFD, func(nlFD int) error {
		links, dumpErr := dumpNetlinkLinks(nlFD)
		if dumpErr != nil {
			return dumpErr
		}
		info.BridgeVeths = extractBridgeVeths(links, bridgeName)
		info.Complete = true

		for _, c := range containers {
			nsid, assigned, rErr := getNetNSIDForFD(nlFD, c.fd)
			if rErr != nil {
				info.Complete = false
				return fmt.Errorf("RTM_GETNSID for %s (ino=%d): %w", c.id.Unit, c.ino, rErr)
			}
			if assigned && nsid >= 0 {
				info.ResolvedPeerNSIDs[c.ino] = nsid
			}
		}
		return nil
	})
	if err != nil {
		info.Complete = false
		info.Err = err.Error()
	}
	return info
}

func extractBridgeVeths(links []rawNetlinkLink, bridgeName string) []BridgeVeth {
	nameByIndex := make(map[int32]string, len(links))
	for _, lnk := range links {
		if lnk.IfIndex > 0 && lnk.Name != "" {
			nameByIndex[lnk.IfIndex] = lnk.Name
		}
	}
	var veths []BridgeVeth
	for _, lnk := range links {
		if lnk.InfoKind != "veth" || !lnk.HasMaster {
			continue
		}
		masterName := nameByIndex[lnk.MasterIndex]
		if masterName != bridgeName {
			continue
		}
		veths = append(veths, BridgeVeth{
			Name:           lnk.Name,
			Master:         masterName,
			IfIndex:        lnk.IfIndex,
			PeerNetNSID:    lnk.PeerNetNSID,
			HasPeerNetNSID: lnk.HasPeerNetNSID,
		})
	}
	return veths
}

// runInNetNS pins the goroutine to its OS thread, saves /proc/thread-self/ns/net,
// enters targetNSFD via setns(CLONE_NEWNET), opens a fresh NETLINK_ROUTE socket
// inside targetNSFD, executes fn, and restores the original network namespace
// before unlocking the OS thread. If restoring fails, the thread remains locked
// so the Go runtime retires it instead of returning it to the pool.
func runInNetNS(targetNSFD int, fn func(nlFD int) error) error {
	runtime.LockOSThread()
	restored := false
	defer func() {
		if restored {
			runtime.UnlockOSThread()
		}
	}()

	origFD, err := unix.Open("/proc/thread-self/ns/net", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		restored = true
		return fmt.Errorf("open /proc/thread-self/ns/net: %w", err)
	}
	defer func() { _ = unix.Close(origFD) }()

	if err := unix.Setns(targetNSFD, unix.CLONE_NEWNET); err != nil {
		restored = true
		return fmt.Errorf("setns target: %w", err)
	}

	nlFD, fnErr := openNetlinkRouteSocket()
	if fnErr == nil {
		fnErr = fn(nlFD)
		_ = unix.Close(nlFD)
	}

	if rErr := unix.Setns(origFD, unix.CLONE_NEWNET); rErr != nil {
		if fnErr != nil {
			return fmt.Errorf("%w (and restore orig netns failed: %v)", fnErr, rErr)
		}
		return fmt.Errorf("restore orig netns: %w", rErr)
	}
	restored = true
	return fnErr
}

func openNetlinkRouteSocket() (int, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return -1, fmt.Errorf("open NETLINK_ROUTE socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("bind NETLINK_ROUTE socket: %w", err)
	}
	return fd, nil
}

func dumpNetlinkLinks(nlFD int) ([]rawNetlinkLink, error) {
	reqLen := unix.NLMSG_HDRLEN + unix.SizeofIfInfomsg
	req := make([]byte, reqLen)
	binary.NativeEndian.PutUint32(req[0:4], uint32(reqLen))
	binary.NativeEndian.PutUint16(req[4:6], unix.RTM_GETLINK)
	binary.NativeEndian.PutUint16(req[6:8], unix.NLM_F_REQUEST|unix.NLM_F_DUMP)
	binary.NativeEndian.PutUint32(req[8:12], 1)
	req[unix.NLMSG_HDRLEN] = unix.AF_UNSPEC

	if err := unix.Sendto(nlFD, req, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, fmt.Errorf("send RTM_GETLINK: %w", err)
	}

	buf := make([]byte, netnsRecvBufferBytes)
	var links []rawNetlinkLink
	for {
		n, _, err := unix.Recvfrom(nlFD, buf, 0)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return nil, fmt.Errorf("recv RTM_GETLINK: %w", err)
		}
		msgs, err := syscall.ParseNetlinkMessage(buf[:n])
		if err != nil {
			return nil, fmt.Errorf("parse RTM_GETLINK messages: %w", err)
		}
		for _, msg := range msgs {
			switch msg.Header.Type {
			case unix.NLMSG_ERROR:
				if nlErr := parseNetlinkError(msg.Data); nlErr != nil {
					return nil, fmt.Errorf("RTM_GETLINK error: %w", nlErr)
				}
			case unix.NLMSG_DONE:
				return links, nil
			case unix.RTM_NEWLINK:
				if lnk, ok := parseRawNetlinkLink(msg.Data); ok {
					links = append(links, lnk)
				}
			}
		}
	}
}

func parseRawNetlinkLink(data []byte) (rawNetlinkLink, bool) {
	if len(data) < unix.SizeofIfInfomsg {
		return rawNetlinkLink{}, false
	}
	lnk := rawNetlinkLink{
		IfIndex: int32(binary.NativeEndian.Uint32(data[netnsIfInfoIndexOff : netnsIfInfoIndexOff+4])),
	}
	forEachRtAttr(data[unix.SizeofIfInfomsg:], func(attrType uint16, val []byte) {
		switch attrType {
		case unix.IFLA_IFNAME:
			lnk.Name = strings.TrimRight(string(val), "\x00")
		case unix.IFLA_LINK:
			if len(val) >= 4 {
				lnk.IfLink = int32(binary.NativeEndian.Uint32(val[:4]))
				lnk.HasIfLink = true
			}
		case unix.IFLA_MASTER:
			if len(val) >= 4 {
				lnk.MasterIndex = int32(binary.NativeEndian.Uint32(val[:4]))
				lnk.HasMaster = true
			}
		case unix.IFLA_LINK_NETNSID:
			if len(val) >= 4 {
				lnk.PeerNetNSID = int32(binary.NativeEndian.Uint32(val[:4]))
				lnk.HasPeerNetNSID = true
			}
		case unix.IFLA_LINKINFO:
			forEachRtAttr(val, func(subType uint16, subVal []byte) {
				if subType == unix.IFLA_INFO_KIND {
					lnk.InfoKind = strings.TrimRight(string(subVal), "\x00")
				}
			})
		}
	})
	return lnk, true
}

func getNetNSIDForFD(nlFD, targetNSFD int) (int32, bool, error) {
	const attrLen = netnsAttrHeaderSize + 4
	reqLen := unix.NLMSG_HDRLEN + netnsRTGenMsgAligned + attrLen
	req := make([]byte, reqLen)
	binary.NativeEndian.PutUint32(req[0:4], uint32(reqLen))
	binary.NativeEndian.PutUint16(req[4:6], unix.RTM_GETNSID)
	binary.NativeEndian.PutUint16(req[6:8], unix.NLM_F_REQUEST)
	binary.NativeEndian.PutUint32(req[8:12], 2)
	req[unix.NLMSG_HDRLEN] = unix.AF_UNSPEC

	attrOff := unix.NLMSG_HDRLEN + netnsRTGenMsgAligned
	binary.NativeEndian.PutUint16(req[attrOff:attrOff+2], attrLen)
	binary.NativeEndian.PutUint16(req[attrOff+2:attrOff+4], unix.NETNSA_FD)
	binary.NativeEndian.PutUint32(req[attrOff+4:attrOff+8], uint32(targetNSFD))

	if err := unix.Sendto(nlFD, req, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return -1, false, fmt.Errorf("send RTM_GETNSID: %w", err)
	}

	buf := make([]byte, 4096)
	for {
		n, _, err := unix.Recvfrom(nlFD, buf, 0)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return -1, false, fmt.Errorf("recv RTM_GETNSID: %w", err)
		}
		msgs, err := syscall.ParseNetlinkMessage(buf[:n])
		if err != nil {
			return -1, false, fmt.Errorf("parse RTM_GETNSID: %w", err)
		}
		for _, msg := range msgs {
			switch msg.Header.Type {
			case unix.NLMSG_ERROR:
				if nlErr := parseNetlinkError(msg.Data); nlErr != nil {
					return -1, false, nlErr
				}
			case unix.RTM_NEWNSID:
				return parseNetNSIDResponse(msg.Data)
			}
		}
	}
}

func parseNetNSIDResponse(data []byte) (int32, bool, error) {
	if len(data) < netnsRTGenMsgAligned {
		return -1, false, errors.New("short RTM_NEWNSID payload")
	}
	var nsid int32 = -1
	var found bool
	forEachRtAttr(data[netnsRTGenMsgAligned:], func(attrType uint16, val []byte) {
		if attrType == unix.NETNSA_NSID && len(val) >= 4 {
			nsid = int32(binary.NativeEndian.Uint32(val[:4]))
			found = true
		}
	})
	if !found || nsid < 0 {
		return -1, false, nil
	}
	return nsid, true, nil
}

func parseNetlinkError(data []byte) error {
	if len(data) < 4 {
		return errors.New("short NLMSG_ERROR payload")
	}
	code := int32(binary.NativeEndian.Uint32(data[:4]))
	if code == 0 {
		return nil
	}
	return unix.Errno(-code)
}

func forEachRtAttr(data []byte, fn func(attrType uint16, val []byte)) {
	for len(data) >= netnsAttrHeaderSize {
		attrLen := int(binary.NativeEndian.Uint16(data[0:2]))
		attrType := binary.NativeEndian.Uint16(data[2:4]) &^ unix.NLA_F_NESTED
		if attrLen < netnsAttrHeaderSize || attrLen > len(data) {
			return
		}
		fn(attrType, data[netnsAttrHeaderSize:attrLen])
		aligned := (attrLen + 3) &^ 3
		if aligned > len(data) {
			return
		}
		data = data[aligned:]
	}
}

// appHasHostEgress resolves the deploy-side host egress decision for app from
// /etc/sublet/egress.toml (never from `systemctl is-active`), matching deploy.Engine.
func (e *soakEnv) appHasHostEgress(ctx context.Context, app string) bool {
	raw, pres, err := e.readRemoteFile(ctx, "sublet-runtime", egress.DefaultConfigPath)
	if err != nil || pres != PresencePresent {
		return false
	}
	cfg, err := egress.ParseConfig([]byte(raw))
	if err != nil {
		return false
	}
	return cfg.SpecForApp(app) != nil
}

// checkAppNetNSParity runs the two-stage rootless-netns bridge parity check for app
// if it has long-running bridge companions, updates soak metrics, and records an
// app_netns_split_brain failure bundle with netns-parity.txt on a confirmed split.
func (e *soakEnv) checkAppNetNSParity(
	ctx context.Context,
	batch int,
	app string,
	activeSlot state.Slot,
	m *manifest.Manifest,
	hasEgress bool,
) ParityResult {
	checked, res := checkAppNetNSParityWith(
		ctx,
		app,
		activeSlot,
		m,
		hasEgress,
		settleNetNSDelay,
		func(obsCtx context.Context, required []string) parityObservation {
			return e.collectAppNetNSParity(obsCtx, app, required)
		},
	)
	if !checked {
		return res
	}
	e.metrics.NetNSParityChecks.Add(1)
	switch res.Verdict {
	case ParityOK:
	case ParityInconclusive:
		e.metrics.NetNSParityInconclusive.Add(1)
		e.logAction("netns parity inconclusive for %s: %s", app, res.Reason)
	case ParitySplitBrain:
		e.recordFailureWithArtifacts(
			batch,
			"app_netns_split_brain",
			map[string][]byte{"netns-parity.txt": []byte(FormatParityReport(res))},
			"app %s has persistent rootless-netns bridge split on %s: %s",
			app, res.BridgeName, res.Reason,
		)
	}
	return res
}

func settleNetNSDelay(ctx context.Context) error {
	timer := time.NewTimer(netnsSettleInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// collectAppNetNSParity executes one raw observation pass: queries bridge name and
// pre-collection identities, runs the privileged TestNetNSParityHelper subprocess via
// sudo, and re-captures post-collection identities.
func (e *soakEnv) collectAppNetNSParity(ctx context.Context, app string, requiredUnits []string) parityObservation {
	uid, err := e.resolveRuntimeUID(ctx)
	if err != nil {
		return parityObservation{Err: err}
	}
	bridgeName, err := e.inspectAppBridgeName(ctx, app)
	if err != nil {
		return parityObservation{Err: err}
	}
	pre, err := e.captureContainerIdentities(ctx, requiredUnits)
	if err != nil {
		return parityObservation{BridgeName: bridgeName, Err: err}
	}

	req := netnsHelperRequest{
		RuntimeUID: uid,
		RuntimeDir: fmt.Sprintf("/run/user/%d", uid),
		BridgeName: bridgeName,
		Containers: pre,
	}
	resp, err := e.invokeNetNSHelper(ctx, req)
	if err != nil {
		return parityObservation{BridgeName: bridgeName, Pre: pre, Err: err}
	}
	if resp.Err != "" {
		return parityObservation{BridgeName: bridgeName, Pre: pre, Err: errors.New(resp.Err)}
	}

	post, err := e.captureContainerIdentities(ctx, requiredUnits)
	if err != nil {
		return parityObservation{
			BridgeName:       bridgeName,
			Pre:              pre,
			Containers:       resp.Containers,
			BridgeNamespaces: resp.BridgeNamespaces,
			Err:              err,
		}
	}
	if !containersMatchSnapshot(pre, resp.Containers) {
		return parityObservation{
			BridgeName:       bridgeName,
			Pre:              pre,
			Post:             post,
			Containers:       resp.Containers,
			BridgeNamespaces: resp.BridgeNamespaces,
			Err:              errors.New("helper container netns identities differed from pre-collection snapshot"),
		}
	}
	return parityObservation{
		BridgeName:       bridgeName,
		Pre:              pre,
		Post:             post,
		Containers:       resp.Containers,
		BridgeNamespaces: resp.BridgeNamespaces,
	}
}

func containersMatchSnapshot(snap []ContainerIdentity, containers []ContainerNetInfo) bool {
	if len(snap) != len(containers) {
		return false
	}
	byUnit := make(map[string]ContainerIdentity, len(snap))
	for _, id := range snap {
		byUnit[id.Unit] = id
	}
	for _, c := range containers {
		want, ok := byUnit[c.Unit]
		if !ok || want.ContainerID != c.ContainerID || want.PID != c.PID || want.NetNSInode != c.NetNSInode {
			return false
		}
	}
	return true
}

func (e *soakEnv) resolveRuntimeUID(ctx context.Context) (int, error) {
	out, stderr, err := e.runAs(ctx, "root", "", "id", "-u", "sublet-runtime")
	if err != nil {
		return 0, fmt.Errorf("resolve sublet-runtime uid: %w (%s)", err, strings.TrimSpace(stderr))
	}
	uid, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || uid <= 0 {
		return 0, fmt.Errorf("parse sublet-runtime uid %q: %w", strings.TrimSpace(out), err)
	}
	return uid, nil
}

func (e *soakEnv) inspectAppBridgeName(ctx context.Context, app string) (string, error) {
	netName := fmt.Sprintf("app_%s_net", app)
	script := fmt.Sprintf(`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman network inspect --format '{{.NetworkInterface}}' %q`, netName)
	out, stderr, err := e.runAs(ctx, "sublet-runtime", "", "bash", "-c", script)
	if err != nil {
		return "", fmt.Errorf("podman network inspect %s: %w (%s)", netName, err, strings.TrimSpace(stderr))
	}
	bridge := strings.TrimSpace(out)
	if bridge == "" {
		return "", fmt.Errorf("podman network inspect %s returned empty bridge interface", netName)
	}
	return bridge, nil
}

func (e *soakEnv) captureContainerIdentities(ctx context.Context, requiredUnits []string) ([]ContainerIdentity, error) {
	if len(requiredUnits) == 0 {
		return nil, nil
	}
	unitByCtr := make(map[string]string, len(requiredUnits))
	quoted := make([]string, len(requiredUnits))
	for i, unit := range requiredUnits {
		name := "systemd-" + strings.TrimSuffix(unit, ".service")
		unitByCtr[name] = unit
		quoted[i] = fmt.Sprintf("%q", name)
	}

	script := fmt.Sprintf(
		`export XDG_RUNTIME_DIR=/run/user/$(id -u); podman inspect --format '{{.Name}}\t{{.Id}}\t{{.State.Running}}\t{{.State.Pid}}' %s`,
		strings.Join(quoted, " "),
	)
	out, stderr, err := e.runAs(ctx, "sublet-runtime", "", "bash", "-c", script)
	if err != nil {
		return nil, fmt.Errorf("podman inspect required containers: %w (%s)", err, strings.TrimSpace(stderr))
	}

	byUnit := make(map[string]ContainerIdentity, len(requiredUnits))
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) != 4 {
			continue
		}
		ctrName := strings.TrimPrefix(strings.TrimSpace(fields[0]), "/")
		unit, ok := unitByCtr[ctrName]
		if !ok {
			continue
		}
		if strings.TrimSpace(fields[2]) != "true" {
			return nil, fmt.Errorf("container %s (%s) is not running", ctrName, unit)
		}
		pid, pErr := strconv.Atoi(strings.TrimSpace(fields[3]))
		if pErr != nil || pid <= 0 {
			return nil, fmt.Errorf("container %s (%s) has invalid pid %q", ctrName, unit, fields[3])
		}
		byUnit[unit] = ContainerIdentity{
			Unit:          unit,
			ContainerID:   strings.TrimSpace(fields[1]),
			ContainerName: ctrName,
			PID:           pid,
		}
	}

	ids := make([]ContainerIdentity, 0, len(requiredUnits))
	nsPaths := make([]string, 0, len(requiredUnits))
	for _, unit := range requiredUnits {
		id, ok := byUnit[unit]
		if !ok {
			return nil, fmt.Errorf("missing podman inspect entry for required unit %s", unit)
		}
		ids = append(ids, id)
		nsPaths = append(nsPaths, fmt.Sprintf("/proc/%d/ns/net", id.PID))
	}

	statArgs := append([]string{"stat", "-Lc", "%i"}, nsPaths...)
	statOut, statStderr, statErr := e.runAs(ctx, "root", "", statArgs...)
	if statErr != nil {
		return nil, fmt.Errorf("stat container netns inodes: %w (%s)", statErr, strings.TrimSpace(statStderr))
	}
	inoLines := strings.Split(strings.TrimSpace(statOut), "\n")
	if len(inoLines) != len(ids) {
		return nil, fmt.Errorf("stat container netns inodes returned %d lines, want %d", len(inoLines), len(ids))
	}
	for i := range ids {
		ino, pErr := strconv.ParseUint(strings.TrimSpace(inoLines[i]), 10, 64)
		if pErr != nil || ino == 0 {
			return nil, fmt.Errorf("parse netns inode %q for %s: %w", inoLines[i], ids[i].Unit, pErr)
		}
		ids[i].NetNSInode = ino
	}
	return ids, nil
}

func (e *soakEnv) invokeNetNSHelper(ctx context.Context, req netnsHelperRequest) (netnsHelperResponse, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return netnsHelperResponse{}, fmt.Errorf("marshal netns helper request: %w", err)
	}
	stdout, stderr, err := e.runAs(
		ctx,
		"root",
		string(payload),
		"env", netnsHelperSubprocEnv,
		os.Args[0],
		"-test.run=^TestNetNSParityHelper$",
	)
	if err != nil {
		return netnsHelperResponse{}, fmt.Errorf("run privileged netns helper: %w (stderr=%s)", err, strings.TrimSpace(stderr))
	}
	return decodeNetNSHelperResponse([]byte(stdout))
}
