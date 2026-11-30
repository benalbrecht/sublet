//go:build linux && podman && soak

package soak_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// fixtureMainGo is compiled once into a tiny static Go FROM scratch binary that
// serves HTTP + stdlib RFC 6455 WebSocket + healthcheck + volume persistence,
// and also acts as release-hook, worker, and Tier 3 isolation/IPv6/DNS probe.
const fixtureMainGo = `package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) >= 2 {
		switch os.Args[1] {
		case "release-ok":
			fmt.Println("release-ok")
			os.Exit(0)
		case "release-fail":
			fmt.Fprintln(os.Stderr, "injected release failure")
			os.Exit(1)
		case "worker":
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
			fmt.Println("worker started")
			<-sig
			os.Exit(0)
		case "addon":
			ln, err := net.Listen("tcp", ":5432")
			if err != nil {
				fmt.Fprintln(os.Stderr, "addon listen:", err)
				os.Exit(1)
			}
			go func() {
				sig := make(chan os.Signal, 1)
				signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
				<-sig
				_ = ln.Close()
			}()
			for {
				c, err := ln.Accept()
				if err != nil {
					os.Exit(0)
				}
				_, _ = io.WriteString(c, "ADDON_OK\n")
				_ = c.Close()
			}
		case "uds-dial":
			if len(os.Args) < 3 {
				os.Exit(2)
			}
			c, err := net.DialTimeout("unix", os.Args[2], 2*time.Second)
			if err != nil {
				fmt.Println("UDS_DENIED:", err)
				os.Exit(1)
			}
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			_, _ = io.WriteString(c, "GET / HTTP/1.0\r\n\r\n")
			buf := make([]byte, 32)
			n, rerr := c.Read(buf)
			_ = c.Close()
			if rerr != nil || n == 0 {
				fmt.Println("UDS_DENIED:", rerr)
				os.Exit(1)
			}
			fmt.Println("UDS_OK:", string(buf[:n]))
			os.Exit(0)
		case "dial":
			if len(os.Args) < 3 {
				os.Exit(2)
			}
			c, err := net.DialTimeout("tcp", os.Args[2], 2*time.Second)
			if err != nil {
				fmt.Println("BLOCKED:", err)
				os.Exit(1)
			}
			_ = c.Close()
			fmt.Println("REACHABLE:", os.Args[2])
			os.Exit(0)
		case "read":
			if len(os.Args) < 3 {
				os.Exit(2)
			}
			b, err := os.ReadFile(os.Args[2])
			if err != nil {
				fmt.Println("EACCES:", err)
				os.Exit(1)
			}
			fmt.Println("READ:", string(b))
			os.Exit(0)
		case "dns":
			if len(os.Args) < 3 {
				os.Exit(2)
			}
			addrs, err := net.LookupHost(os.Args[2])
			if err != nil || len(addrs) == 0 {
				fmt.Println("DNS_FAIL:", err)
				os.Exit(1)
			}
			fmt.Println("DNS_OK:", strings.Join(addrs, ","))
			os.Exit(0)
		}
	}

	ver := os.Getenv("APP_VER")
	if ver == "" {
		ver = "v0"
	}
	failHealth := os.Getenv("FAIL_HEALTH") == "1"

	// Touch volume marker if /data is mounted.
	if info, err := os.Stat("/data"); err == nil && info.IsDir() {
		marker := "/data/marker.txt"
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			_ = os.WriteFile(marker, []byte("init-"+ver), 0o600)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if failHealth {
			http.Error(w, "unhealthy", http.StatusInternalServerError)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		sum := sha256.Sum256([]byte(os.Getenv("API_KEY")))
		fmt.Fprintf(w, "%s:%s", ver, hex.EncodeToString(sum[:8]))
	})
	mux.HandleFunc("/vol", func(w http.ResponseWriter, _ *http.Request) {
		b, err := os.ReadFile("/data/marker.txt")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/caps", func(w http.ResponseWriter, _ *http.Request) {
		b, err := os.ReadFile("/proc/self/status")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var nnp, capEff string
		for line := range strings.SplitSeq(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "NoNewPrivs:"); ok {
				nnp = strings.TrimSpace(v)
			} else if v, ok := strings.CutPrefix(line, "CapEff:"); ok {
				capEff = strings.TrimSpace(v)
			}
		}
		fmt.Fprintf(w, "NoNewPrivs=%s CapEff=%s\n", nnp, capEff)
	})
	mux.HandleFunc("/addon", func(w http.ResponseWriter, _ *http.Request) {
		c, err := net.DialTimeout("tcp", "cache:5432", 2*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = c.Close() }()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		b, err := io.ReadAll(c)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/ws", handleWS)

	srv := &http.Server{Addr: ":3000", Handler: mux}
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	_ = srv.ListenAndServe()
}

func handleWS(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "missing websocket key", http.StatusBadRequest)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()

	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(h[:])
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n")
	if err := rw.Flush(); err != nil {
		return
	}

	br := bufio.NewReader(rw)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		op, payload, err := readWSFrame(br)
		if err != nil {
			return
		}
		switch op {
		case 0x8: // close
			_ = writeWSFrame(conn, 0x8, nil)
			return
		case 0x9: // ping -> pong
			if err := writeWSFrame(conn, 0xA, payload); err != nil {
				return
			}
		case 0x1, 0x2: // text/binary -> echo
			if err := writeWSFrame(conn, op, payload); err != nil {
				return
			}
		}
	}
}

func readWSFrame(r io.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	op := hdr[0] & 0x0F
	masked := hdr[1]&0x80 != 0
	n := uint64(hdr[1] & 0x7F)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	if n > 64*1024 {
		return 0, nil, fmt.Errorf("frame too large")
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return op, payload, nil
}

func writeWSFrame(w io.Writer, op byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|op)
	switch {
	case len(payload) < 126:
		hdr = append(hdr, byte(len(payload)))
	default:
		hdr = append(hdr, 126, byte(len(payload)>>8), byte(len(payload)))
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}
`

