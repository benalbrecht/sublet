package deploy

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/benalbrecht/sublet/internal/build"
	"github.com/benalbrecht/sublet/internal/manifest"
	"github.com/benalbrecht/sublet/internal/state"
)

type imageUIDGID struct {
	uid   int
	gid   int
	known bool
	err   error
}

func (e *Engine) inspectAddonImageUser(ctx context.Context, addonImg string) imageUIDGID {
	u, g, err := build.InspectImageUser(ctx, e.Backend, e.Runner, addonImg)
	if err == nil {
		return imageUIDGID{uid: u, gid: g, known: true}
	}
	// If the addon image is not yet in local storage, pull it once and retry inspect.
	if pullErr := build.PullImage(ctx, e.Backend, e.Runner, addonImg); pullErr == nil {
		if u, g, err = build.InspectImageUser(ctx, e.Backend, e.Runner, addonImg); err == nil {
			return imageUIDGID{uid: u, gid: g, known: true}
		}
	}
	return imageUIDGID{err: err}
}

func (e *Engine) resolveVolumeOwner(ctx context.Context, vm manifest.VolumeMount, req Request, addonVolImage map[string]string, inspectedAddons map[string]imageUIDGID) (uid, gid int, known bool, err error) {
	if vm.UID != nil && vm.GID != nil {
		return *vm.UID, *vm.GID, true, nil
	}
	uid, gid = req.ImageUID, req.ImageGID
	known = req.ImageUserKnown || req.ImageUID != 0 || req.ImageGID != 0
	if addonImg, isAddonOnly := addonVolImage[vm.Name]; isAddonOnly {
		cached, ok := inspectedAddons[addonImg]
		if !ok {
			cached = e.inspectAddonImageUser(ctx, addonImg)
			inspectedAddons[addonImg] = cached
		}
		if cached.err != nil {
			return 0, 0, false, fmt.Errorf("volume %q (addon image %q): %w", vm.Name, addonImg, cached.err)
		}
		uid, gid, known = cached.uid, cached.gid, cached.known
	}
	if vm.UID != nil {
		uid = *vm.UID
	}
	if vm.GID != nil {
		gid = *vm.GID
	}
	return uid, gid, known, nil
}

func (e *Engine) ensureVolumes(ctx context.Context, tx *state.AppTx, m *manifest.Manifest, meta *state.Meta, req Request, strat manifest.Strategy, prior priorState) (map[string]string, []pendingVolChown, error) {
	addonVolImage := m.AddonOnlyVolumeImages()
	inspectedAddons := make(map[string]imageUIDGID)
	volOwners := maps.Clone(meta.VolumeOwners)
	if volOwners == nil {
		volOwners = map[string]string{}
	}

	type volPlan struct {
		name      string
		hostPath  string
		uid, gid  int
		wantOwner string
		recorded  string
		hasRec    bool
		created   bool
	}
	vols := m.AllUniqueVolumes()
	plans := make([]volPlan, 0, len(vols))

	// Pass 1: validate every volume BEFORE mutating any filesystem ownership so a late
	// validation failure never partially mutates earlier volumes.
	for _, vm := range vols {
		hostPath, created, err := tx.EnsureVolumeDir(vm.Name)
		if err != nil {
			return nil, nil, err
		}
		uid, gid, known, err := e.resolveVolumeOwner(ctx, vm, req, addonVolImage, inspectedAddons)
		if err != nil {
			return nil, nil, err
		}
		wantOwner := fmt.Sprintf("%d:%d", uid, gid)
		recorded, hasRec := meta.VolumeOwners[vm.Name]

		if !created && hasRec && recorded != wantOwner {
			if vm.UID == nil && vm.GID == nil {
				if known {
					return nil, nil, fmt.Errorf(
						"volume %q was provisioned for container uid:gid %s, but current image uses %s; add `%s:%s:uid=%d,gid=%d` in sublet.toml to re-chown",
						vm.Name, recorded, wantOwner, vm.Name, vm.Target, uid, gid,
					)
				}
				continue
			}
			if prior == priorRunning && strat == manifest.StrategyBlueGreen {
				return nil, nil, fmt.Errorf(
					"volume %q ownership change (%s -> %s) cannot run during blue-green deploy while previous slot is live; use strategy = \"recreate\" or run `sublet stop -a %s` first",
					vm.Name, recorded, wantOwner, m.App,
				)
			}
		}
		plans = append(plans, volPlan{
			name: vm.Name, hostPath: hostPath, uid: uid, gid: gid,
			wantOwner: wantOwner, recorded: recorded, hasRec: hasRec, created: created,
		})
	}

	// Pass 2: skip unchanged committed volumes, defer existing-volume re-chowns until
	// live writers are stopped (or ValidateQuadlets passes for priorStopped), and immediately
	// chown newly created or previously uncommitted volumes.
	var pendingChowns []pendingVolChown
	for _, vp := range plans {
		if !vp.created && vp.hasRec {
			if vp.recorded == vp.wantOwner {
				continue
			}
			oldUID, oldGID, hasOld := parseUIDGIDPair(vp.recorded)
			pendingChowns = append(pendingChowns, pendingVolChown{
				hostPath: vp.hostPath,
				newUID:   vp.uid,
				newGID:   vp.gid,
				oldUID:   oldUID,
				oldGID:   oldGID,
				hasOld:   hasOld,
			})
			volOwners[vp.name] = vp.wantOwner
			continue
		}
		if err := e.Backend.ChownVolume(ctx, vp.hostPath, vp.uid, vp.gid, meta.UIDOffset); err != nil {
			return nil, nil, err
		}
		volOwners[vp.name] = vp.wantOwner
	}
	return volOwners, pendingChowns, nil
}

func (e *Engine) applyDeferredChowns(ctx context.Context, p *deployPlan) error {
	for _, c := range p.pendingChowns {
		if err := e.Backend.ChownVolume(ctx, c.hostPath, c.newUID, c.newGID, p.meta.UIDOffset); err != nil {
			return err
		}
		p.appliedChowns = append(p.appliedChowns, c)
	}
	return nil
}

func (e *Engine) restoreDeferredChowns(ctx context.Context, p *deployPlan) {
	for _, c := range p.appliedChowns {
		if c.hasOld {
			_ = e.Backend.ChownVolume(ctx, c.hostPath, c.oldUID, c.oldGID, p.meta.UIDOffset)
		}
	}
	p.appliedChowns = nil
}

func parseUIDGIDPair(raw string) (uid, gid int, ok bool) {
	uStr, gStr, found := strings.Cut(raw, ":")
	if !found {
		return 0, 0, false
	}
	u, err := strconv.Atoi(uStr)
	if err != nil {
		return 0, 0, false
	}
	g, err := strconv.Atoi(gStr)
	if err != nil {
		return 0, 0, false
	}
	return u, g, true
}
