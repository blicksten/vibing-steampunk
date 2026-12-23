package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// The gateway's start-up of vsp sends nothing to ADT: basic auth from the
// environment, no browser, SAML, SSO or cookie flags, keep-alive off. A real
// vsp process runs initialize, tools/list and one verify_login call, then
// shuts down when stdin closes; the ADT endpoint must see no request at all,
// and the fake RFC gateway exactly one dial.
func TestVerifyLoginStartup_NoADTRequest(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the go tool is needed to build vsp: %v", err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "vsp")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command(gobin, "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	var adtMu sync.Mutex
	var adtRequests []string
	adt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		adtMu.Lock()
		adtRequests = append(adtRequests, r.Method+" "+r.URL.Path)
		adtMu.Unlock()
		http.Error(w, "unexpected ADT request", http.StatusServiceUnavailable)
	}))
	defer adt.Close()

	port, gatewayDials := startupFakeGateway(t)

	work := filepath.Join(dir, "work")
	home := filepath.Join(dir, "home")
	for _, d := range []string{work, home} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	systems := fmt.Sprintf(`{"systems": {"own": {"url": %q, "client": "001",
	  "rfc_host": "127.0.0.1", "rfc_sysnr": "00", "rfc_port": %d}}}`, adt.URL, port)
	if err := os.WriteFile(filepath.Join(work, ".vsp.json"), []byte(systems), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, bin, "--mode", "hyperfocused", "--keepalive", "0")
	child.Dir = work
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(k, "SAP_"), strings.HasPrefix(k, "VSP_"),
			strings.EqualFold(k, "HOME"), strings.EqualFold(k, "USERPROFILE"), strings.EqualFold(k, "APPDATA"):
			continue
		}
		child.Env = append(child.Env, kv)
	}
	child.Env = append(child.Env,
		"HOME="+home, "USERPROFILE="+home, "APPDATA="+home,
		"SAP_URL="+adt.URL, "SAP_CLIENT=001", "SAP_USER=TESTUSER", "SAP_PASSWORD=fake-startup-secret")
	var stderr strings.Builder
	child.Stderr = &stderr
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}

	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"startup-test","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"SAP","arguments":{"action":"rfc","params":{"op":"info","verify_login":true}}}}`,
	}
	responses := map[float64]string{}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for i, req := range requests {
		if _, err := stdin.Write([]byte(req + "\n")); err != nil {
			t.Fatalf("write request %d: %v\nstderr:\n%s", i, err, stderr.String())
		}
		if !strings.Contains(req, `"id":`) {
			continue
		}
		// Each request is answered before the next is sent.
		if !scanner.Scan() {
			t.Fatalf("no response to request %d: %v\nstderr:\n%s", i, scanner.Err(), stderr.String())
		}
		var msg struct {
			ID float64 `json:"id"`
		}
		line := scanner.Text()
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("response %q: %v", line, err)
		}
		responses[msg.ID] = line
	}
	_ = stdin.Close()
	if err := child.Wait(); err != nil {
		t.Fatalf("vsp did not shut down cleanly: %v\nstderr:\n%s", err, stderr.String())
	}

	if !strings.Contains(responses[2], `"name":"SAP"`) {
		t.Errorf("tools/list has no SAP tool: %s", responses[2])
	}
	if !strings.Contains(responses[3], `\"reason\"`) && !strings.Contains(responses[3], `\"verified\"`) {
		t.Errorf("verify_login did not answer with a logon check result: %s", responses[3])
	}
	if strings.Contains(responses[3], "fake-startup-secret") || strings.Contains(stderr.String(), "fake-startup-secret") {
		t.Error("the password is in the response or on stderr")
	}
	if n := gatewayDials(); n != 1 {
		t.Errorf("RFC gateway dialled %d times, want 1", n)
	}
	adtMu.Lock()
	defer adtMu.Unlock()
	if len(adtRequests) != 0 {
		t.Errorf("ADT requests from start to shutdown = %d, want 0: %v", len(adtRequests), adtRequests)
	}
}

// startupFakeGateway accepts and closes every connection. Its count is read
// after the process has exited: a probe dial is accepted after every earlier
// connection, so when the probe is seen, the count is final.
func startupFakeGateway(t *testing.T) (port int, dials func() int64) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var accepted []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, conn.RemoteAddr().String())
			mu.Unlock()
			_ = conn.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, func() int64 {
		t.Helper()
		probe, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("probe dial: %v", err)
		}
		defer probe.Close()
		self := probe.LocalAddr().String()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			for i, from := range accepted {
				if from == self {
					mu.Unlock()
					return int64(i)
				}
			}
			mu.Unlock()
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("probe connection never accepted")
		return 0
	}
}
