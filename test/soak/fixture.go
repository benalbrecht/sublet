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
	"strconv"
	"strings"
	"sync"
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
			if rawDelay := strings.TrimSpace(os.Getenv("ADDON_BOOT_DELAY")); rawDelay != "" {
				if d, err := time.ParseDuration(rawDelay); err == nil && d > 0 {
					time.Sleep(d)
				}
			}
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
			secSum := sha256.Sum256([]byte(os.Getenv("ADDON_TOKEN")))
			secHex := hex.EncodeToString(secSum[:8])
			cfgHex := "none"
			if b, err := os.ReadFile("/etc/soak/addon.conf"); err == nil {
				sum := sha256.Sum256(b)
				cfgHex = hex.EncodeToString(sum[:])
			}
			respLine := fmt.Sprintf("ADDON_OK:%s:%s\n", secHex, cfgHex)
			for {
				c, err := ln.Accept()
				if err != nil {
					os.Exit(0)
				}
				_, _ = io.WriteString(c, respLine)
				_ = c.Close()
			}
		case "addon-ready":
			c, err := net.DialTimeout("tcp", "127.0.0.1:5432", 2*time.Second)
			if err != nil {
				fmt.Fprintln(os.Stderr, "addon-ready dial:", err)
				os.Exit(1)
			}
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			b, err := io.ReadAll(c)
			_ = c.Close()
			if err != nil || !strings.HasPrefix(string(b), "ADDON_OK") {
				fmt.Fprintf(os.Stderr, "addon-ready unexpected response: %q err=%v\n", string(b), err)
				os.Exit(1)
			}
			os.Exit(0)
		case "addon-fail":
			fmt.Fprintln(os.Stderr, "injected addon health failure")
			os.Exit(1)
		case "cron-check":
			if info, err := os.Stat("/cron-data"); err == nil && info.IsDir() {
				if err := os.WriteFile("/cron-data/marker.txt", []byte("cron-ok"), 0o600); err != nil {
					fmt.Fprintln(os.Stderr, "cron-check write:", err)
					os.Exit(1)
				}
			}
			cfgHex := "none"
			if b, err := os.ReadFile("/etc/soak/cron.conf"); err == nil {
				sum := sha256.Sum256(b)
				cfgHex = hex.EncodeToString(sum[:])
			}
			fmt.Printf("CRON_OK:%s\n", cfgHex)
			os.Exit(0)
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
			qname := "sublet.invalid"
			if len(os.Args) >= 3 && strings.TrimSpace(os.Args[2]) != "" {
				qname = strings.TrimSpace(os.Args[2])
			}
			ns, err := firstResolvNameserver()
			if err != nil {
				fmt.Println("DNS_FAIL:", err)
				os.Exit(1)
			}
			udpRC, err := probeDNSUDP(ns, qname)
			if err != nil {
				fmt.Println("DNS_FAIL: udp:", err)
				os.Exit(1)
			}
			tcpRC, err := probeDNSTCP(ns, qname)
			if err != nil {
				fmt.Println("DNS_FAIL: tcp:", err)
				os.Exit(1)
			}
			fmt.Printf("DNS_OK: ns=%s udp_rcode=%d tcp_rcode=%d\n", ns, udpRC, tcpRC)
			os.Exit(0)
		case "probe-net":
			if len(os.Args) < 4 {
				fmt.Fprintln(os.Stderr, "usage: probe-net <qname> <name>=<addr>...")
				os.Exit(2)
			}
			qname := strings.TrimSpace(os.Args[2])
			specs := os.Args[3:]
			dialResults := make([]string, len(specs))
			dialOK := make([]bool, len(specs))
			var dnsLine string
			var dnsOK bool
			var wg sync.WaitGroup
			for i, spec := range specs {
				wg.Go(func() {
					name, addr, ok := strings.Cut(spec, "=")
					if !ok || name == "" || addr == "" {
						dialResults[i] = fmt.Sprintf("DIAL %s INVALID: %s", spec, spec)
						return
					}
					c, err := net.DialTimeout("tcp", addr, 2*time.Second)
					if err != nil {
						dialOK[i] = true
						dialResults[i] = fmt.Sprintf("DIAL %s BLOCKED: %v", name, err)
						return
					}
					_ = c.Close()
					dialResults[i] = fmt.Sprintf("DIAL %s REACHABLE: %s", name, addr)
				})
			}
			wg.Go(func() {
				ns, err := firstResolvNameserver()
				if err != nil {
					dnsLine = fmt.Sprintf("DNS_FAIL: %v", err)
					return
				}
				udpRC, err := probeDNSUDP(ns, qname)
				if err != nil {
					dnsLine = fmt.Sprintf("DNS_FAIL: udp: %v", err)
					return
				}
				tcpRC, err := probeDNSTCP(ns, qname)
				if err != nil {
					dnsLine = fmt.Sprintf("DNS_FAIL: tcp: %v", err)
					return
				}
				dnsOK = true
				dnsLine = fmt.Sprintf("DNS_OK: ns=%s udp_rcode=%d tcp_rcode=%d", ns, udpRC, tcpRC)
			})
			wg.Wait()
			allOK := dnsOK
			for i, line := range dialResults {
				fmt.Println(line)
				if !dialOK[i] {
					allOK = false
				}
			}
			fmt.Println(dnsLine)
			if !allOK {
				os.Exit(1)
			}
			os.Exit(0)
		}
	}

	ver := os.Getenv("APP_VER")
	if ver == "" {
		ver = "v0"
	}
	failHealth := os.Getenv("FAIL_HEALTH") == "1"
	if os.Getenv("EXIT_ON_BOOT") == "1" {
		fmt.Fprintln(os.Stderr, "injected exit on boot")
		os.Exit(42)
	}
	var allocBuf []byte
	if raw := strings.TrimSpace(os.Getenv("ALLOC_MB")); raw != "" {
		if mb, err := strconv.Atoi(raw); err == nil && mb > 0 {
			allocBuf = make([]byte, mb*1024*1024)
			for i := 0; i < len(allocBuf); i += 4096 {
				allocBuf[i] = byte(i)
			}
		}
	}
	if raw := strings.TrimSpace(os.Getenv("BOOT_DELAY")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			time.Sleep(d)
		}
	}
	ignoreSIGTERM := os.Getenv("IGNORE_SIGTERM") == "1"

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
	var volMu sync.Mutex
	mux.HandleFunc("/vol", func(w http.ResponseWriter, _ *http.Request) {
		b, err := os.ReadFile("/data/marker.txt")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/vol/append", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		seq := strings.TrimSpace(r.URL.Query().Get("seq"))
		if seq == "" || strings.ContainsAny(seq, "\r\n") {
			http.Error(w, "invalid seq", http.StatusBadRequest)
			return
		}
		volMu.Lock()
		defer volMu.Unlock()
		f, err := os.OpenFile("/data/log.txt", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err := io.WriteString(f, seq+"\n"); err != nil {
			_ = f.Close()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := f.Close(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, "ACK:%s\n", seq)
	})
	mux.HandleFunc("/vol/log", func(w http.ResponseWriter, _ *http.Request) {
		b, err := os.ReadFile("/data/log.txt")
		if err != nil {
			if os.IsNotExist(err) {
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		ms := 1500
		if raw := strings.TrimSpace(r.URL.Query().Get("ms")); raw != "" {
			if v, err := strconv.Atoi(raw); err == nil && v >= 0 && v <= 3000 {
				ms = v
			}
		}
		timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
		}
		fmt.Fprintf(w, "SLOW_OK:%s:%dms\n", ver, ms)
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
	mux.HandleFunc("/config", func(w http.ResponseWriter, r *http.Request) {
		b, err := os.ReadFile("/etc/soak/web.conf")
		if err != nil {
			if os.IsNotExist(err) {
				http.NotFound(w, r)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if wf, wErr := os.OpenFile("/etc/soak/web.conf", os.O_WRONLY|os.O_APPEND, 0); wErr == nil {
			_ = wf.Close()
			http.Error(w, "config file unexpectedly writable", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(b)
	})
	mux.HandleFunc("/crash", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "CRASHING\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		go func() {
			time.Sleep(50 * time.Millisecond)
			os.Exit(13)
		}()
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		handleWS(w, r, ver)
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "# TYPE soak_app_info gauge\nsoak_app_info{ver=%q} 1\n", ver)
	})
	mux.HandleFunc("/otlp-emit", func(w http.ResponseWriter, r *http.Request) {
		ep := strings.TrimRight(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), "/")
		if ep == "" {
			http.Error(w, "OTEL_EXPORTER_OTLP_ENDPOINT not set", http.StatusServiceUnavailable)
			return
		}
		svcName := strings.TrimSpace(r.URL.Query().Get("service"))
		if svcName == "" {
			svcName = os.Getenv("OTEL_SERVICE_NAME")
		}
		nowNS := time.Now().UnixNano()
		payload := fmt.Sprintf("{\"resourceSpans\":[{\"resource\":{\"attributes\":[{\"key\":\"service.name\",\"value\":{\"stringValue\":%q}}]},\"scopeSpans\":[{\"spans\":[{\"traceId\":\"0102030405060708\",\"spanId\":\"01020304\",\"name\":\"soak.emit\",\"startTimeUnixNano\":\"%d\",\"endTimeUnixNano\":\"%d\"}]}]}]}",
			svcName, nowNS, nowNS+1_000_000)
		client := &http.Client{Timeout: 3 * time.Second}
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, ep+"/v1/traces", strings.NewReader(payload))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			http.Error(w, fmt.Sprintf("otlp status=%d", resp.StatusCode), http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, "OTLP_OK\n")
	})

	srv := &http.Server{Addr: ":3000", Handler: mux}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		for {
			s := <-sig
			if ignoreSIGTERM && s == syscall.SIGTERM {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
			return
		}
	}()
	if err := srv.ListenAndServe(); err == http.ErrServerClosed {
		<-shutdownDone
	}
	if len(allocBuf) > 0 {
		_ = allocBuf[0]
	}
}

func handleWS(w http.ResponseWriter, r *http.Request, ver string) {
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
		case 0x1, 0x2: // text/binary -> echo ("ver" returns "ver:<APP_VER>")
			resp := payload
			if op == 0x1 && string(payload) == "ver" {
				resp = []byte("ver:" + ver)
			}
			if err := writeWSFrame(conn, op, resp); err != nil {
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

func firstResolvNameserver() (string, error) {
	b, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			return fields[1], nil
		}
	}
	return "", fmt.Errorf("no nameserver entry in /etc/resolv.conf")
}

func buildDNSQuery(id uint16, name string) []byte {
	pkt := make([]byte, 12)
	binary.BigEndian.PutUint16(pkt[0:2], id)
	binary.BigEndian.PutUint16(pkt[2:4], 0x0100) // standard query, RD=1
	binary.BigEndian.PutUint16(pkt[4:6], 1)      // QDCOUNT=1
	for label := range strings.SplitSeq(strings.TrimSuffix(name, "."), ".") {
		if label == "" || len(label) > 63 {
			continue
		}
		pkt = append(pkt, byte(len(label)))
		pkt = append(pkt, []byte(label)...)
	}
	pkt = append(pkt, 0, 0, 1, 0, 1) // root label, QTYPE=A(1), QCLASS=IN(1)
	return pkt
}

func validateDNSReply(resp []byte, wantID uint16) (byte, error) {
	if len(resp) < 12 {
		return 0, fmt.Errorf("short dns reply (%d bytes)", len(resp))
	}
	if gotID := binary.BigEndian.Uint16(resp[0:2]); gotID != wantID {
		return 0, fmt.Errorf("dns tx id mismatch: got 0x%04x want 0x%04x", gotID, wantID)
	}
	if resp[2]&0x80 == 0 {
		return 0, fmt.Errorf("dns reply missing QR flag")
	}
	rcode := resp[3] & 0x0F
	switch rcode {
	case 0, 3, 5: // NOERROR, NXDOMAIN, REFUSED
		return rcode, nil
	default:
		return rcode, fmt.Errorf("unexpected dns rcode %d", rcode)
	}
}

func probeDNSUDP(ns, qname string) (byte, error) {
	const txID = 0x4242
	c, err := net.DialTimeout("udp", net.JoinHostPort(ns, "53"), 3*time.Second)
	if err != nil {
		return 0, err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(buildDNSQuery(txID, qname)); err != nil {
		return 0, err
	}
	buf := make([]byte, 512)
	n, err := c.Read(buf)
	if err != nil {
		return 0, err
	}
	return validateDNSReply(buf[:n], txID)
}

func probeDNSTCP(ns, qname string) (byte, error) {
	const txID = 0x4243
	c, err := net.DialTimeout("tcp", net.JoinHostPort(ns, "53"), 3*time.Second)
	if err != nil {
		return 0, err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	q := buildDNSQuery(txID, qname)
	frame := make([]byte, 2+len(q))
	binary.BigEndian.PutUint16(frame[0:2], uint16(len(q)))
	copy(frame[2:], q)
	if _, err := c.Write(frame); err != nil {
		return 0, err
	}
	var lenBuf [2]byte
	if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
		return 0, err
	}
	respLen := int(binary.BigEndian.Uint16(lenBuf[:]))
	if respLen < 12 || respLen > 4096 {
		return 0, fmt.Errorf("invalid tcp dns reply length %d", respLen)
	}
	resp := make([]byte, respLen)
	if _, err := io.ReadFull(c, resp); err != nil {
		return 0, err
	}
	return validateDNSReply(resp, txID)
}
`

type soakFixtures struct {
	srcDir        string
	multiStageDir string
	multiLayerDir string
	failBuildDir  string
	imageV1       string
	imageV2       string
	buildSeq      int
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
	appBinPath := filepath.Join(srcDir, "app")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", appBinPath, filepath.Join(srcDir, "main.go"))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("compile soak fixture: %w\n%s", err, out)
	}
	if err := os.Chmod(appBinPath, 0o755); err != nil {
		return nil, err
	}
	appBytes, err := os.ReadFile(appBinPath)
	if err != nil {
		return nil, fmt.Errorf("read compiled soak fixture: %w", err)
	}
	dockerfile := "FROM scratch\nCOPY app /app\nUSER 1000:1000\nENTRYPOINT [\"/app\"]\n"
	if err := os.WriteFile(filepath.Join(srcDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return nil, err
	}

	// Offline build variant 1: multi-stage FROM scratch build.
	multiStageDir, err := os.MkdirTemp("", "sublet-soak-multistage-*")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(multiStageDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(multiStageDir, "app"), appBytes, 0o755); err != nil {
		return nil, err
	}
	multiStageDF := "FROM scratch AS stage\nCOPY app /app\nFROM scratch\nCOPY --from=stage /app /app\nUSER 1000:1000\nENTRYPOINT [\"/app\"]\n"
	if err := os.WriteFile(filepath.Join(multiStageDir, "Dockerfile"), []byte(multiStageDF), 0o644); err != nil {
		return nil, err
	}

	// Offline build variant 2: larger multi-layer build (~24 MB across 2 deterministic COPY layers).
	multiLayerDir, err := os.MkdirTemp("", "sublet-soak-multilayer-*")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(multiLayerDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(multiLayerDir, "app"), appBytes, 0o755); err != nil {
		return nil, err
	}
	blob := make([]byte, 12*1024*1024)
	for i := range blob {
		blob[i] = byte(i*31 + 7)
	}
	if err := os.WriteFile(filepath.Join(multiLayerDir, "blob1.bin"), blob, 0o644); err != nil {
		return nil, err
	}
	blob[0] ^= 0xFF
	if err := os.WriteFile(filepath.Join(multiLayerDir, "blob2.bin"), blob, 0o644); err != nil {
		return nil, err
	}
	multiLayerDF := "FROM scratch\nCOPY blob1.bin /blob1.bin\nCOPY blob2.bin /blob2.bin\nCOPY app /app\nUSER 1000:1000\nENTRYPOINT [\"/app\"]\n"
	if err := os.WriteFile(filepath.Join(multiLayerDir, "Dockerfile"), []byte(multiLayerDF), 0o644); err != nil {
		return nil, err
	}

	// Offline build variant 3: deterministic failing build (zero network).
	failBuildDir, err := os.MkdirTemp("", "sublet-soak-failbuild-*")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(failBuildDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(failBuildDir, "Dockerfile"), []byte("FROM scratch\nCOPY nonexistent-file /x\n"), 0o644); err != nil {
		return nil, err
	}

	fx := &soakFixtures{
		srcDir:        srcDir,
		multiStageDir: multiStageDir,
		multiLayerDir: multiLayerDir,
		failBuildDir:  failBuildDir,
	}
	e.t.Cleanup(func() {
		_ = os.RemoveAll(srcDir)
		_ = os.RemoveAll(multiStageDir)
		_ = os.RemoveAll(multiLayerDir)
		_ = os.RemoveAll(failBuildDir)
	})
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
