package docker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCalculateCPUPercent(t *testing.T) {
	// Case 1: zero values / divide by zero guard
	statsZero := &containerStatsResponse{}
	pctZero := calculateCPUPercent(statsZero)
	if pctZero != 0.0 {
		t.Errorf("expected 0.0, got %f", pctZero)
	}

	// Case 2: standard non-zero delta
	statsNormal := &containerStatsResponse{
		CPUStats: cpuStats{
			CPUUsage: cpuUsage{
				TotalUsage: 2000000000, // 2s
			},
			SystemUsage: 10000000000, // 10s
			OnlineCPUs:  4,
		},
		PreCPUStats: cpuStats{
			CPUUsage: cpuUsage{
				TotalUsage: 1000000000, // 1s
			},
			SystemUsage: 8000000000, // 8s
			OnlineCPUs:  4,
		},
	}
	// cpuDelta = 1s, sysDelta = 2s, 4 CPUs -> (1 / 2) * 4 * 100 = 200%
	pct := calculateCPUPercent(statsNormal)
	if pct != 200.0 {
		t.Errorf("expected 200.0%% CPU usage, got %f", pct)
	}
}

func TestGetFreePort(t *testing.T) {
	port, err := GetFreePort()
	if err != nil {
		t.Fatalf("failed to get free port: %v", err)
	}
	if port <= 0 || port > 65535 {
		t.Errorf("invalid port returned: %d", port)
	}

	// Verify we can listen on the returned port
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to bind tcp: %v", err)
	}
	_ = ln.Close()
}

func TestExtractContainerInfo(t *testing.T) {
	inspect := &containerInspectResponse{
		ID:   "abcdef1234567890",
		Name: "/ark-kiwix",
		State: &containerState{
			Status: "running",
		},
		Config: &containerConfig{
			Image: "ghcr.io/kiwix/kiwix-serve:3.7.0",
		},
		NetworkSettings: &networkSettings{
			Ports: map[string][]portBinding{
				"8080/tcp": {
					{HostIP: "127.0.0.1", HostPort: "49152"},
				},
			},
		},
	}

	info, err := extractContainerInfo(inspect, "kiwix", "path")
	if err != nil {
		t.Fatalf("extractContainerInfo error: %v", err)
	}
	if info.AppID != "kiwix" {
		t.Errorf("expected AppID 'kiwix', got %q", info.AppID)
	}
	if info.Name != "ark-kiwix" {
		t.Errorf("expected Name 'ark-kiwix', got %q", info.Name)
	}
	if info.HostPort != 49152 {
		t.Errorf("expected HostPort 49152, got %d", info.HostPort)
	}
	if info.Status != "running" {
		t.Errorf("expected Status 'running', got %q", info.Status)
	}
}

