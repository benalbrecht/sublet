package egress

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseConfigValidAndMultiplexing(t *testing.T) {
	raw := `
[services.keycloak]
target     = "127.0.0.1:18443"
sni        = ["Auth.Example.COM"]
alias      = "Auth.Example.COM"
port       = 443
allow_apps = ["myapp", "wiki"]

[services.gitea]
target     = "192.168.10.60:443"
sni        = ["git.example.com"]
alias      = "git.example.com"
port       = 443
allow_apps = ["myapp"]

[services.shared-pg]
target     = "192.168.10.20:5432"
alias      = "shared-pg"
port       = 5432
allow_apps = ["myapp"]
`
	cfg, err := ParseConfig([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfig failed: %v", err)
	}

	spec := cfg.SpecForApp("myapp")
	if spec == nil {
		t.Fatal("expected sidecar spec for myapp")
	}
	wantAliases := []string{"auth.example.com", "git.example.com", "shared-pg"}
	if strings.Join(spec.Aliases, ",") != strings.Join(wantAliases, ",") {
		t.Fatalf("aliases = %v, want %v", spec.Aliases, wantAliases)
	}
	wantSockets := []string{"sni.sock", "tcp-shared-pg.sock"}
	if strings.Join(spec.Sockets, ",") != strings.Join(wantSockets, ",") {
		t.Fatalf("sockets = %v, want %v", spec.Sockets, wantSockets)
	}
	if len(spec.Routes) != 2 || spec.Routes[0] != (SidecarRoute{Port: 443, SocketName: "sni.sock"}) ||
		spec.Routes[1] != (SidecarRoute{Port: 5432, SocketName: "tcp-shared-pg.sock"}) {
		t.Fatalf("unexpected routes: %+v", spec.Routes)
	}

	if cfg.SpecForApp("other-app") != nil {
		t.Fatal("expected nil spec for unauthorized app")
	}
}

func TestParseConfigRejectsInvalidAndConflicts(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "unknown field",
			toml: "[services.kc]\ntarget='127.0.0.1:443'\nalias='a.example.com'\nport=443\nallow_apps=['app']\nbogus=1\n",
			want: "unknown field",
		},
		{
			name: "missing allow_apps",
			toml: "[services.kc]\ntarget='127.0.0.1:443'\nalias='a.example.com'\nport=443\n",
			want: "allow_apps",
		},
		{
			name: "IP literal SNI",
			toml: "[services.kc]\ntarget='127.0.0.1:443'\nsni=['192.168.1.10']\nalias='a.example.com'\nport=443\nallow_apps=['app']\n",
			want: "IP literals",
		},
		{
			name: "trailing dot SNI",
			toml: "[services.kc]\ntarget='127.0.0.1:443'\nsni=['auth.example.com.']\nalias='a.example.com'\nport=443\nallow_apps=['app']\n",
			want: "trailing dot",
		},
		{
			name: "bad target port",
			toml: "[services.kc]\ntarget='127.0.0.1:99999'\nalias='a.example.com'\nport=443\nallow_apps=['app']\n",
			want: "1..65535",
		},
		{
			name: "duplicate SNI for same app",
			toml: `
[services.kc1]
target='127.0.0.1:18443'
sni=['auth.example.com']
alias='auth.example.com'
port=443
allow_apps=['myapp']
[services.kc2]
target='192.168.10.50:443'
sni=['auth.example.com']
alias='auth.example.com'
port=443
allow_apps=['myapp']
`,
			want: "conflicting services",
		},
		{
			name: "port conflict between TLS and raw TCP for same app",
			toml: `
[services.kc]
target='127.0.0.1:18443'
sni=['auth.example.com']
alias='auth.example.com'
port=443
allow_apps=['myapp']
[services.raw443]
target='192.168.10.50:443'
alias='raw.example.com'
port=443
allow_apps=['myapp']
`,
			want: "conflicting socket mappings",
		},
		{
			name: "two raw TCP services on same port for same app",
			toml: `
[services.pg1]
target='192.168.10.20:5432'
alias='pg1'
port=5432
allow_apps=['myapp']
[services.pg2]
target='192.168.10.21:5432'
alias='pg2'
port=5432
allow_apps=['myapp']
`,
			want: "conflicting socket mappings",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tc.toml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ParseConfig error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestPeekClientHelloSNI(t *testing.T) {
	t.Run("valid TLS 1.3 and fragmented write", func(t *testing.T) {
		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()

		go func() {
			// Trickle a real TLS ClientHello through a 1-byte chunk writer to test fragmentation.
			tlsClient := tls.Client(&chunkedConn{Conn: client, chunkSize: 7}, &tls.Config{
				ServerName:         "Auth.Example.COM",
				InsecureSkipVerify: true,
			})
			_ = tlsClient.Handshake()
		}()

		sni, replay, err := PeekClientHelloSNI(t.Context(), server, 2*time.Second)
		if err != nil {
			t.Fatalf("PeekClientHelloSNI failed: %v", err)
		}
		if sni != "auth.example.com" {
			t.Fatalf("sni = %q, want %q", sni, "auth.example.com")
		}
		if len(replay) < 40 || replay[0] != 0x16 { // TLS handshake record type
			t.Fatalf("unexpected replay buffer len=%d first=%x", len(replay), replay[:min(4, len(replay))])
		}
	})

	t.Run("rejects plaintext HTTP", func(t *testing.T) {
		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()

		go func() {
			_, _ = client.Write([]byte("GET / HTTP/1.1\r\nHost: auth.example.com\r\n\r\n"))
			_ = client.Close()
		}()

		if _, _, err := PeekClientHelloSNI(t.Context(), server, 2*time.Second); err == nil {
			t.Fatal("expected error for plaintext HTTP")
		}
	})

	t.Run("rejects missing SNI", func(t *testing.T) {
		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()

		go func() {
			tlsClient := tls.Client(client, &tls.Config{
				InsecureSkipVerify: true,
			})
			_ = tlsClient.Handshake()
		}()

		if _, _, err := PeekClientHelloSNI(t.Context(), server, 2*time.Second); err == nil {
			t.Fatal("expected error for missing SNI")
		}
	})

	t.Run("rejects oversized garbage", func(t *testing.T) {
		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()

		go func() {
			_, _ = client.Write(bytes.Repeat([]byte{0x16, 0x03, 0x01, 0xff}, 8192))
			_ = client.Close()
		}()

		if _, _, err := PeekClientHelloSNI(t.Context(), server, 2*time.Second); err == nil {
			t.Fatal("expected error for oversized ClientHello")
		}
	})
}

type chunkedConn struct {
	net.Conn
	chunkSize int
}

func (c *chunkedConn) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n := min(len(p), c.chunkSize)
		w, err := c.Conn.Write(p[:n])
		total += w
		if err != nil {
			return total, err
		}
		p = p[n:]
	}
	return total, nil
}

