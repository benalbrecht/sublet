package archtest_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/benalbrecht/sublet/internal/egress"
	"github.com/benalbrecht/sublet/internal/hostsync"
	"github.com/benalbrecht/sublet/internal/quadlet"
	"github.com/benalbrecht/sublet/internal/state"
	"github.com/benalbrecht/sublet/internal/traefik"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
}

func walkProdGoFiles(t *testing.T, dir string, fn func(relPath string, fset *token.FileSet, file *ast.File)) {
	t.Helper()
	root := repoRoot(t)
	target := filepath.Join(root, dir)
	fset := token.NewFileSet()
	err := filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, "_templ.go") {
			return nil
		}
		f, parseErr := parser.ParseFile(fset, p, nil, 0)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", p, parseErr)
		}
		rel, _ := filepath.Rel(root, p)
		fn(rel, fset, f)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
}

func TestBackendBoundary(t *testing.T) {
	forbidden := []string{"pasta:", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "unshare"}
	forbiddenBackendTypes := map[string]bool{
		"Rootless":       true,
		"NewRootless":    true,
		"RootlessConfig": true,
	}
	for _, pkg := range []string{"internal/deploy", "internal/quadlet", "internal/diagnose"} {
		walkProdGoFiles(t, pkg, func(rel string, fset *token.FileSet, file *ast.File) {
			ast.Inspect(file, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.BasicLit:
					if node.Kind != token.STRING {
						return true
					}
					val, err := strconv.Unquote(node.Value)
					if err != nil {
						return true
					}
					for _, bad := range forbidden {
						if strings.Contains(val, bad) {
							pos := fset.Position(node.Pos())
							t.Errorf("%s:%d: backend-specific literal %q leaked into %s", rel, pos.Line, bad, pkg)
						}
					}
				case *ast.SelectorExpr:
					if id, ok := node.X.(*ast.Ident); ok && id.Name == "backend" && forbiddenBackendTypes[node.Sel.Name] {
						pos := fset.Position(node.Pos())
						t.Errorf("%s:%d: concrete backend.%s reference forbidden in %s (use backend.Backend interface)", rel, pos.Line, node.Sel.Name, pkg)
					}
				case *ast.KeyValueExpr:
					if pkg != "internal/deploy" {
						return true
					}
					key, ok := node.Key.(*ast.Ident)
					if !ok || key.Name != "Name" {
						return true
					}
					lit, ok := node.Value.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						return true
					}
					if val, err := strconv.Unquote(lit.Value); err == nil && val == "podman" {
						pos := fset.Position(node.Pos())
						t.Errorf("%s:%d: raw backend.Cmd{Name: \"podman\"} forbidden in internal/deploy (use backend.Backend methods)", rel, pos.Line)
					}
				}
				return true
			})
		})
	}
}

func TestOSRootSandboxing(t *testing.T) {
	rawOSCalls := map[string]bool{
		"ReadFile":  true,
		"WriteFile": true,
		"OpenFile":  true,
		"Remove":    true,
		"RemoveAll": true,
	}
	for _, pkg := range []string{"internal/state", "internal/traefik", "internal/quadlet", "internal/telemetry"} {
		walkProdGoFiles(t, pkg, func(rel string, fset *token.FileSet, file *ast.File) {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				id, ok := sel.X.(*ast.Ident)
				if !ok || id.Name != "os" {
					return true
				}
				if rawOSCalls[sel.Sel.Name] {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d: raw os.%s call forbidden in %s (use *os.Root or internal/atomicfile)", rel, pos.Line, sel.Sel.Name, pkg)
				}
				return true
			})
		})
	}
}

func TestNoOSExitOutsideMain(t *testing.T) {
	for _, dir := range []string{"cmd", "internal", "stats/cmd", "stats/internal"} {
		walkProdGoFiles(t, dir, func(rel string, fset *token.FileSet, file *ast.File) {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				if fn.Recv == nil && fn.Name.Name == "main" {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					if id, ok := sel.X.(*ast.Ident); ok && id.Name == "os" && sel.Sel.Name == "Exit" {
						pos := fset.Position(call.Pos())
						t.Errorf("%s:%d: os.Exit forbidden outside func main()", rel, pos.Line)
					}
					return true
				})
			}
		})
	}
}