type soakFixtures struct {
	srcDir   string
	imageV1  string
	imageV2  string
	buildSeq int
}

func (e *soakEnv) buildFixtures(ctx context.Context) (*soakFixtures, error) {
	srcDir, err := os.MkdirTemp("", "sublet-soak-src-*")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(srcDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(fixtureMainGo), 0o644); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(srcDir, "app"), filepath.Join(srcDir, "main.go"))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("compile soak fixture: %w\n%s", err, out)
	}
	if err := os.Chmod(filepath.Join(srcDir, "app"), 0o755); err != nil {
		return nil, err
	}
	dockerfile := "FROM scratch\nCOPY app /app\nUSER 1000:1000\nENTRYPOINT [\"/app\"]\n"
	if err := os.WriteFile(filepath.Join(srcDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return nil, err
	}

	fx := &soakFixtures{srcDir: srcDir}
	var err1 error
	// Tag the shared pre-baked fixture images outside `localhost/sublet-*` so `sublet _prune --role runtime`
	// never reclaims them after the 10-minute grace window (full `_build` chaos ops still exercise `localhost/sublet-*` pruning).
	fx.imageV1, err1 = e.buildAndPullImage(ctx, "soak-base", "v1", "localhost/soak-fixture:v1", srcDir)
	if err1 != nil {
		return nil, fmt.Errorf("bake fixture v1: %w", err1)
	}
	fx.imageV2, err1 = e.buildAndPullImage(ctx, "soak-base", "v2", "localhost/soak-fixture:v2", srcDir)
	if err1 != nil {
		return nil, fmt.Errorf("bake fixture v2: %w", err1)
	}
	return fx, nil
}

// buildAndPullImage runs the full sublet-builder -> /var/lib/sublet/oci-stage -> sublet-runtime handoff
// and cleans up the ephemeral stage dir immediately.
func (e *soakEnv) buildAndPullImage(ctx context.Context, app, tag, runtimeTag, srcDir string) (string, error) {
	out, _, err := e.runAs(ctx, "sublet-builder", "", e.subletBin, "_build", "--app", app, "--tag", tag, "--src", srcDir)
	if err != nil {
		return "", fmt.Errorf("_build %s:%s: %w", app, tag, err)
	}
	var bres struct {
		Image     string `json:"image"`
		StageName string `json:"stage_name"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &bres); err != nil {
		return "", fmt.Errorf("parse _build json: %w (%s)", err, out)
	}
	if bres.Image == "" || bres.StageName == "" {
		return "", fmt.Errorf("incomplete _build response: %s", out)
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _, _ = e.runAs(cleanCtx, "sublet-builder", "", e.subletBin, "_build", "--cleanup", bres.StageName)
	}()

	// Pull staged image into sublet-runtime's local store so pre-baked images deploy with --local.
	if runtimeTag == "" {
		runtimeTag = bres.Image
	}
	stageDir := filepath.Join("/var/lib/sublet/oci-stage", bres.StageName)
	pullScript := fmt.Sprintf(`set -eu; export XDG_RUNTIME_DIR=/run/user/$(id -u); id="$(podman pull -q "dir:%s" | tail -n 1)"; podman tag "$id" %q`, stageDir, runtimeTag)
	if _, stderr, err := e.runAs(ctx, "sublet-runtime", "", "bash", "-c", pullScript); err != nil {
		return "", fmt.Errorf("pull staged %s into runtime: %w (%s)", bres.StageName, err, stderr)
	}
	return runtimeTag, nil
}
