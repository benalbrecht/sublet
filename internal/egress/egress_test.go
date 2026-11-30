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
	"encoding/binary"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseConfigValidAndMultiplexing(t *testing.T) {
	raw := `
[services.keycloak]
target     = "127.0.0.1:17443"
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
	wantDirs := []string{"sni", "tcp-shared-pg"}
	if strings.Join(spec.SocketDirs, ",") != strings.Join(wantDirs, ",") {
		t.Fatalf("socketDirs = %v, want %v", spec.SocketDirs, wantDirs)
	}
	if len(spec.Routes) != 2 ||
		spec.Routes[0] != (SidecarRoute{Port: 443, SocketRelPath: "sni/sni.sock"}) ||
		spec.Routes[1] != (SidecarRoute{Port: 5432, SocketRelPath: "tcp-shared-pg/tcp.sock"}) {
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
			name: "whitespace target host",
			toml: "[services.kc]\ntarget='   :443'\nalias='a.example.com'\nport=443\nallow_apps=['app']\n",
			want: "empty or padded host",
		},
		{
			name: "cloud metadata target",
			toml: "[services.meta]\ntarget='169.254.169.254:80'\nalias='meta'\nport=80\nallow_apps=['app']\n",
			want: "cloud metadata",
		},
		{
			name: "traefik admin API target",
			toml: "[services.tapi]\ntarget='127.0.0.1:18000'\nalias='tapi'\nport=18000\nallow_apps=['app']\n",
			want: "traefik admin API",
		},
		{
			name: "localhost traefik admin API target",
			toml: "[services.tapi]\ntarget='localhost:18000'\nalias='tapi'\nport=18000\nallow_apps=['app']\n",
			want: "traefik admin API",
		},
		{
			name: "duplicate SNI for same app",
			toml: `
[services.kc1]
target='127.0.0.1:17443'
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
target='127.0.0.1:17443'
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

// buildMinimalClientHello builds a valid TLS 1.2 ClientHello with an exact wire-level SNI
// string (bypassing Go tls.Client's trailing-dot stripping).
func buildMinimalClientHello(rawSNI string) []byte {
	var body bytes.Buffer
	body.Write([]byte{0x03, 0x03})             // legacy_version TLS 1.2
	body.Write(make([]byte, 32))               // random
	body.WriteByte(0)                          // session_id len
	body.Write([]byte{0x00, 0x02, 0x13, 0x01}) // cipher_suites (TLS_AES_128_GCM_SHA256)
	body.Write([]byte{0x01, 0x00})             // compression_methods (null)

	// SNI extension (0x0000)
	nameBytes := []byte(rawSNI)
	var sniList bytes.Buffer
	sniList.WriteByte(0x00) // host_name
	_ = binary.Write(&sniList, binary.BigEndian, uint16(len(nameBytes)))
	sniList.Write(nameBytes)

	var sniExtData bytes.Buffer
	_ = binary.Write(&sniExtData, binary.BigEndian, uint16(sniList.Len()))
	sniExtData.Write(sniList.Bytes())

	var exts bytes.Buffer
	_ = binary.Write(&exts, binary.BigEndian, uint16(0x0000))
	_ = binary.Write(&exts, binary.BigEndian, uint16(sniExtData.Len()))
	exts.Write(sniExtData.Bytes())

	_ = binary.Write(&body, binary.BigEndian, uint16(exts.Len()))
	body.Write(exts.Bytes())

	var hs bytes.Buffer
	hs.WriteByte(0x01) // ClientHello
	n := body.Len()
	hs.Write([]byte{byte(n >> 16), byte(n >> 8), byte(n)})
	hs.Write(body.Bytes())

	var rec bytes.Buffer
	rec.Write([]byte{0x16, 0x03, 0x01}) // Handshake record, TLS 1.0 record layer
	_ = binary.Write(&rec, binary.BigEndian, uint16(hs.Len()))
	rec.Write(hs.Bytes())
	return rec.Bytes()
}

func TestPeekClientHelloSNI(t *testing.T) {
	t.Run("valid TLS 1.3 and fragmented write", func(t *testing.T) {
		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()

		go func() {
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
		if len(replay) < 40 || replay[0] != 0x16 {
			t.Fatalf("unexpected replay buffer len=%d first=%x", len(replay), replay[:min(4, len(replay))])
		}
	})

	t.Run("rejects wire-level trailing dot SNI", func(t *testing.T) {
		// Sanity-check that our synthetic ClientHello without trailing dot succeeds.
		s1, c1 := net.Pipe()
		defer s1.Close()
		defer c1.Close()
		go func() {
			_, _ = c1.Write(buildMinimalClientHello("auth.example.com"))
			_ = c1.Close()
		}()
		got, _, err := PeekClientHelloSNI(t.Context(), s1, 2*time.Second)
		if err != nil || got != "auth.example.com" {
			t.Fatalf("valid synthetic ClientHello = (%q, %v), want (auth.example.com, nil)", got, err)
		}

		// Verify crypto/tls Server rejects a wire-level trailing dot SNI fail-closed.
		rawDotHello := buildMinimalClientHello("auth.example.com.")

		server, client := net.Pipe()
		defer server.Close()
		defer client.Close()

		go func() {
			_, _ = client.Write(rawDotHello)
			_ = client.Close()
		}()

		if _, _, err := PeekClientHelloSNI(t.Context(), server, 2*time.Second); err == nil {
			t.Fatal("expected trailing dot ClientHello to be rejected")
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

func TestUIDResolverSliceMathReuseProtectionAndBounds(t *testing.T) {
	dir := t.TempDir()
	subuidPath := filepath.Join(dir, "subuid")
	if err := os.WriteFile(subuidPath, []byte("sublet-builder:200000:65536\nsublet-runtime:1000000:65536000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	start, count, err := ParseRuntimeSubUIDRange(subuidPath, "sublet-runtime")
	if err != nil {
		t.Fatalf("ParseRuntimeSubUIDRange: %v", err)
	}
	if start != 1000000 || count != 65536000 {
		t.Fatalf("range = (%d, %d), want (1000000, 65536000)", start, count)
	}

	uidDir := filepath.Join(dir, "egress")
	if err := writeUIDMapWithGen(uidDir, 1, map[string]int{"app-a": 1, "app-b": 65537}); err != nil {
		t.Fatalf("WriteUIDMap: %v", err)
	}

	res := NewUIDResolver(start, count, uidDir)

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

	// Regression: UID slice recycled from app-a to app-z (SAME byte length, SAME mtime forced!)
	// Lookup MUST NOT return stale cached "app-a" — inode change must trigger reload.
	umPath := filepath.Join(uidDir, UIDMapFileName)
	fiBefore, err := os.Stat(umPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeUIDMapWithGen(uidDir, 2, map[string]int{"app-z": 1, "app-b": 65537}); err != nil {
		t.Fatalf("WriteUIDMap recycle: %v", err)
	}
	// Pin mtime back to fiBefore.ModTime() to verify inode detection catches same-tick equal-size swaps.
	_ = os.Chtimes(umPath, fiBefore.ModTime(), fiBefore.ModTime())
	if app, ok := res.Lookup(1000000); !ok || app != "app-z" {
		t.Fatalf("Lookup(1000000) after UID reuse = %q, %v; want app-z, true (must not impersonate app-a)", app, ok)
	}

	// Fail closed on overlapping slices.
	if err := writeUIDMapWithGen(uidDir, 3, map[string]int{"app-1": 1, "app-2": 100}); err != nil {
		t.Fatal(err)
	}
	if app, ok := res.Lookup(1000000); ok {
		t.Fatalf("expected overlapping uidmap to fail closed, got %q", app)
	}

	// Fail closed on slice exceeding sublet-runtime's subuid count.
	if err := writeUIDMapWithGen(uidDir, 4, map[string]int{"app-oob": 65536001}); err != nil {
		t.Fatal(err)
	}
	if app, ok := res.Lookup(1000000 + 65536000); ok {
		t.Fatalf("expected out-of-bounds uidmap to fail closed, got %q", app)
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

func TestDaemonEndToEndSNIRawTCPRevocationLimitsAndNotify(t *testing.T) {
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

	// Start mock raw TCP echo backend (holds connections open until client closes).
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

	var (
		notifyMu sync.Mutex
		notifies []string
	)
	recordNotify := func(s string) error {
		notifyMu.Lock()
		notifies = append(notifies, s)
		notifyMu.Unlock()
		return nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d := &Daemon{
		ConfigPath:     cfgPath,
		SocketDir:      sockDir,
		MaxConnsPerApp: 2,
		NotifyFunc:     recordNotify,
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

	sniSockPath := filepath.Join(sockDir, SNISocketDirName, SNISocketName)
	rawSockPath := filepath.Join(sockDir, TCPSocketPrefix+"shared-pg", TCPSocketFileName)

	dialOverSNISock := func(serverName string) (*http.Response, error) {
		client := &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{
				DisableKeepAlives: true,
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", sniSockPath)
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
	cB, err := net.Dial("unix", rawSockPath)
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
	cA, err := net.Dial("unix", rawSockPath)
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

	// Wait for prior app-a handler goroutines to run their deferred releaseConn before
	// exercising the strict MaxConnsPerApp=2 boundary.
	waitDeadline := time.Now().Add(2 * time.Second)
	for {
		d.mu.Lock()
		active := d.appConnCounts["app-a"]
		d.mu.Unlock()
		if active == 0 {
			break
		}
		if time.Now().After(waitDeadline) {
			t.Fatalf("timed out waiting for app-a active connections to drain (still %d)", active)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 5. Per-app connection limit (MaxConnsPerApp=2): hold 2 open raw TCP connections, 3rd denied.
	held1, err := net.Dial("unix", rawSockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer held1.Close()
	if _, err := held1.Write([]byte("1")); err != nil {
		t.Fatal(err)
	}
	b1 := make([]byte, 1)
	if _, err := io.ReadFull(held1, b1); err != nil {
		t.Fatal(err)
	}

	held2, err := net.Dial("unix", rawSockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer held2.Close()
	if _, err := held2.Write([]byte("2")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(held2, b1); err != nil {
		t.Fatal(err)
	}

	c3, err := net.Dial("unix", rawSockPath)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c3.Write([]byte("3"))
	_ = c3.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	n3, _ := c3.Read(buf)
	_ = c3.Close()
	if n3 > 0 {
		t.Fatalf("expected 3rd concurrent connection to be rejected by MaxConnsPerApp=2, got %q", buf[:n3])
	}

	// 6. Invalid reload preserves existing active policy and held sessions.
	if err := os.WriteFile(cfgPath, []byte("not valid toml ====\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := d.Reload(ctx); err == nil {
		t.Fatal("expected Reload to fail on invalid TOML")
	}

	// 7. Valid reload revoking app-a from shared-pg immediately terminates held1 & held2.
	cfgRevoked := `
[services.keycloak]
target     = "` + tlsLn.Addr().String() + `"
sni        = ["auth.example.com"]
alias      = "auth.example.com"
port       = 443
allow_apps = ["app-a", "app-b"]

[services.shared-pg]
target     = "` + tcpLn.Addr().String() + `"
alias      = "shared-pg"
port       = 5432
allow_apps = ["app-b"]
`
	if err := os.WriteFile(cfgPath, []byte(cfgRevoked), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := d.Reload(ctx); err != nil {
		t.Fatalf("Reload revoking app-a: %v", err)
	}
	_ = held1.SetReadDeadline(time.Now().Add(time.Second))
	if _, rErr := held1.Read(b1); rErr == nil {
		t.Fatal("expected active held1 session to be closed immediately after revocation reload")
	}
	_ = held2.SetReadDeadline(time.Now().Add(time.Second))
	if _, rErr := held2.Read(b1); rErr == nil {
		t.Fatal("expected active held2 session to be closed immediately after revocation reload")
	}

	// app-b now succeeds on HTTPS.
	currentUID.Store(1065536) // app-b
	resp, err = dialOverSNISock("auth.example.com")
	if err != nil {
		t.Fatalf("expected app-b to succeed after reload: %v", err)
	}
	_ = resp.Body.Close()

	// 8. Verify sd_notify sequence included READY=1 and RELOADING=1 with MONOTONIC_USEC.
	notifyMu.Lock()
	joined := strings.Join(notifies, "\n---\n")
	notifyMu.Unlock()
	for _, want := range []string{"READY=1", "RELOADING=1\nMONOTONIC_USEC="} {
		if !strings.Contains(joined, want) {
			t.Errorf("sd_notify log missing %q:\n%s", want, joined)
		}
	}

	// 9. Preserved socket dir survives Shutdown + new Daemon start (same directory inode).
	sniSubDir := filepath.Join(sockDir, SNISocketDirName)
	dirBefore, err := os.Stat(sniSubDir)
	if err != nil {
		t.Fatal(err)
	}
	inoBefore, hasIno := fileInode(dirBefore)

	// Concurrent Reload vs Shutdown race test (must never panic or deadlock).
	var raceWG sync.WaitGroup
	raceWG.Go(func() { _ = d.Reload(ctx) })
	raceWG.Go(func() { d.Shutdown() })
	raceWG.Wait()

	dirAfter, err := os.Stat(sniSubDir)
	if err != nil {
		t.Fatalf("expected preserved sni subdir to survive Shutdown: %v", err)
	}
	if inoAfter, ok := fileInode(dirAfter); hasIno && ok && inoBefore != inoAfter {
		t.Fatalf("sni subdir inode changed across Shutdown: %d != %d", inoBefore, inoAfter)
	}
}

func TestDefaultDialerControlBlocksMetadataAndTraefikAPI(t *testing.T) {
	blocked := []string{
		"169.254.169.254:80",
		"[::ffff:169.254.169.254]:80",
		"[fd00:ec2::254]:80",
		"127.0.0.1:18000",
		"[::1]:18000",
		"0.0.0.0:18000",
		"[::]:18000",
	}
	for _, addr := range blocked {
		if err := defaultDialerControl("tcp", addr, nil); err == nil {
			t.Errorf("defaultDialerControl(%q) = nil, want error", addr)
		}
	}
	allowed := []string{
		"127.0.0.1:17443",
		"192.168.10.50:443",
		"192.168.10.20:5432",
		"[fd12:3456::1]:443",
	}
	for _, addr := range allowed {
		if err := defaultDialerControl("tcp", addr, nil); err != nil {
			t.Errorf("defaultDialerControl(%q) = %v, want nil", addr, err)
		}
	}
}

func TestRevokeDisallowedSessionsConcurrentAttachRace(t *testing.T) {
	d := &Daemon{}
	d.initDefaultsLocked()
	d.state = stateRunning

	allowCfg, err := ParseConfig([]byte(`
[services.pg]
target     = "192.168.10.20:5432"
alias      = "pg"
port       = 5432
allow_apps = ["app-a"]
`))
	if err != nil {
		t.Fatal(err)
	}
	allowSnap := compilePolicy(allowCfg)
	denySnap := compilePolicy(&Config{})
	d.policy.Store(allowSnap)

	var wg sync.WaitGroup
	for range 32 {
		c1, c2 := net.Pipe()
		u1, u2 := net.Pipe()
		sess, ok, _ := d.registerSession(TCPSocketPrefix+"pg", c1)
		if !ok {
			t.Fatal("registerSession failed")
		}
		if ok, _ := d.authorizeSession(sess, "app-a", "pg", "", "192.168.10.20:5432"); !ok {
			t.Fatal("authorizeSession failed")
		}
		wg.Go(func() {
			defer func() {
				d.unregisterSession(sess)
				_ = c1.Close()
				_ = c2.Close()
				_ = u1.Close()
				_ = u2.Close()
			}()
			_ = d.attachUpstream(sess, u1)
		})
		wg.Go(func() {
			d.revokeDisallowedSessions(denySnap)
		})
	}
	wg.Wait()
}