func TestNoDeprecatedIsNotExistOrUnixNanoTemp(t *testing.T) {
	for _, dir := range []string{"cmd", "internal", "stats/cmd", "stats/internal"} {
		walkProdGoFiles(t, dir, func(rel string, fset *token.FileSet, file *ast.File) {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "os" && sel.Sel.Name == "IsNotExist" {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d: use errors.Is(err, os.ErrNotExist) instead of os.IsNotExist", rel, pos.Line)
				}
				if sel.Sel.Name == "UnixNano" {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d: UnixNano() forbidden (use internal/atomicfile or crypto/rand for unique names)", rel, pos.Line)
				}
				return true
			})
		})
	}
}

func TestCrossModuleNamingContract(t *testing.T) {
	// Verify quadlet unit naming grammar matches stats cgroup parser expectations (app_<app>_<role>).
	unit := quadlet.WebUnitFile("my-web-app", state.SlotBlue)
	if unit != "app_my-web-app_web-blue.container" {
		t.Fatalf("unexpected web unit name: %q", unit)
	}
	meta, ok := quadlet.ParseUnitFile(unit)
	if !ok || meta.App != "my-web-app" || meta.Role != "web" || meta.Name != "blue" {
		t.Fatalf("ParseUnitFile(%q) = %+v, %v", unit, meta, ok)
	}
	egUnit := quadlet.EgressUnitFile("my-web-app")
	if egUnit != "app_my-web-app_egress.container" {
		t.Fatalf("unexpected egress unit name: %q", egUnit)
	}
	egMeta, ok := quadlet.ParseUnitFile(egUnit)
	if !ok || egMeta.App != "my-web-app" || egMeta.Role != "egress" || egMeta.Name != "" {
		t.Fatalf("ParseUnitFile(%q) = %+v, %v", egUnit, egMeta, ok)
	}

	// Verify Traefik YAML router/service names match stats Traefik parser contract.
	yml, err := traefik.RenderYAML(traefik.RouteConfig{
		App:  "my-web-app",
		Slot: state.SlotGreen,
		Routes: []traefik.Route{{
			Domains:      []string{"my-web-app.example.com"},
			UpstreamPort: 18002,
		}},
	})
	if err != nil {
		t.Fatalf("RenderYAML: %v", err)
	}
	text := string(yml)
	if !strings.Contains(text, "app-my-web-app_0:") || !strings.Contains(text, "app-my-web-app_0-green:") {
		t.Fatalf("Traefik YAML broke stats router/service contract:\n%s", text)
	}
}

func TestLifecycleStateMachineBoundary(t *testing.T) {
	// Production packages outside internal/state must mutate Meta.Status and Meta.Maintenance
	// exclusively through Meta.Apply(state.LifecycleEvent) so no ad-hoc state transitions bypass
	// the authoritative transition table.
	for _, pkg := range []string{"cmd", "internal/deploy", "internal/mcp", "internal/prune"} {
		walkProdGoFiles(t, pkg, func(rel string, fset *token.FileSet, file *ast.File) {
			ast.Inspect(file, func(n ast.Node) bool {
				assign, ok := n.(*ast.AssignStmt)
				if !ok {
					return true
				}
				for _, lhs := range assign.Lhs {
					sel, ok := lhs.(*ast.SelectorExpr)
					if !ok {
						continue
					}
					if sel.Sel.Name == "Status" || sel.Sel.Name == "Maintenance" {
						pos := fset.Position(sel.Pos())
						t.Errorf("%s:%d: direct assignment to .%s forbidden outside internal/state (use meta.Apply(state.Event...))", rel, pos.Line, sel.Sel.Name)
					}
				}
				return true
			})
		})
	}
}

