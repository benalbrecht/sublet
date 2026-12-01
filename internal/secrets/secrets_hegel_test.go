package secrets

import (
	"slices"
	"strings"
	"testing"

	"hegel.dev/go/hegel"

	"github.com/benalbrecht/sublet/internal/backend"
	"github.com/benalbrecht/sublet/internal/backend/backendtest"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/validate"
)

func TestHegelAppSecretPrefixesNeverCollide(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		rawA := hegel.Draw(ht, hegel.OneOf(
			hegel.FromRegex(`^[a-z0-9][a-z0-9-]{0,20}$`, true),
			hegel.Text().MaxSize(32),
		))
		rawB := hegel.Draw(ht, hegel.OneOf(
			hegel.FromRegex(`^[a-z0-9][a-z0-9-]{0,20}$`, true),
			hegel.Text().MaxSize(32),
		))
		ht.Assume(validate.AppName(rawA) == nil)
		ht.Assume(validate.AppName(rawB) == nil)
		ht.Assume(rawA != rawB)

		key := hegel.Draw(ht, hegel.FromRegex(`^[A-Z][A-Z0-9_]{0,12}$`, true))
		valA := hegel.Draw(ht, hegel.Text().MinSize(1).MaxSize(48))
		valB := hegel.Draw(ht, hegel.Text().MinSize(1).MaxSize(48))

		fr := backendtest.NewRunner()
		b := backend.NewRootless(backend.RootlessConfig{RuntimeUID: 1001, HomeDir: "/home/sublet-runtime", Runner: fr})
		mgr := NewManager(b, fr)

		metaA := &state.Meta{App: rawA, ActiveSecrets: map[string]string{}, SecretUpdated: map[string]string{}}
		metaB := &state.Meta{App: rawB, ActiveSecrets: map[string]string{}, SecretUpdated: map[string]string{}}

		oldA, _, err := mgr.Set(t.Context(), metaA, key, NewSecretValue(valA))
		if err != nil {
			ht.Fatalf("Set appA: %v", err)
		}
		secB, _, err := mgr.Set(t.Context(), metaB, key, NewSecretValue(valB))
		if err != nil {
			ht.Fatalf("Set appB: %v", err)
		}
		// Unset appA's secret and prune appA: appA's secret must be pruned and appB's secret must remain untouched.
		if _, err := mgr.Unset(metaA, key); err != nil {
			ht.Fatalf("Unset appA: %v", err)
		}
		pruned, err := mgr.PruneUnused(t.Context(), metaA)
		if err != nil {
			ht.Fatalf("PruneUnused(%q): %v", rawA, err)
		}
		if !slices.Equal(pruned, []string{oldA}) {
			ht.Fatalf("PruneUnused(%q) pruned %v, want [%s]", rawA, pruned, oldA)
		}
		if !fr.HasSecret(secB) {
			ht.Fatalf("PruneUnused(%q) deleted app %q secret %q", rawA, rawB, secB)
		}
	})
}

func TestHegelVersionedNameDomainSeparatedAnd16Hex(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		appA := hegel.Draw(ht, hegel.FromRegex(`^[a-z0-9][a-z0-9-]{0,16}$`, true))
		appB := hegel.Draw(ht, hegel.FromRegex(`^[a-z0-9][a-z0-9-]{0,16}$`, true))
		keyA := hegel.Draw(ht, hegel.FromRegex(`^[A-Z][A-Z0-9_]{0,12}$`, true))
		keyB := hegel.Draw(ht, hegel.FromRegex(`^[A-Z][A-Z0-9_]{0,12}$`, true))
		ht.Assume(appA != appB || keyA != keyB)
		val := hegel.Draw(ht, hegel.Text().MinSize(1).MaxSize(64))

		nA, err := VersionedName(appA, keyA, NewSecretValue(val))
		if err != nil {
			ht.Fatalf("VersionedName A: %v", err)
		}
		nB, err := VersionedName(appB, keyB, NewSecretValue(val))
		if err != nil {
			ht.Fatalf("VersionedName B: %v", err)
		}
		sufA := strings.TrimPrefix(nA, appA+"_"+keyA+"_")
		sufB := strings.TrimPrefix(nB, appB+"_"+keyB+"_")
		if len(sufA) != 16 || len(sufB) != 16 {
			ht.Fatalf("expected 16-hex suffixes, got %q and %q", sufA, sufB)
		}
		if sufA == sufB {
			ht.Fatalf("domain-separated suffixes collided for (%q,%q) vs (%q,%q): %q", appA, keyA, appB, keyB, sufA)
		}
	})
}
