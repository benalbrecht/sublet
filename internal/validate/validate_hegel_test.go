package validate

import (
	"strings"
	"testing"

	"hegel.dev/go/hegel"
)

func TestHegelValidIdentifiersAlwaysAccepted(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		app := hegel.Draw(ht, hegel.FromRegex(`^[a-z0-9][a-z0-9-]{0,30}$`, true))
		if err := AppName(app); err != nil {
			ht.Fatalf("valid app name %q rejected: %v", app, err)
		}

		svc := hegel.Draw(ht, hegel.FromRegex(`^[a-z0-9][a-z0-9_-]{0,30}$`, true))
		if err := ServiceName(svc); err != nil {
			ht.Fatalf("valid service name %q rejected: %v", svc, err)
		}

		vol := hegel.Draw(ht, hegel.FromRegex(`^[a-z0-9][a-z0-9_-]{0,30}$`, true))
		if err := VolumeName(vol); err != nil {
			ht.Fatalf("valid volume name %q rejected: %v", vol, err)
		}

		envKey := hegel.Draw(ht, hegel.FromRegex(`^[A-Za-z_][A-Za-z0-9_]{0,30}$`, true))
		if err := EnvKey(envKey); err != nil {
			ht.Fatalf("valid env key %q rejected: %v", envKey, err)
		}
	})
}

func TestHegelArbitraryInputsNeverBypassSafetyInvariants(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		s := hegel.Draw(ht, hegel.Text().MaxSize(128))

		if err := AppName(s); err == nil {
			if strings.ContainsAny(s, "/\\_\n\r\x00 :") || strings.Contains(s, "..") {
				ht.Fatalf("unsafe AppName accepted: %q", s)
			}
		}

		if err := ContainerPath(s); err == nil {
			if !strings.HasPrefix(s, "/") || strings.ContainsAny(s, ":\n\r\x00") {
				ht.Fatalf("unsafe ContainerPath accepted: %q", s)
			}
			for seg := range strings.SplitSeq(s, "/") {
				if seg == ".." {
					ht.Fatalf("ContainerPath with traversal accepted: %q", s)
				}
			}
		}

		if err := RelativePath(s); err == nil {
			if strings.HasPrefix(s, "/") || strings.ContainsAny(s, "\n\r\x00") {
				ht.Fatalf("unsafe RelativePath accepted: %q", s)
			}
			for seg := range strings.SplitSeq(s, "/") {
				if seg == ".." {
					ht.Fatalf("RelativePath with traversal accepted: %q", s)
				}
			}
		}

		if err := Domain(s); err == nil {
			if strings.ContainsAny(s, "/ \t\n\r\x00`\"'") || !strings.Contains(s, ".") {
				ht.Fatalf("unsafe Domain accepted: %q", s)
			}
		}
	})
}

func TestHegelAppSecretPrefixesNeverCollide(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		a := hegel.Draw(ht, hegel.FromRegex(`^[a-z0-9][a-z0-9-]{0,20}$`, true))
		b := hegel.Draw(ht, hegel.FromRegex(`^[a-z0-9][a-z0-9-]{0,20}$`, true))
		ht.Assume(a != b)

		// secrets.PruneUnused matches secrets by prefix "<app>_".
		// Since valid app names cannot contain '_', one app's prefix can never match another app's secret.
		if strings.HasPrefix(b+"_KEY_01234567", a+"_") {
			ht.Fatalf("app %q secret prefix collided with app %q", a, b)
		}
	})
}