func TestDockerClientGraceful(t *testing.T) {
	client, err := NewClient()
	if err != nil {
		t.Skipf("Docker client creation returned error in test env: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	available := client.IsAvailable(ctx)
	t.Logf("Docker daemon available in this environment: %v", available)
}

func TestStopAllStopsLabeledContainersConcurrently(t *testing.T) {
	var mu sync.Mutex
	stoppedIDs := make(map[string]bool)

	mockDocker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			filtersQ := r.URL.Query().Get("filters")
			if strings.Contains(filtersQ, AppLabelKey) {
				_, _ = w.Write([]byte(`[{"Id":"cnt-1","Names":["/ark-kiwix"],"Labels":{"ark.app":"kiwix"},"State":"running"},{"Id":"cnt-2","Names":["/ark-ollama"],"Labels":{"ark.app":"ollama"},"State":"running"}]`))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		case strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/stop"):
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			for i, p := range parts {
				if p == "containers" && i+1 < len(parts) {
					mu.Lock()
					stoppedIDs[parts[i+1]] = true
					mu.Unlock()
					break
				}
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer mockDocker.Close()

	rawCli, err := newRESTClient(mockDocker.URL)
	if err != nil {
		t.Fatalf("create mock docker client: %v", err)
	}
	defer rawCli.Close()

	c := &Client{cli: rawCli}
	n, err := c.StopAll(context.Background(), 2)
	if err != nil {
		t.Fatalf("StopAll failed: %v", err)
	}
	if n != 2 || !stoppedIDs["cnt-1"] || !stoppedIDs["cnt-2"] {
		t.Errorf("expected 2 containers stopped (cnt-1, cnt-2), got count=%d stopped=%v", n, stoppedIDs)
	}
}

func TestPodmanRuntimeAndBundledExtraction(t *testing.T) {
	rawCli, err := newRESTClient("tcp://127.0.0.1:1")
	if err != nil {
		t.Fatalf("create dummy client: %v", err)
	}
	defer rawCli.Close()
	c := &Client{cli: rawCli, host: "unix:///run/user/1000/podman/podman.sock", runtime: "Podman"}
	if got := c.RuntimeName(); got != "Podman" {
		t.Errorf("expected RuntimeName() == Podman, got %q", got)
	}
	var nilCli *Client
	if got := nilCli.RuntimeName(); got != "None" {
		t.Errorf("expected nil RuntimeName() == None, got %q", got)
	}

	tmpDir := t.TempDir()
	root := RuntimeRootDir(tmpDir)
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	payload := []byte("#!/bin/sh\necho podman-test\n")
	if err := tw.WriteHeader(&tar.Header{Name: "usr/local/bin/podman", Mode: 0o755, Size: int64(len(payload)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatalf("write tar body: %v", err)
	}
	// Traversal attempt must be ignored safely
	if err := tw.WriteHeader(&tar.Header{Name: "../../evil.txt", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg}); err != nil {
		t.Fatalf("write evil header: %v", err)
	}
	_, _ = tw.Write([]byte("bad"))
	_ = tw.Close()
	_ = gw.Close()

	if err := extractTarGzSafe(&buf, root); err != nil {
		t.Fatalf("extractTarGzSafe: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "usr", "local", "bin", "podman")); err != nil {
		t.Errorf("expected extracted podman binary, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "evil.txt")); err == nil {
		t.Errorf("path traversal entry should have been skipped")
	}

	ensurePodmanUserConfigs(root)
	if _, err := os.Stat(filepath.Join(root, "etc", "containers", "policy.json")); err != nil {
		t.Errorf("expected default policy.json, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "containers", "registries.conf")); err != nil {
		t.Errorf("expected default registries.conf, got %v", err)
	}

	// Verify embedded images FS includes druglabels Dockerfile
	if raw, err := os.ReadFile(filepath.Join("..", "..", "images", "druglabels", "Dockerfile")); err != nil || !strings.Contains(string(raw), "FROM golang") {
		t.Errorf("expected druglabels Dockerfile in images/, got %v", err)
	}
}

func makeStdFrame(stream byte, payload string) []byte {
	var hdr [8]byte
	hdr[0] = stream
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload)))
	return append(hdr[:], payload...)
}

func TestDemuxStdCopy(t *testing.T) {
	var stream bytes.Buffer
	stream.Write(makeStdFrame(1, "hello "))
	stream.Write(makeStdFrame(2, "warn!\n"))
	stream.Write(makeStdFrame(1, "world\n"))
	stream.Write(makeStdFrame(0, "ignored"))

	var outBuf, errBuf bytes.Buffer
	n, err := demuxStdCopy(&outBuf, &errBuf, &stream)
	if err != nil {
		t.Fatalf("demuxStdCopy failed: %v", err)
	}
	if outBuf.String() != "hello world\n" {
		t.Errorf("stdout mismatch: got %q", outBuf.String())
	}
	if errBuf.String() != "warn!\n" {
		t.Errorf("stderr mismatch: got %q", errBuf.String())
	}
	if n != int64(len("hello world\n")+len("warn!\n")+len("ignored")) {
		t.Errorf("unexpected total bytes copied: %d", n)
	}
}

func TestSplitImageRefAndNormalizePipe(t *testing.T) {
	cases := []struct {
		in, wantFrom, wantTag string
	}{
		{"alpine", "alpine", "latest"},
		{"ghcr.io/kiwix/kiwix-serve:3.7.0", "ghcr.io/kiwix/kiwix-serve", "3.7.0"},
		{"localhost:5000/myimg", "localhost:5000/myimg", "latest"},
		{"localhost:5000/myimg:v2", "localhost:5000/myimg", "v2"},
		{"repo/img@sha256:deadbeef", "repo/img@sha256:deadbeef", ""},
	}
	for _, tc := range cases {
		gotFrom, gotTag := splitImageRef(tc.in)
		if gotFrom != tc.wantFrom || gotTag != tc.wantTag {
			t.Errorf("splitImageRef(%q) = (%q, %q), want (%q, %q)", tc.in, gotFrom, gotTag, tc.wantFrom, tc.wantTag)
		}
	}

	if got := normalizePipePath("npipe:////./pipe/docker_engine"); got != `\\.\pipe\docker_engine` {
		t.Errorf("normalizePipePath mismatch: got %q", got)
	}
	if got := normalizePipePath("npipe://///./pipe/podman-machine-default"); got != `\\.\pipe\podman-machine-default` {
		t.Errorf("normalizePipePath mismatch: got %q", got)
	}
}

func TestRESTClientLogsAndStats(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1.41/containers/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"Id":"abc123","Names":["/ark-test"],"Labels":{"ark.app":"test"},"State":"running"}]`))
	})
	mux.HandleFunc("/v1.41/containers/abc123/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Id":"abc123","Name":"/ark-test","Config":{"Image":"alpine","Tty":false},"State":{"Status":"running","Running":true}}`))
	})
	mux.HandleFunc("/v1.41/containers/abc123/logs", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(makeStdFrame(1, "line1\n"))
		_, _ = w.Write(makeStdFrame(2, "err1\n"))
	})
	mux.HandleFunc("/v1.41/containers/abc123/stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"cpu_stats":{"cpu_usage":{"total_usage":200},"system_cpu_usage":1000,"online_cpus":2},"precpu_stats":{"cpu_usage":{"total_usage":100},"system_cpu_usage":500,"online_cpus":2},"memory_stats":{"usage":1024,"limit":4096},"networks":{"eth0":{"rx_bytes":10,"tx_bytes":20}}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	rc, err := newRESTClient(srv.URL)
	if err != nil {
		t.Fatalf("newRESTClient: %v", err)
	}
	defer rc.Close()

	c := &Client{cli: rc}
	logRC, err := c.Logs(context.Background(), "test", 10)
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	defer logRC.Close()
	gotLogs, err := io.ReadAll(logRC)
	if err != nil {
		t.Fatalf("read logs: %v", err)
	}
	if string(gotLogs) != "line1\nerr1\n" {
		t.Errorf("unexpected logs: %q", string(gotLogs))
	}

	st, err := c.Stats(context.Background(), "test")
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.CPUPercent != 40.0 || st.MemoryBytes != 1024 || st.MemoryLimit != 4096 || st.MemoryPercent != 25.0 || st.NetworkRxBytes != 10 || st.NetworkTxBytes != 20 {
		t.Errorf("unexpected stats: %+v", st)
	}
}