func TestControlPlanePortsDisjointFromAppRange(t *testing.T) {
	checkAddr := func(label, addr string) {
		t.Helper()
		_, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatalf("%s (%q): invalid host:port: %v", label, addr, err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			t.Fatalf("%s (%q): invalid port: %v", label, addr, err)
		}
		if state.IsReservedAppPort(port) {
			t.Errorf("%s port %d collides with app loopback allocation range [%d..%d]",
				label, port, state.MinAppPort, state.MaxAppPort)
		}
	}

	checkAddr("traefik.DefaultAPIAddr", traefik.DefaultAPIAddr)
	checkAddr("egress.DefaultInternalEntryPointAddr", egress.DefaultInternalEntryPointAddr)

	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "packaging", "traefik", "traefik.yml"))
	if err != nil {
		t.Fatalf("read packaging/traefik/traefik.yml: %v", err)
	}
	var cfg struct {
		EntryPoints map[string]struct {
			Address string `yaml:"address"`
		} `yaml:"entryPoints"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse traefik.yml: %v", err)
	}
	for name, ep := range cfg.EntryPoints {
		checkAddr("traefik.yml entryPoints."+name, ep.Address)
	}
}

func TestNFTablesNeverCombinesLimitAndReject(t *testing.T) {
	policy := hostsync.RenderNFTablesPolicy(1001, 1002)
	if err := hostsync.VerifyPolicyText(policy, 1001, 1002, true); err != nil {
		t.Fatalf("rendered nftables policy failed VerifyPolicyText: %v", err)
	}
	failOpen := strings.Replace(policy, "counter reject", "limit rate 5/minute counter reject", 1)
	if err := hostsync.VerifyPolicyText(failOpen, 1001, 1002, true); err == nil {
		t.Fatal("VerifyPolicyText accepted a fail-open policy combining limit and reject")
	}
}

func TestNoBlankDiscardedStateErrors(t *testing.T) {
	// Guard against `_ = store.WithExistingApp(...)` / `_ = tx.ListReleases()` style
	// silent error swallowing on critical state-store operations that errcheck ignores
	// unless check-blank is enabled.
	criticalMethods := map[string]bool{
		"WithAppLock":            true,
		"WithExistingApp":        true,
		"WithEnsuredApp":         true,
		"ListApps":               true,
		"ListReleases":           true,
		"LoadMeta":               true,
		"SaveMeta":               true,
		"StageRelease":           true,
		"CommitDomains":          true,
		"SyncAppDomains":         true,
		"FinalizePurge":          true,
		"FinalizeOrRecoverPurge": true,
		"RecoverPurge":           true,
	}
	for _, pkg := range []string{"cmd", "internal"} {
		walkProdGoFiles(t, pkg, func(rel string, fset *token.FileSet, file *ast.File) {
			ast.Inspect(file, func(n ast.Node) bool {
				assign, ok := n.(*ast.AssignStmt)
				if !ok || len(assign.Rhs) != 1 || len(assign.Lhs) == 0 {
					return true
				}
				lastLHS, ok := assign.Lhs[len(assign.Lhs)-1].(*ast.Ident)
				if !ok || lastLHS.Name != "_" {
					return true
				}
				call, ok := assign.Rhs[0].(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if criticalMethods[sel.Sel.Name] {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d: error from %s() must not be discarded with _", rel, pos.Line, sel.Sel.Name)
				}
				return true
			})
		})
	}
}

var appLockEntrypoints = map[string]bool{
	"WithAppLock":                true,
	"TryWithAppLock":             true,
	"WithExistingApp":            true,
	"WithAppForPurge":            true,
	"WithEnsuredApp":             true,
	"WithEnsuredAppPortsTracked": true,
}

var allocLockMethods = map[string]bool{
	"AcquireRuntimeStoreShared":    true,
	"AcquireRuntimeStoreExclusive": true,
	"ClaimDomains":                 true,
	"CommitDomains":                true,
	"SyncAppDomains":               true,
	"ReleaseDomainClaim":           true,
	"ClearAppDomains":              true,
	"SyncEgressUIDMap":             true,
	"WithEnsuredApp":               true,
	"FinalizePurge":                true,
	"RecoverPurge":                 true,
	"FinalizeOrRecoverPurge":       true,
	"PurgeApp":                     true,
}

func findLockOrderViolations(fset *token.FileSet, file *ast.File) []string {
	var violations []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !appLockEntrypoints[sel.Sel.Name] {
			return true
		}
		for _, arg := range call.Args {
			fnLit, ok := arg.(*ast.FuncLit)
			if !ok || fnLit.Body == nil {
				continue
			}
			ast.Inspect(fnLit.Body, func(inner ast.Node) bool {
				innerCall, ok := inner.(*ast.CallExpr)
				if !ok {
					return true
				}
				innerSel, ok := innerCall.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if allocLockMethods[innerSel.Sel.Name] {
					pos := fset.Position(innerCall.Pos())
					violations = append(violations, strconv.Itoa(pos.Line)+": "+innerSel.Sel.Name+" inside "+sel.Sel.Name)
				}
				return true
			})
		}
		return true
	})
	return violations
}

func TestLockOrderGuard(t *testing.T) {
	// Production packages must never acquire .alloc.lock (directly or via allocator-taking
	// Store methods) inside a per-app lock callback (WithAppLock / WithExistingApp / WithEnsuredApp).
	for _, pkg := range []string{"cmd", "internal"} {
		walkProdGoFiles(t, pkg, func(rel string, fset *token.FileSet, file *ast.File) {
			for _, v := range findLockOrderViolations(fset, file) {
				t.Errorf("%s:%s (lock order violation: .alloc.lock must strictly precede app.lock)", rel, v)
			}
		})
	}

	// Verify the guard catches intentionally inverted acquisitions and permits allocator-first order.
	forbiddenSrc := `package fixture
func bad(s Store) error {
	return s.WithExistingApp("demo", func(tx *AppTx) error {
		_, err := s.ClaimDomains("demo", []string{"a.example.com"})
		return err
	})
}
func badNested(s Store) error {
	return s.WithAppLock("demo", func(tx *AppTx, _ error) error {
		return s.SyncEgressUIDMap()
	})
}
func badStoreLock(s Store) error {
	return s.WithExistingApp("demo", func(tx *AppTx) error {
		_, err := s.AcquireRuntimeStoreShared(nil)
		return err
	})
}
`
	fset := token.NewFileSet()
	badFile, err := parser.ParseFile(fset, "forbidden.go", forbiddenSrc, 0)
	if err != nil {
		t.Fatalf("parse forbidden fixture: %v", err)
	}
	gotBad := findLockOrderViolations(fset, badFile)
	if len(gotBad) != 3 {
		t.Fatalf("forbidden fixture violations = %v, want 3", gotBad)
	}

	permittedSrc := `package fixture
func good(s Store) error {
	claimID, err := s.ClaimDomains("demo", []string{"a.example.com"})
	if err != nil {
		return err
	}
	if err := s.WithExistingApp("demo", func(tx *AppTx) error {
		return tx.SaveMeta(tx.Meta())
	}); err != nil {
		_ = s.ReleaseDomainClaim(claimID)
		return err
	}
	return s.CommitDomains("demo", claimID, []string{"a.example.com"})
}
`
	fsetGood := token.NewFileSet()
	goodFile, err := parser.ParseFile(fsetGood, "permitted.go", permittedSrc, 0)
	if err != nil {
		t.Fatalf("parse permitted fixture: %v", err)
	}
	if gotGood := findLockOrderViolations(fsetGood, goodFile); len(gotGood) != 0 {
		t.Fatalf("permitted fixture unexpectedly flagged: %v", gotGood)
	}
}

func TestNoLincheckInProductionPackages(t *testing.T) {
	const (
		lincheckPkg  = "github.com/benalbrecht/sublet/internal/lincheck"
		porcupinePkg = "github.com/anishathalye/porcupine"
	)
	for _, dir := range []string{"cmd", "internal", "stats/cmd", "stats/internal"} {
		walkProdGoFiles(t, dir, func(rel string, fset *token.FileSet, file *ast.File) {
			normRel := filepath.ToSlash(rel)
			if strings.HasPrefix(normRel, "internal/lincheck/") {
				return
			}
			for _, imp := range file.Imports {
				path, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					continue
				}
				if path == lincheckPkg || strings.HasPrefix(path, lincheckPkg+"/") ||
					path == porcupinePkg || strings.HasPrefix(path, porcupinePkg+"/") {
					pos := fset.Position(imp.Pos())
					t.Errorf("%s:%d: production package must not import test-only checker dependency %q", rel, pos.Line, path)
				}
			}
		})
	}
}