func TestUIDResolverSliceMathAndAutoRefresh(t *testing.T) {
	dir := t.TempDir()
	subuidPath := filepath.Join(dir, "subuid")
	if err := os.WriteFile(subuidPath, []byte("sublet-builder:200000:65536\nsublet-runtime:1000000:65536000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	start, err := ParseRuntimeSubUIDStart(subuidPath, "sublet-runtime")
	if err != nil {
		t.Fatalf("ParseRuntimeSubUIDStart: %v", err)
	}
	if start != 1000000 {
		t.Fatalf("start = %d, want 1000000", start)
	}

	uidDir := filepath.Join(dir, "egress")
	if err := WriteUIDMap(uidDir, map[string]int{"app-a": 1, "app-b": 65537}); err != nil {
		t.Fatalf("WriteUIDMap: %v", err)
	}

	res := NewUIDResolver(start, uidDir)

	// App A: offset 1 => host UIDs [1000000, 1065536)
	if app, ok := res.Lookup(1000000); !ok || app != "app-a" {
		t.Fatalf("Lookup(1000000) = %q, %v; want app-a, true", app, ok)
	}
	if app, ok := res.Lookup(1065535); !ok || app != "app-a" {
		t.Fatalf("Lookup(1065535) = %q, %v; want app-a, true", app, ok)
	}
	// App B: offset 65537 => host UIDs [1065536, 1131072)
	if app, ok := res.Lookup(1065536); !ok || app != "app-b" {
		t.Fatalf("Lookup(1065536) = %q, %v; want app-b, true", app, ok)
	}
	// Host UID outside slices rejected
	if _, ok := res.Lookup(999999); ok {
		t.Fatal("expected unknown for UID 999999")
	}

	// Deploy a third app -> auto-refresh on cache miss without restart
	time.Sleep(10 * time.Millisecond)
	if err := WriteUIDMap(uidDir, map[string]int{"app-a": 1, "app-b": 65537, "app-c": 131073}); err != nil {
		t.Fatalf("WriteUIDMap update: %v", err)
	}
	if app, ok := res.Lookup(1131072); !ok || app != "app-c" {
		t.Fatalf("Lookup(1131072) after refresh = %q, %v; want app-c, true", app, ok)
	}
}

func makeSelfSignedCert(t *testing.T, dnsName string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func TestDaemonEndToEndSNIRawTCPAndReload(t *testing.T) {
	// Start mock HTTPS Keycloak backend on loopback.
	cert, pool := makeSelfSignedCert(t, "auth.example.com")
	tlsLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer tlsLn.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/realms/main/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"issuer":"https://auth.example.com/realms/main"}`)
	})
	httpSrv := &http.Server{Handler: mux}
	go func() { _ = httpSrv.Serve(tlsLn) }()
	defer httpSrv.Close()

	// Start mock raw TCP echo backend (e.g. Postgres).
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcpLn.Close()
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	// Use short /tmp socket dir so macOS 104-char AF_UNIX path limit never trips.
	//nolint:usetesting // t.TempDir() on macOS exceeds the 104-byte sockaddr_un path limit.
	sockDir, err := os.MkdirTemp("/tmp", "sublet-eg-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)

	cfgPath := filepath.Join(t.TempDir(), "egress.toml")
	cfgBody := `
[services.keycloak]
target     = "` + tlsLn.Addr().String() + `"
sni        = ["auth.example.com"]
alias      = "auth.example.com"
port       = 443
allow_apps = ["app-a"]

[services.shared-pg]
target     = "` + tcpLn.Addr().String() + `"
alias      = "shared-pg"
port       = 5432
allow_apps = ["app-a"]
`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o640); err != nil {
		t.Fatal(err)
	}

	var currentUID atomic.Uint32
	currentUID.Store(1000000) // app-a

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d := &Daemon{
		ConfigPath: cfgPath,
		SocketDir:  sockDir,
		ResolveUID: func(uid uint32) (string, bool) {
			switch uid {
			case 1000000:
				return "app-a", true
			case 1065536:
				return "app-b", true
			default:
				return "", false
			}
		},
		PeerUIDFunc: func(*net.UnixConn) (uint32, error) {
			return currentUID.Load(), nil
		},
		Logger: slog.New(slog.DiscardHandler),
	}
	if err := d.Start(ctx); err != nil {
		t.Fatalf("Daemon.Start: %v", err)
	}
	defer d.Shutdown()

	dialOverSNISock := func(serverName string) (*http.Response, error) {
		client := &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(sockDir, SNISocketName))
				},
				TLSClientConfig: &tls.Config{
					ServerName: serverName,
					RootCAs:    pool,
				},
			},
		}
		return client.Get("https://" + serverName + "/realms/main/.well-known/openid-configuration")
	}

	// 1. Authorized app-a + allowed SNI => succeeds with full TLS verification.
	resp, err := dialOverSNISock("auth.example.com")
	if err != nil {
		t.Fatalf("authorized app-a HTTPS failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "https://auth.example.com/realms/main") {
		t.Fatalf("unexpected HTTPS response: status=%d body=%s", resp.StatusCode, body)
	}

	// 2. Authorized app-a + disallowed SNI => rejected.
	if resp, err := dialOverSNISock("other.example.com"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected disallowed SNI to fail")
	}

	// 3. Unauthorized app-b + valid SNI => rejected by SO_PEERCRED.
	currentUID.Store(1065536) // app-b
	if resp, err := dialOverSNISock("auth.example.com"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected unauthorized app-b to fail")
	}

	// 4. Raw TCP: app-b rejected, app-a succeeds.
	rawSock := filepath.Join(sockDir, TCPSocketPrefix+"shared-pg.sock")
	cB, err := net.Dial("unix", rawSock)
	if err != nil {
		t.Fatalf("dial raw sock as app-b: %v", err)
	}
	_, _ = cB.Write([]byte("ping"))
	buf := make([]byte, 16)
	_ = cB.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	n, _ := cB.Read(buf)
	_ = cB.Close()
	if n > 0 {
		t.Fatalf("expected app-b raw TCP connection to be closed with 0 bytes, got %q", buf[:n])
	}

	currentUID.Store(1000000) // app-a
	cA, err := net.Dial("unix", rawSock)
	if err != nil {
		t.Fatalf("dial raw sock as app-a: %v", err)
	}
	if _, err := cA.Write([]byte("hello-pg")); err != nil {
		t.Fatal(err)
	}
	if uc, ok := cA.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}
	echoed, err := io.ReadAll(cA)
	_ = cA.Close()
	if err != nil || string(echoed) != "hello-pg" {
		t.Fatalf("raw TCP echo = %q, err=%v; want hello-pg", echoed, err)
	}

	// 5. Invalid reload preserves existing active policy.
	if err := os.WriteFile(cfgPath, []byte("not valid toml ====\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := d.Reload(ctx); err == nil {
		t.Fatal("expected Reload to fail on invalid TOML")
	}
	resp, err = dialOverSNISock("auth.example.com")
	if err != nil {
		t.Fatalf("expected previous policy to remain active after failed reload: %v", err)
	}
	_ = resp.Body.Close()

	// 6. Valid reload grants app-b access immediately.
	cfgBody2 := strings.ReplaceAll(cfgBody, `allow_apps = ["app-a"]`, `allow_apps = ["app-a", "app-b"]`)
	if err := os.WriteFile(cfgPath, []byte(cfgBody2), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := d.Reload(ctx); err != nil {
		t.Fatalf("Reload valid config: %v", err)
	}
	currentUID.Store(1065536) // app-b
	resp, err = dialOverSNISock("auth.example.com")
	if err != nil {
		t.Fatalf("expected app-b to succeed after reload: %v", err)
	}
	_ = resp.Body.Close()
}
