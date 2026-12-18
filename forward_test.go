package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- Fake upstream ----

type fakeUpstream struct {
	ln    net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func listenOn(t *testing.T, ip string, port int) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, itoa(port)))
	if err != nil {
		t.Fatalf("listen %s:%d: %v", ip, port, err)
	}
	return ln
}

func newFakeUpstream(t *testing.T, ln net.Listener) *fakeUpstream {
	u := &fakeUpstream{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u.mu.Lock()
			u.conns = append(u.conns, c)
			u.mu.Unlock()
			go io.Copy(c, c) // echo back
		}
	}()
	return u
}

// closeConns closes the accepted connections (ends open relay segments) without
// touching the listener.
func (u *fakeUpstream) closeConns() {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, c := range u.conns {
		c.Close()
	}
}

// die simulates a dead IP: closes the listener (new dials are refused) and kills all
// connections with linger(0). Note: on Linux linger(0) may send RST (forwarder resumes
// on the same client connection) or FIN (forwarder treats it as a clean server close and
// closes the client connection); both are legal semantics, so the test covers both.
func (u *fakeUpstream) die() {
	u.ln.Close()
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, c := range u.conns {
		if tc, ok := c.(*net.TCPConn); ok {
			tc.SetLinger(0)
		}
		c.Close()
	}
}

// ---- Core requirement: upstream breaks → fast switch to another IP ----

func TestSwitchOnUpstreamDeath(t *testing.T) {
	// Find a free port shared by both fake upstreams (same port, different IPs, mimicking CF IP:443).
	port := freePort(t)

	up1 := newFakeUpstream(t, listenOn(t, "127.0.0.1", port))
	up2 := newFakeUpstream(t, listenOn(t, "127.0.0.2", port))
	defer up1.ln.Close()
	defer up2.ln.Close()

	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	// up1 has lower latency → higher score → picked first
	pool.AddCfstResults([]CfstResult{
		{IP: "127.0.0.1", Latency: 10, Speed: 50},
		{IP: "127.0.0.2", Latency: 20, Speed: 40},
	})

	fw := NewForwarder(pool, port, time.Second, 2*time.Second, time.Minute, 1, time.Hour, 1, 0, 0, 0, 0)
	ln := listenOn(t, "127.0.0.1", 0)
	defer ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fw.Serve(ctx, ln)

	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(client)

	// Segment 1: traffic goes through up1 (highest score)
	if !echoRound(t, br, client, "hello-1") {
		t.Fatal("first echo failed")
	}

	// up1 dies
	up1.die()

	// Recovery:
	// RST path → same client connection automatically resumes via up2 (echo succeeds directly);
	// FIN path → forwarder closes the client connection; the client reconnects and the dial
	// falls through to up2 (up1 now refuses).
	recovered := false
	for attempt := 0; attempt < 8 && !recovered; attempt++ {
		if echoRound(t, br, client, "hello-2") {
			recovered = true
			break
		}
		client.Close()
		client, err = net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		br = bufio.NewReader(client)
	}
	defer client.Close()
	if !recovered {
		t.Fatal("no echo after upstream death; forwarder did not recover")
	}
	// End the live up2 segment so its verdict is reported before we assert.
	up2.closeConns()

	// Verify stats: up1 has a transport or dial failure; up2 was dialed successfully and took over
	time.Sleep(200 * time.Millisecond)
	var p1, p2 *IPEntry
	for _, e := range pool.Candidates() {
		switch e.IP {
		case "127.0.0.1":
			p1 = e
		case "127.0.0.2":
			p2 = e
		}
	}
	if p1 == nil {
		t.Fatalf("up1 entry missing")
	}
	if p1.TransFail == 0 && !(p1.Attempts > 0 && p1.Successes == 0) {
		t.Fatalf("up1 should have a transport or dial failure: %+v", p1)
	}
	if p2 == nil || p2.Attempts == 0 {
		t.Fatalf("up2 should have been dialed after switch: %+v", p2)
	}
	t.Logf("switch OK: up1 trans_fail=%d cum_fail=%d | up2 dials=%d lat=%.1fms",
		p1.TransFail, p1.CumFail, p2.Attempts, p2.LatEMA)
}

// Dial-stage fallback: the highest-scoring IP is dead (connection refused) → the new client connection must land on the next one
func TestDialFallback(t *testing.T) {
	port := freePort(t)

	// up1 scores higher but is dead (nothing listening); up2 is alive
	up2 := newFakeUpstream(t, listenOn(t, "127.0.0.2", port))
	defer up2.ln.Close()

	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "127.0.0.1", Latency: 5, Speed: 60}, // higher score
		{IP: "127.0.0.2", Latency: 20, Speed: 40},
	})

	fw := NewForwarder(pool, port, time.Second, 2*time.Second, time.Minute, 1, time.Hour, 1, 0, 0, 0, 0)
	ln := listenOn(t, "127.0.0.1", 0)
	defer ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fw.Serve(ctx, ln)

	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	br := bufio.NewReader(client)
	if !echoRound(t, br, client, "hello-fallback") {
		t.Fatal("no echo; fallback dial failed")
	}
	up2.closeConns() // end the segment so its verdict is reported

	time.Sleep(100 * time.Millisecond)
	p1, _ := poolTop(pool, "127.0.0.1")
	p2, _ := poolTop(pool, "127.0.0.2")
	if p1 == nil || p1.Attempts == 0 || p1.Successes != 0 {
		t.Fatalf("dead up1 should have a failed dial recorded: %+v", p1)
	}
	if p2 == nil || p2.Attempts == 0 {
		t.Fatalf("up2 should have been dialed: %+v", p2)
	}
	t.Logf("fallback OK: up1 attempts=%d fails=%d | up2 dials=%d",
		p1.Attempts, p1.Attempts-p1.Successes, p2.Attempts)
}

func echoRound(t *testing.T, br *bufio.Reader, w io.Writer, msg string) bool {
	t.Helper()
	if _, err := w.Write([]byte(msg + "\n")); err != nil {
		return false
	}
	// Fresh deadline per attempt, so one timeout does not kill the remaining retries
	w.(net.Conn).SetReadDeadline(time.Now().Add(2 * time.Second))
	line, err := br.ReadString('\n')
	if err != nil {
		return false
	}
	return strings.TrimSpace(line) == msg
}

// ---- cfst stdout parsing ----

// Regression: relative path + cmd.Dir resolution bug (the child chdirs first, then the
// relative path is resolved a second time → ENOTDIR). A fake script stands in for cfst
// (the real cfst is never executed).
func TestRunCfstRelativePath(t *testing.T) {
	dir := t.TempDir()
	cfstDir := filepath.Join(dir, "cfst")
	if err := os.MkdirAll(cfstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(cfstDir, "cfst")
	fake := "#!/bin/sh\nprintf '1 / 3 [bar] 可用: 1  IP 地址           已发送  已接收  丢包率  平均延迟  下载速度(MB/s)  地区码  \\n104.16.1.34       1       1       0.00    186.80    0.00            N/A     \\n'\n"
	if err := os.WriteFile(script, []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}

	// Reproduce the deployment shape: temp dir as cwd, relative paths
	t.Chdir(dir)
	results, err := RunCfst(context.Background(), "./cfst", "./cfst/cfst", CfstOpts{
		URL:     "https://speed.cloudflare.com/__down?bytes=3000000",
		Threads: 100, Tests: 2, DLCount: 10, DLTime: 10, Top: 20,
	})
	if err != nil {
		t.Fatalf("RunCfst with relative paths failed: %v", err)
	}
	if len(results) != 1 || results[0].IP != "104.16.1.34" {
		t.Fatalf("unexpected results: %+v", results)
	}
}

// Config loading: JSON file merged over defaults
func TestLoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	content := `{
		"listen": ":9999",
		"pool_min": 50,
		"cooldown": "10m",
		"cfst_threads": 200,
		"cfst_dl_time": 20,
		"debug": true
	}`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	// Explicit fields take effect
	if cfg.Listen != ":9999" || cfg.PoolMin != 50 || cfg.CfstThreads != 200 || !cfg.Debug {
		t.Fatalf("explicit fields: %+v", cfg)
	}
	// Duration strings parse
	if cfg.Cooldown.Std() != 10*time.Minute {
		t.Fatalf("cooldown: %v", cfg.Cooldown.Std())
	}
	// Unset fields keep defaults
	if cfg.PoolMax != 200 || cfg.CfstTop != 20 || cfg.NoDataTimeout.Std() != 10*time.Second {
		t.Fatalf("defaults: %+v", cfg)
	}
}

// ---- cfst download-test-less (-dd) mode ----

func TestCfstArgsDD(t *testing.T) {
	if !defaultConfig().CfstDD {
		t.Fatal("download speed test must be off by default")
	}
	base := CfstOpts{URL: "https://x", Threads: 100, Tests: 2, DLCount: 10, DLTime: 10, Top: 20}
	args := cfstArgs(base)
	for _, a := range args {
		if a == "-dd" {
			t.Fatal("-dd must not be present when DD is false")
		}
	}

	base.DD = true
	args = cfstArgs(base)
	found := false
	for _, a := range args {
		if a == "-dd" {
			found = true
		}
	}
	if !found {
		t.Fatalf("-dd missing in args: %v", args)
	}
}

// In -dd mode cfst reports speed 0.00, so the initial score carries no speed term:
// ranking stays latency-monotonic (identical to download-test mode) and the live
// throughput EMA fills the speed score in after a few connections.
func TestScoringDDMode(t *testing.T) {
	lowLat := &IPEntry{IP: "1.1.1.1", HasBase: true, BaseLatency: 60, BaseSpeed: 0}
	highLat := &IPEntry{IP: "1.1.1.2", HasBase: true, BaseLatency: 300, BaseSpeed: 0}
	if lowLat.Score() <= highLat.Score() {
		t.Fatalf("dd-mode ranking must be latency-monotonic: %v vs %v",
			lowLat.Score(), highLat.Score())
	}
	// No speed term: score = 0.4L + 0.2U + 0.1R
	want := 0.4*100*(1-60.0/latNormMs) + 0.2*100 + 0.1*100
	if got := lowLat.Score(); got != want {
		t.Fatalf("dd-mode score: got %.3f want %.3f", got, want)
	}
	// Live speed takes over after liveSamplesTakeover connections.
	live := &IPEntry{IP: "1.1.1.3", HasBase: true, BaseLatency: 60, BaseSpeed: 0,
		Samples: 5, LatEMA: 60, SpeedEMA: 30}
	if live.Score() <= lowLat.Score() {
		t.Fatalf("live speed should raise the score above the no-speed baseline")
	}
}

func TestFindArg(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"-listen", ":9", "-config", "a.json"}, "a.json"},
		{[]string{"-config=a.json", "-listen", ":9"}, "a.json"},
		{[]string{"--config", "b.json"}, "b.json"},
		{[]string{"-listen", ":9"}, ""},
	}
	for _, c := range cases {
		if got := findArg(c.args, "config"); got != c.want {
			t.Fatalf("findArg(%v) = %q, want %q", c.args, got, c.want)
		}
	}
}

func TestParseCfstOutput(t *testing.T) {
	// Real captured output (progress-bar noise + result table), -dd mode: speed column is 0.00
	// Fixture: cfst's real stdout is Chinese (upstream project); keep verbatim.
	out := `# XIU2/CloudflareSpeedTest v2.3.5 

开始延迟测速（模式：TCP, 端口：443, 范围：0 ~ 9999 ms, 丢包：1.00)
1 / 3 [----------------------------↖______________________________________________________] 可用: 1  3 / 3 [----------------------------------------------------------------------------------] 可用: 3  IP 地址           已发送  已接收  丢包率  平均延迟  下载速度(MB/s)  地区码  
104.16.1.34       1       1       0.00    186.80    0.00            N/A     
104.21.41.113     1       1       0.00    206.66    0.00            N/A     
172.67.72.14      1       1       0.00    206.92    0.00            N/A     
`
	got, err := ParseCfstOutput([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("want 3 results, got %d: %+v", len(got), got)
	}
	if got[0].IP != "104.16.1.34" || got[0].Latency != 186.80 {
		t.Errorf("first: %+v", got[0])
	}
	if got[2].IP != "172.67.72.14" {
		t.Errorf("third: %+v", got[2])
	}

	// Table with real download speeds (stdout format, not CSV)
	tab := `IP 地址           已发送  已接收  丢包率  平均延迟  下载速度(MB/s)  地区码  
104.21.41.113     4       4       0.00    282.97    15.00           SJC     
104.16.1.34       4       4       0.00    272.78    12.73           LAX     
`
	got2, err := ParseCfstOutput([]byte(tab))
	if err != nil {
		t.Fatal(err)
	}
	if len(got2) != 2 || got2[0].Speed != 15.00 || got2[1].Speed != 12.73 {
		t.Fatalf("tab parse: %+v", got2)
	}

	// Noise only, no results → error
	if _, err := ParseCfstOutput([]byte("4 / 5955 [bar] 可用: 4\n")); err == nil {
		t.Fatal("want error on noise-only output")
	}
}

// ---- Scoring ----

func TestScoring(t *testing.T) {
	fast := &IPEntry{IP: "1.1.1.1", HasBase: true, BaseLatency: 50, BaseSpeed: 30}
	slow := &IPEntry{IP: "1.1.1.2", HasBase: true, BaseLatency: 500, BaseSpeed: 2}
	if fast.Score() <= slow.Score() {
		t.Fatalf("fast should outscore slow: %v vs %v", fast.Score(), slow.Score())
	}
	t.Logf("fast=%.1f slow=%.1f", fast.Score(), slow.Score())

	// Consecutive-failure penalty ×0.1
	pen := &IPEntry{IP: "1.1.1.3", HasBase: true, BaseLatency: 50, BaseSpeed: 30}
	before := pen.Score()
	pen.ConsecFail = 3
	if got := pen.Score(); got != before*penaltyFactor {
		t.Fatalf("penalty: before=%.2f after=%.2f want %.2f", before, got, before*penaltyFactor)
	}

	// Live sample takeover: LatEMA/SpeedEMA replace the baseline
	tk := &IPEntry{IP: "1.1.1.4", HasBase: true, BaseLatency: 50, BaseSpeed: 30,
		Samples: 5, LatEMA: 900, SpeedEMA: 30}
	// After takeover: latency score = 100*(1-900/1000)=10, total ≈ 57; without takeover the
	// 50ms baseline would give ≈ 91.
	if s := tk.Score(); s < 50 || s > 65 {
		t.Fatalf("live latency should dominate after 5 samples, score=%.1f (want ~57)", s)
	}
}

// ---- Pool lifecycle ----

func TestPoolEviction(t *testing.T) {
	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "1.1.1.1", Latency: 10, Speed: 10},
		{IP: "1.1.1.2", Latency: 10, Speed: 10},
	})

	// 5 cumulative failures → evicted
	for i := 0; i < 5; i++ {
		pool.ReportDial("1.1.1.1", false, 0)
	}
	if pool.Size() != 1 {
		t.Fatalf("want 1 entry after eviction, got %d", pool.Size())
	}
	if _, ok := poolTop(pool, "1.1.1.2"); !ok {
		t.Fatal("1.1.1.2 should remain")
	}

	// Unseen for 3 rounds with no samples → evicted
	pool.AddCfstResults([]CfstResult{{IP: "1.1.1.3", Latency: 10, Speed: 10}})
	pool.AddCfstResults([]CfstResult{{IP: "1.1.1.3", Latency: 10, Speed: 10}})
	pool.AddCfstResults([]CfstResult{{IP: "1.1.1.3", Latency: 10, Speed: 10}})
	if _, ok := poolTop(pool, "1.1.1.2"); ok {
		t.Fatal("stale 1.1.1.2 should be evicted after 3 rounds unseen")
	}

	// Pool cap: max=2, adding 3 evicts the lowest
	small := NewPool(t.TempDir()+"/pool.json", 2, 5)
	small.AddCfstResults([]CfstResult{
		{IP: "1.1.1.1", Latency: 100, Speed: 1},
		{IP: "1.1.1.2", Latency: 50, Speed: 10},
		{IP: "1.1.1.3", Latency: 60, Speed: 9},
	})
	if small.Size() != 2 {
		t.Fatalf("pool should cap at 2, got %d", small.Size())
	}
	if _, ok := poolTop(small, "1.1.1.1"); ok {
		t.Fatal("lowest-scoring 1.1.1.1 should be evicted on overflow")
	}

	// Persistence round-trip
	pool.Save()
	loaded := NewPool(pool.file, 200, 5)
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	if loaded.Size() != pool.Size() {
		t.Fatalf("persist roundtrip: want %d got %d", pool.Size(), loaded.Size())
	}
}

func poolTop(p *Pool, ip string) (*IPEntry, bool) {
	for _, e := range p.Candidates() {
		if e.IP == ip {
			return e, true
		}
	}
	return nil, false
}

func freePort(t *testing.T) int {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()
	return port
}

func itoa(n int) string { return strconv.Itoa(n) }

// ---- Active-traffic gold standard ----

// classify 单元测试：只有"有变化的流量"才算成功。
func TestClassify(t *testing.T) {
	f := NewForwarder(nil, 443, time.Second, 10*time.Second, time.Minute, 1, 2*time.Second, 8*1024, 0, 0, 0, 0)
	cases := []struct {
		name     string
		res      relayResult
		up, down int64
		span     time.Duration
		want     string
	}{
		{"sustained flow", relayResult{upEOF: true}, 3000, 10000, 3 * time.Second, "active"},
		{"big volume burst", relayResult{upEOF: true}, 4096, 128 * 1024, 200 * time.Millisecond, "active"},
		{"slow sustained", relayResult{upEOF: true}, 1000, 5500, 4 * time.Second, "active"},
		{"one 200 only", relayResult{upEOF: true}, 300, 250, 50 * time.Millisecond, "tiny"},
		{"slow handshake only", relayResult{upEOF: true}, 800, 1100, 3 * time.Second, "tiny"},
		{"error page burst", relayResult{upEOF: true}, 556, 3600, 1400 * time.Millisecond, "partial"},
		{"one-way, no response", relayResult{upEOF: true}, 300, 0, 0, "no_response"},
		{"rejected before send", relayResult{upEOF: true}, 0, 0, 0, "no_data"},
		{"client silent", relayResult{upEOF: true}, 0, 0, 0, "idle"},
		{"transport error", relayResult{upErr: errTest}, 300, 0, 0, "up_err"},
		{"client rst", relayResult{clientErr: errTest}, 0, 0, 0, "client_err"},
		{"client rst after traffic", relayResult{clientErr: errTest}, 1024, 200 * 1024, 4 * time.Second, "active"},
	}
	for _, c := range cases {
		if c.name == "client silent" {
			c.res.dur = 5 * time.Second
		}
		v, _ := f.classify(c.res, c.up, c.down, c.span)
		if v != c.want {
			t.Errorf("%s: verdict=%s want %s", c.name, v, c.want)
		}
	}
}

// partial 信用：小载荷会话给 0.5 权重、清零连败；溢出淘汰优先踢无信用条目。
func TestPartialCredit(t *testing.T) {
	pool := NewPool(t.TempDir()+"/pool.json", 3, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "8.8.8.1", Latency: 10, Speed: 10},
		{IP: "8.8.8.2", Latency: 10, Speed: 10},
		{IP: "8.8.8.3", Latency: 10, Speed: 10},
	})

	// 8.8.8.1 跑出小载荷；8.8.8.2 只有失败
	pool.ReportPartial("8.8.8.1", 0)
	pool.ReportPartial("8.8.8.1", 0)
	pool.ReportConn("8.8.8.2", false, 0, time.Second, 0)
	pool.ReportConn("8.8.8.2", false, 0, time.Second, 0)

	e1, _ := poolTop(pool, "8.8.8.1")
	if e1 == nil || e1.LightSuccesses != 2 || e1.ConsecFail != 0 {
		t.Fatalf("partial credit not recorded: %+v", e1)
	}
	if rate := e1.successRate(); rate <= 0 {
		t.Fatalf("partial should contribute to success rate: %v", rate)
	}

	// 溢出：加入第 4 个 IP，被踢的必须是无信用记录的（8.8.8.3，或任何无证据的），而不是 8.8.8.1
	pool.AddCfstResults([]CfstResult{{IP: "8.8.8.4", Latency: 5, Speed: 10}})
	if _, ok := poolTop(pool, "8.8.8.1"); !ok {
		t.Fatalf("IP with partial credit must survive overflow eviction")
	}
	if pool.Size() != 3 {
		t.Fatalf("pool must stay at cap: %d", pool.Size())
	}
	t.Logf("partial credit OK: 8.8.8.1 kept (light=%d)", e1.LightSuccesses)
}

// 只有活跃段才算成功：拨号成功但无活跃流量 → U=0。
func TestTCPConnectivityNotSuccess(t *testing.T) {
	e := &IPEntry{Attempts: 5, Successes: 0} // 5 次拨号全部连通，但没有任何活跃段
	if e.successRate() != 0 {
		t.Fatalf("TCP-only connectivity must not count: rate=%v", e.successRate())
	}
	e2 := &IPEntry{Attempts: 5, Successes: 3}
	if e2.successRate() != 0.6 {
		t.Fatalf("rate: %v", e2.successRate())
	}
}

// 端到端：tiny（完整小交换，如 TLS 握手）是中性——不拉黑、不淘汰，
// 即使客户端风暴连续打同一个 IP 也不烧池子。
func TestTinyIsNeutral(t *testing.T) {
	port := freePort(t)
	ln1 := listenOn(t, "127.0.0.10", port)
	defer ln1.Close()
	go func() {
		for {
			c, err := ln1.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				buf := make([]byte, 1024)
				c.Read(buf)
				c.Write(make([]byte, 100))
				c.Close()
			}(c)
		}
	}()

	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{{IP: "127.0.0.10", Latency: 10, Speed: 50}})

	fw := NewForwarder(pool, port, time.Second, 2*time.Second, time.Minute, 2, time.Hour, 1024, 0, 0, 0, 0)
	ln := listenOn(t, "127.0.0.1", 0)
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fw.Serve(ctx, ln)

	dial := func() []byte {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c.Write([]byte("ping"))
		buf := make([]byte, 2048)
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _ := c.Read(buf)
		c.Close()
		return buf[:n]
	}

	// 客户端风暴：同一 IP 上连续多次 tiny 交换
	for i := 0; i < 5; i++ {
		if n := dial(); len(n) != 100 {
			t.Fatalf("round %d: got %dB", i, len(n))
		}
		time.Sleep(120 * time.Millisecond)
	}
	p1, _ := poolTop(pool, "127.0.0.10")
	if p1 == nil {
		t.Fatal("entry missing")
	}
	if p1.DeadUntil.After(time.Now()) {
		t.Fatalf("tiny must not dead-skip: %+v", p1)
	}
	if p1.CumFail != 0 || p1.ConsecFail != 0 || p1.Successes != 0 {
		t.Fatalf("tiny must be neutral (no failures, no successes): %+v", p1)
	}
	if p1.Samples != 5 {
		t.Fatalf("tiny segments should count as samples: %+v", p1)
	}
	t.Logf("tiny-neutral OK: samples=%d cum_fail=%d successes=%d", p1.Samples, p1.CumFail, p1.Successes)
}

// 端到端：完全无数据的快速关闭 → 立即拉黑，下一个连接直接跳过。
func TestNoDataMarkedDead(t *testing.T) {
	port := freePort(t)

	// up1: accept 后立刻关闭（TCP 连通但零数据）
	ln1 := listenOn(t, "127.0.0.1", port)
	defer ln1.Close()
	go func() {
		for {
			c, err := ln1.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) { c.Close() }(c)
		}
	}()
	up2 := newFakeUpstream(t, listenOn(t, "127.0.0.2", port))
	defer up2.ln.Close()

	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "127.0.0.1", Latency: 10, Speed: 50}, // 更高分
		{IP: "127.0.0.2", Latency: 500, Speed: 5},
	})

	fw := NewForwarder(pool, port, time.Second, 2*time.Second, time.Minute, 1, time.Hour, 1, 0, 0, 0, 0)
	ln := listenOn(t, "127.0.0.1", 0)
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fw.Serve(ctx, ln)

	// 第一个连接撞 up1：无数据 → 失败 + 拉黑
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c1.Write([]byte("ping"))
	c1.SetReadDeadline(time.Now().Add(time.Second))
	io.Copy(io.Discard, c1)
	c1.Close()
	time.Sleep(200 * time.Millisecond)

	p1, _ := poolTop(pool, "127.0.0.1")
	if p1 == nil || p1.CumFail == 0 || !p1.DeadUntil.After(time.Now()) {
		t.Fatalf("up1 should be failed and dead-flagged: %+v", p1)
	}

	// 第二个连接：必须跳过 up1 落到 up2
	c2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c2)
	if !echoRound(t, br, c2, "hello") {
		t.Fatal("second connection should reach up2")
	}
	c2.Close()
	up2.closeConns() // end the up2 segment so its verdict is reported
	time.Sleep(200 * time.Millisecond)
	if p1.Attempts != 1 {
		t.Fatalf("up1 must not be dialed again while dead: attempts=%d", p1.Attempts)
	}
	p2, _ := poolTop(pool, "127.0.0.2")
	if p2 == nil || p2.Samples == 0 {
		t.Fatalf("up2 should have served: %+v", p2)
	}
	t.Logf("no-data → dead-skip OK: up1 attempts=%d cum_fail=%d | up2 samples=%d",
		p1.Attempts, p1.CumFail, p2.Samples)
}

// 客户端自己断开不算 IP 的过错（中性）。
func TestClientRSTNeutral(t *testing.T) {
	port := freePort(t)
	up := newFakeUpstream(t, listenOn(t, "127.0.0.1", port))
	defer up.ln.Close()

	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{{IP: "127.0.0.1", Latency: 10, Speed: 50}})

	fw := NewForwarder(pool, port, time.Second, 2*time.Second, time.Minute, 1, time.Hour, 1, 0, 0, 0, 0)
	ln := listenOn(t, "127.0.0.1", 0)
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fw.Serve(ctx, ln)

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	tc := c.(*net.TCPConn)
	tc.SetLinger(0) // RST：客户端过错
	c.Close()
	time.Sleep(300 * time.Millisecond)

	e, _ := poolTop(pool, "127.0.0.1")
	if e == nil || e.CumFail != 0 || e.Successes != 0 {
		t.Fatalf("client RST must be neutral: %+v", e)
	}
}

var errTest = errors.New("test error")

// 优先已验证 IP：高分但从未跑过活跃流量的 IP 排在"近期有活跃流量"的 IP 之后。
func TestPreferProvenIP(t *testing.T) {
	port := freePort(t)
	upA := newFakeUpstream(t, listenOn(t, "127.0.0.1", port))
	defer upA.ln.Close()
	upB := newFakeUpstream(t, listenOn(t, "127.0.0.2", port))
	defer upB.ln.Close()

	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "127.0.0.1", Latency: 5, Speed: 60},  // 更高分但未验证
		{IP: "127.0.0.2", Latency: 500, Speed: 5}, // 低分但最近有活跃流量
	})
	pool.mu.Lock()
	pool.entries["127.0.0.2"].Verified = true // 已跑过真流量 → 锁定
	pool.mu.Unlock()

	fw := NewForwarder(pool, port, time.Second, 2*time.Second, time.Minute, 1, time.Hour, 1, 0, 0, 0, 0)
	ln := listenOn(t, "127.0.0.1", 0)
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fw.Serve(ctx, ln)

	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	br := bufio.NewReader(client)
	if !echoRound(t, br, client, "hello-proven") {
		t.Fatal("no echo; proven IP not reached")
	}
	upB.closeConns() // end the segment so stats land
	time.Sleep(150 * time.Millisecond)

	pA, _ := poolTop(pool, "127.0.0.1")
	pB, _ := poolTop(pool, "127.0.0.2")
	if pA == nil || pA.Attempts != 0 {
		t.Fatalf("unverified high-score IP must not be dialed first: %+v", pA)
	}
	if pB == nil || pB.Attempts != 1 {
		t.Fatalf("verified IP should be dialed first: %+v", pB)
	}
	t.Logf("verified-first OK: unverified attempts=%d | verified attempts=%d", pA.Attempts, pB.Attempts)
}

// 僵尸清理：客户端关闭后上游永不关闭 → noDataTimeout 后主动关上游，段结束。
func TestZombieCleanup(t *testing.T) {
	port := freePort(t)
	up := newFakeUpstream(t, listenOn(t, "127.0.0.11", port)) // echo 服务，永不主动关闭
	defer up.ln.Close()

	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{{IP: "127.0.0.11", Latency: 10, Speed: 50}})

	fw := NewForwarder(pool, port, time.Second, 1*time.Second, time.Minute, 1, time.Hour, 1, 0, 0, 0, 0)
	ln := listenOn(t, "127.0.0.1", 0)
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fw.Serve(ctx, ln)

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.Write([]byte("ping"))
	buf := make([]byte, 16)
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	c.Read(buf) // echo 回来
	c.Close()   // 客户端走人，上游 echo 连接还开着（僵尸）

	// 无清理时段永不结束（Samples 不涨）；清理后 1s 超时内段结束
	time.Sleep(2500 * time.Millisecond)
	segs := 0
	activeSegs.Range(func(_, _ any) bool { segs++; return true })
	if segs != 0 {
		t.Fatalf("zombie segment should have been cleaned up, active=%d", segs)
	}
	e, _ := poolTop(pool, "127.0.0.11")
	if e == nil || e.Samples != 1 {
		t.Fatalf("segment should have ended with a report: %+v", e)
	}
	t.Logf("zombie cleanup OK: active_segs=%d samples=%d", segs, e.Samples)
}

// 稳定性优先：一次失败不拉黑，连续 deadAfter 次才拉黑（no_data 真死信号）。
func TestDeadAfterThreshold(t *testing.T) {
	port := freePort(t)
	// up1: accept 后立刻关闭（no_data）分数高；up2: 正常回显
	ln1 := listenOn(t, "127.0.0.7", port)
	defer ln1.Close()
	go func() {
		for {
			c, err := ln1.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) { c.Close() }(c)
		}
	}()
	up2 := newFakeUpstream(t, listenOn(t, "127.0.0.8", port))
	defer up2.ln.Close()

	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "127.0.0.7", Latency: 10, Speed: 50},
		{IP: "127.0.0.8", Latency: 500, Speed: 5},
	})

	fw := NewForwarder(pool, port, time.Second, 2*time.Second, time.Minute, 2, time.Hour, 1, 0, 0, 0, 0)
	ln := listenOn(t, "127.0.0.1", 0)
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fw.Serve(ctx, ln)

	dialClose := func() {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c.Write([]byte("ping"))
		c.Close()
	}
	echoRound2 := func() bool {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		br := bufio.NewReader(c)
		return echoRound(t, br, c, "hello")
	}

	// 第一次 no_data：记失败，但不拉黑（deadAfter=2）
	dialClose()
	time.Sleep(150 * time.Millisecond)
	p1, _ := poolTop(pool, "127.0.0.7")
	if p1 == nil || p1.ConsecFail != 1 || p1.DeadUntil.After(time.Now()) {
		t.Fatalf("one failure must NOT dead-skip: %+v", p1)
	}

	// 第二次 no_data：拉黑
	dialClose()
	time.Sleep(150 * time.Millisecond)
	p1, _ = poolTop(pool, "127.0.0.7")
	if p1 == nil || !p1.DeadUntil.After(time.Now()) {
		t.Fatalf("two consecutive failures must dead-skip: %+v", p1)
	}

	// 第三次：跳过 up1 落到 up2
	if !echoRound2() {
		t.Fatal("third connection should reach up2")
	}
	p1, _ = poolTop(pool, "127.0.0.7")
	if p1.Attempts != 2 {
		t.Fatalf("up1 must not be dialed while dead: attempts=%d", p1.Attempts)
	}
	t.Logf("dead-after threshold OK: up1 attempts=%d consec=%d", p1.Attempts, p1.ConsecFail)
}

// 负载均衡：proven IP 中并发连接少的优先；超过 maxPerIP 的 IP 不再接收新连接。
// 使用 127.0.0.3/.4（其他测试不用）避免全局 activeSegs 残留污染计数。
func TestProvenLoadBalance(t *testing.T) {
	port := freePort(t)
	upA := newFakeUpstream(t, listenOn(t, "127.0.0.3", port))
	defer upA.ln.Close()
	upB := newFakeUpstream(t, listenOn(t, "127.0.0.4", port))
	defer upB.ln.Close()

	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "127.0.0.3", Latency: 10, Speed: 50}, // A 分数更高
		{IP: "127.0.0.4", Latency: 500, Speed: 5}, // B 分数低
	})
	pool.mu.Lock()
	pool.entries["127.0.0.3"].LastActive = time.Now()
	pool.entries["127.0.0.4"].LastActive = time.Now()
	pool.mu.Unlock()

	// A 已有 5 个活跃段（伪造，不同 key），maxPerIP=4 → A 超限，新连接应选 B
	var fakeConns []*net.TCPConn
	for i := 0; i < 5; i++ {
		fc := &net.TCPConn{}
		fakeConns = append(fakeConns, fc)
		activeSegs.Store(fc, &segInfo{client: fc, ip: "127.0.0.3"})
	}
	defer func() {
		for _, fc := range fakeConns {
			activeSegs.Delete(fc)
		}
	}()

	fw := NewForwarder(pool, port, time.Second, 2*time.Second, time.Minute, 1, time.Hour, 1, 4, 0, 0, 0)
	ln := listenOn(t, "127.0.0.1", 0)
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fw.Serve(ctx, ln)

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	br := bufio.NewReader(c)
	if !echoRound(t, br, c, "hello") {
		t.Fatal("no echo")
	}
	upB.closeConns()
	time.Sleep(150 * time.Millisecond)

	pA, _ := poolTop(pool, "127.0.0.3")
	pB, _ := poolTop(pool, "127.0.0.4")
	if pA == nil || pA.Attempts != 0 {
		t.Fatalf("overloaded proven IP must not receive new connections: %+v", pA)
	}
	if pB == nil || pB.Attempts != 1 {
		t.Fatalf("least-loaded proven IP should get the connection: %+v", pB)
	}
	t.Logf("load-balance OK: A(5 active, cap 4) attempts=%d | B attempts=%d", pA.Attempts, pB.Attempts)
}

// 单 proven IP 超限时让位给 unproven 池，避免单点压垮。
func TestProvenOverloadFallsBack(t *testing.T) {
	port := freePort(t)
	// A: proven 但已有 maxPerIP 个活跃段；B: unproven（正常回显）
	lnA := listenOn(t, "127.0.0.5", port)
	defer lnA.Close()
	go func() {
		for {
			c, err := lnA.Accept()
			if err != nil {
				return
			}
			go io.Copy(c, c)
		}
	}()
	upB := newFakeUpstream(t, listenOn(t, "127.0.0.6", port))
	defer upB.ln.Close()

	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "127.0.0.5", Latency: 10, Speed: 50},
		{IP: "127.0.0.6", Latency: 500, Speed: 5},
	})
	pool.mu.Lock()
	pool.entries["127.0.0.5"].LastActive = time.Now() // A proven
	pool.mu.Unlock()

	var fakeConns []*net.TCPConn
	for i := 0; i < 3; i++ { // maxPerIP=2 → A 超限
		fc := &net.TCPConn{}
		fakeConns = append(fakeConns, fc)
		activeSegs.Store(fc, &segInfo{client: fc, ip: "127.0.0.5"})
	}
	defer func() {
		for _, fc := range fakeConns {
			activeSegs.Delete(fc)
		}
	}()

	fw := NewForwarder(pool, port, time.Second, 2*time.Second, time.Minute, 1, time.Hour, 1, 2, 0, 0, 0)
	ln := listenOn(t, "127.0.0.1", 0)
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fw.Serve(ctx, ln)

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	br := bufio.NewReader(c)
	if !echoRound(t, br, c, "hello") {
		t.Fatal("no echo; fallback to unproven pool failed")
	}
	upB.closeConns()
	time.Sleep(150 * time.Millisecond)

	pA, _ := poolTop(pool, "127.0.0.5")
	pB, _ := poolTop(pool, "127.0.0.6")
	if pA == nil || pA.Attempts != 0 {
		t.Fatalf("overloaded proven IP must not be dialed: %+v", pA)
	}
	if pB == nil || pB.Attempts != 1 {
		t.Fatalf("unproven pool should take over: %+v", pB)
	}
	t.Logf("fallback OK: A(proven, at cap) attempts=%d | B(unproven) attempts=%d", pA.Attempts, pB.Attempts)
}

// 停滞检测（中途停滞）：上游先流出真实流量（≥8KB），随后挂死
// → stall-timeout 后掐断并记失败。注意：真实流量发生前的停滞是中性（见 TestClassifyStallTiers）。
func TestUpstreamStallKilled(t *testing.T) {
	port := freePort(t)
	// up1: 收到请求后流 16KB（4×4KB，间隔 800ms），然后永远挂住
	ln1 := listenOn(t, "127.0.0.9", port)
	defer ln1.Close()
	go func() {
		for {
			c, err := ln1.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				buf := make([]byte, 1024)
				c.Read(buf)
				chunk := make([]byte, 4096)
				for i := 0; i < 4; i++ {
					c.Write(chunk)
					time.Sleep(800 * time.Millisecond)
				}
				select {} // hang: no more data, no close
			}(c)
		}
	}()

	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{{IP: "127.0.0.9", Latency: 10, Speed: 50}})

	fw := NewForwarder(pool, port, time.Second, 2*time.Second, time.Minute, 1,
		1*time.Second, 64*1024, 0, 0, 1*time.Second, 30*time.Second)
	ln := listenOn(t, "127.0.0.1", 0)
	defer ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go fw.Serve(ctx, ln)

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte("request"))

	// 读满 16KB 真实流量
	total := 0
	buf := make([]byte, 8192)
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	for total < 16*1024 {
		n, err := c.Read(buf)
		if err != nil {
			t.Fatalf("read after %dB: %v", total, err)
		}
		total += n
	}
	// 之后上游挂死：stall-timeout=1s 后连接应被掐断，客户端读到错误
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = c.Read(buf)
	if err == nil {
		t.Fatal("stalled connection should be cut, client should see an error")
	}
	time.Sleep(200 * time.Millisecond)
	e, _ := poolTop(pool, "127.0.0.9")
	if e == nil || e.CumFail == 0 {
		t.Fatalf("mid-session stall must count as a failure: %+v", e)
	}
	t.Logf("stall-kill OK: read %dB then cut, cum_fail=%d", total, e.CumFail)
}

// ---- Verified (good) IPs are precious ----

// verified IP 享受 4x 失败预算；普通试用 IP 照旧 5 次淘汰。
func TestVerifiedShieldedFromEviction(t *testing.T) {
	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "9.9.9.1", Latency: 10, Speed: 10}, // 将成为 verified
		{IP: "9.9.9.2", Latency: 10, Speed: 10}, // 普通试用
	})
	pool.ReportConn("9.9.9.1", true, 100000, time.Second, 0) // 真流量 → verified

	// 10 次失败：试用 IP 早该没了，verified 还活着（预算 20）
	for i := 0; i < 10; i++ {
		pool.ReportConn("9.9.9.1", false, 0, time.Second, 0)
		pool.ReportConn("9.9.9.2", false, 0, time.Second, 0)
	}
	a, okA := poolTop(pool, "9.9.9.1")
	if !okA || !a.Verified {
		t.Fatalf("verified IP must survive 10 failures: present=%v %+v", okA, a)
	}
	if _, okB := poolTop(pool, "9.9.9.2"); okB {
		t.Fatalf("trial IP must be evicted at 5 failures")
	}
	t.Logf("verified shield OK: verified cum_fail=%d still present", a.CumFail)
}

// 跑出真流量会清零累计失败（成功的证据压倒失败）。
func TestSuccessResetsFailures(t *testing.T) {
	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{{IP: "9.9.9.3", Latency: 10, Speed: 10}})

	for i := 0; i < 4; i++ { // 4 次失败，还差 1 次淘汰
		pool.ReportConn("9.9.9.3", false, 0, time.Second, 0)
	}
	pool.ReportConn("9.9.9.3", true, 100000, time.Second, 0) // 真流量

	e, _ := poolTop(pool, "9.9.9.3")
	if e == nil || e.CumFail != 0 || !e.Verified {
		t.Fatalf("success must reset failures and verify: %+v", e)
	}
	// 清零后再失败 5 次（未超 verified 预算 20）
	for i := 0; i < 5; i++ {
		pool.ReportConn("9.9.9.3", false, 0, time.Second, 0)
	}
	if _, ok := poolTop(pool, "9.9.9.3"); !ok {
		t.Fatalf("verified IP must still survive after 5 post-reset failures")
	}
	t.Logf("reset-on-success OK")
}

// 池满清理时，优先淘汰未验证的 IP——即使 verified 的分数被打折后更低。
func TestOverflowEvictsUnverifiedFirst(t *testing.T) {
	pool := NewPool(t.TempDir()+"/pool.json", 2, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "9.9.9.4", Latency: 10, Speed: 50}, // 将 verified 但分数被打折
		{IP: "9.9.9.5", Latency: 10, Speed: 50},
	})
	pool.mu.Lock()
	pool.entries["9.9.9.4"].Verified = true
	pool.entries["9.9.9.4"].ConsecFail = 3 // 惩罚 ×0.1 → 分数远低于未验证的
	pool.mu.Unlock()

	// 加入第 3 个 → 溢出 1 个，被淘汰的必须是未验证的
	pool.AddCfstResults([]CfstResult{{IP: "9.9.9.6", Latency: 5, Speed: 50}})

	if _, ok := poolTop(pool, "9.9.9.4"); !ok {
		t.Fatalf("verified IP must survive overflow eviction")
	}
	if pool.Size() != 2 {
		t.Fatalf("pool must stay at cap: %d", pool.Size())
	}
	t.Logf("overflow shield OK: verified kept, size=%d", pool.Size())
}

// 回归：Save() 与并发更新不得有数据竞争（-race 检出）。
func TestSaveConcurrentWithUpdates(t *testing.T) {
	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	var results []CfstResult
	for i := 0; i < 50; i++ {
		results = append(results, CfstResult{IP: fmt.Sprintf("10.0.0.%d", i), Latency: 50, Speed: 10})
	}
	pool.AddCfstResults(results)

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				pool.ReportConn("10.0.0.1", true, 100, time.Millisecond, 0)
				pool.ReportDial("10.0.0.2", false, 0)
				pool.Save()
			}
		}()
	}
	wg.Wait()
}

// 回归：第一次拉黑过期后，再次连续失败必须能重新拉黑（旧代码一生只拉黑一次）。
func TestDeadSkipRepeated(t *testing.T) {
	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{{IP: "10.9.9.9", Latency: 50, Speed: 10}})

	// 两次失败 → 第一次拉黑
	pool.ReportConn("10.9.9.9", false, 0, time.Second, 0)
	pool.ReportConn("10.9.9.9", false, 0, time.Second, 0)
	if !pool.MaybeMarkDead("10.9.9.9", 50*time.Millisecond, 2) {
		t.Fatal("first dead-skip should fire")
	}
	// 拉黑期内重复调用不重复标记
	if pool.MaybeMarkDead("10.9.9.9", 50*time.Millisecond, 2) {
		t.Fatal("must not re-mark while already dead")
	}
	time.Sleep(60 * time.Millisecond) // 等待过期

	// 再次失败 → 必须能第二次拉黑
	pool.ReportConn("10.9.9.9", false, 0, time.Second, 0)
	if !pool.MaybeMarkDead("10.9.9.9", time.Minute, 2) {
		t.Fatal("dead-skip must be re-armable after expiry")
	}
}

// stall 分级：上游从未回字节 → no_response(失败)；只到握手就停滞 → tiny(中性)；
// 真流量中途停滞 → stall(失败)。防止握手风暴把好 IP 打成失败。
func TestClassifyStallTiers(t *testing.T) {
	f := NewForwarder(nil, 443, time.Second, 10*time.Second, time.Minute, 2, 2*time.Second, 64*1024, 0, 0, time.Second, time.Hour)
	cases := []struct {
		name     string
		up, down int64
		want     string
	}{
		{"silent upstream", 795, 0, "no_response"},
		{"handshake only", 795, 218, "tiny"},
		{"mid-session", 5000, 200 * 1024, "stall"},
	}
	for _, c := range cases {
		v, _ := f.classify(relayResult{stalled: true}, c.up, c.down, 5*time.Second)
		if v != c.want {
			t.Errorf("%s: verdict=%s want %s", c.name, v, c.want)
		}
	}
}

// 网络不可达期间：已验证 IP 累计大量失败也不得被淘汰（换网络后还能用）；
// 未验证的试用 IP 照常按失败数淘汰。
func TestVerifiedNeverEvictedByFailures(t *testing.T) {
	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "7.7.7.1", Latency: 10, Speed: 10}, // 将成为 verified
		{IP: "7.7.7.2", Latency: 10, Speed: 10}, // 普通试用
	})
	pool.ReportConn("7.7.7.1", true, 100000, time.Second, 0) // 真流量 → verified

	// 模拟"切到公司内网"：所有连接都失败
	for i := 0; i < 200; i++ {
		pool.ReportConn("7.7.7.1", false, 0, time.Second, 0)
		pool.ReportConn("7.7.7.2", false, 0, time.Second, 0)
	}
	a, okA := poolTop(pool, "7.7.7.1")
	if !okA || !a.Verified {
		t.Fatalf("verified IP must survive a network outage: present=%v %+v", okA, a)
	}
	if a.CumFail < 200 {
		t.Fatalf("failures should still be recorded for score decay: %+v", a)
	}
	if _, okB := poolTop(pool, "7.7.7.2"); okB {
		t.Fatalf("trial IP must still be evicted at fail-evict")
	}
	t.Logf("outage-proof OK: verified kept (cumfail=%d), trial evicted", a.CumFail)
}

// 深度清理：已验证 IP 只有同时满足「200 次连续失败 + 连续 10 轮 cfst 未出现」
// 才会被删除；网络中断期间（失败轮不推进轮次、成功会清零连败）永远触发不了。
func TestVerifiedDeepCleanup(t *testing.T) {
	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "6.6.6.1", Latency: 10, Speed: 10},
		{IP: "6.6.6.2", Latency: 10, Speed: 10},
	})
	pool.ReportConn("6.6.6.1", true, 100000, time.Second, 0) // verified, round 1

	// 200 次连续失败 + 长时间无流量（LastActive 已过期）
	for i := 0; i < 200; i++ {
		pool.ReportConn("6.6.6.1", false, 0, time.Second, 0)
	}
	pool.mu.Lock()
	pool.entries["6.6.6.1"].LastActive = time.Now().Add(-100 * time.Hour)
	pool.mu.Unlock()
	if _, ok := poolTop(pool, "6.6.6.1"); !ok {
		t.Fatal("verified IP must survive until ALL deep conditions are met (rounds not yet elapsed)")
	}

	// 9 轮未出现：仍不删
	for i := 0; i < 9; i++ {
		pool.AddCfstResults([]CfstResult{{IP: "6.6.6.2", Latency: 10, Speed: 10}})
	}
	if _, ok := poolTop(pool, "6.6.6.1"); !ok {
		t.Fatal("9 unseen rounds is not enough for deep cleanup")
	}

	// 第 10 轮未出现：深度清理
	pool.AddCfstResults([]CfstResult{{IP: "6.6.6.2", Latency: 10, Speed: 10}})
	if _, ok := poolTop(pool, "6.6.6.1"); ok {
		t.Fatal("verified IP should be deep-cleaned after 200 failures + 10 unseen rounds")
	}
	t.Logf("deep-cleanup OK")
}

// 深度清理不误伤：中途任意一次成功会清零连败，之后即使再失败也不满足条件。
func TestVerifiedDeepCleanupSafe(t *testing.T) {
	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{
		{IP: "6.6.6.3", Latency: 10, Speed: 10},
		{IP: "6.6.6.4", Latency: 10, Speed: 10},
	})
	pool.ReportConn("6.6.6.3", true, 100000, time.Second, 0)

	for i := 0; i < 150; i++ {
		pool.ReportConn("6.6.6.3", false, 0, time.Second, 0)
	}
	pool.ReportConn("6.6.6.3", true, 100000, time.Second, 0) // 一次成功 → 清零
	for i := 0; i < 150; i++ {
		pool.ReportConn("6.6.6.3", false, 0, time.Second, 0) // 150 < 200
	}
	for i := 0; i < 12; i++ {
		pool.AddCfstResults([]CfstResult{{IP: "6.6.6.4", Latency: 10, Speed: 10}})
	}
	if _, ok := poolTop(pool, "6.6.6.3"); !ok {
		t.Fatal("an IP with a recent success must not be deep-cleaned")
	}
	t.Logf("deep-cleanup safety OK (recent success also satisfies the 72h idle guard)")
}

// 扫描清单生成：原 ip.txt + 每个 verified IP 一行；无 extras 时返回空。
func TestBuildScanList(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/ip.txt", []byte("104.16.0.0/12\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path, err := buildScanList(dir, []string{"1.1.1.1", "2.2.2.2"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	if !strings.Contains(content, "104.16.0.0/12") ||
		!strings.Contains(content, "1.1.1.1") ||
		!strings.Contains(content, "2.2.2.2") {
		t.Fatalf("scan list content: %q", content)
	}
	// -f 参数被带入 cfst 命令行
	args := cfstArgs(CfstOpts{ScanFile: path})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-f "+path) {
		t.Fatalf("args missing -f: %v", args)
	}
	// 无 extras → 空路径、不带 -f
	if p2, _ := buildScanList(dir, nil); p2 != "" {
		t.Fatalf("empty extras should return empty path")
	}
}

// 内网场景证明 1：cfst 轮次失败时，轮次计数不推进。
// （断网/内网期间 cfst 必然失败 → "10 轮未出现"永远无法积累）
func TestFailedCfstRoundDoesNotAdvanceCounter(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ip.txt"), []byte("104.16.0.0/12\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)

	sched := &Scheduler{pool: pool, cfg: Config{
		CfstDir:  dir,
		CfstPath: filepath.Join(dir, "nonexistent-cfst"), // 模拟断网：cfst 无法运行
		CfstURL:  "https://speed.cloudflare.com/__down?bytes=1000",
	}}
	sched.runOnce() // 同步执行一轮（失败）

	pool.mu.Lock()
	r := pool.rounds
	pool.mu.Unlock()
	if r != 0 {
		t.Fatalf("failed cfst round must not advance the round counter, got %d", r)
	}
}

// 内网场景证明 2：断网导致的大量失败 + LastActive 过期 + 轮次无法推进，
// 已验证 IP 依然安全；即使随后有一次成功轮次（gap 只到 2），也不会被清理。
func TestDeepCleanupSafeDuringIntranetOutage(t *testing.T) {
	pool := NewPool(t.TempDir()+"/pool.json", 200, 5)
	pool.AddCfstResults([]CfstResult{{IP: "5.5.5.1", Latency: 10, Speed: 10}}) // round 1，LastSeenRound=1
	pool.ReportConn("5.5.5.1", true, 100000, time.Second, 0)                   // verified

	// 断网期间：500 次失败、时间已过 200 小时（LastActive 过期）
	for i := 0; i < 500; i++ {
		pool.ReportDial("5.5.5.1", false, 100)
	}
	pool.mu.Lock()
	pool.entries["5.5.5.1"].LastActive = time.Now().Add(-200 * time.Hour)
	pool.mu.Unlock()

	// 此时三条件中只有两条成立；轮次停在第 1 轮（cfst 无法运行），gap 只有 ……
	pool.AddCfstResults([]CfstResult{{IP: "5.5.5.2", Latency: 10, Speed: 10}}) // 模拟一次局部成功轮次，IP 未出现 → gap=2
	if _, ok := poolTop(pool, "5.5.5.1"); !ok {
		t.Fatal("verified IP must survive an intranet outage (rounds cannot advance to 10)")
	}

	// 网络恢复：cfst 强制重扫测到它 → LastSeenRound 刷新、连败清零
	pool.mu.Lock()
	pool.entries["5.5.5.1"].ConsecFail = 0 // 成功会清零（简化表示一次成功）
	pool.mu.Unlock()
	pool.AddCfstResults([]CfstResult{{IP: "5.5.5.1", Latency: 10, Speed: 10}})
	e, _ := poolTop(pool, "5.5.5.1")
	if e == nil || !e.Verified || e.LastSeenRound == 0 {
		t.Fatalf("after reconnection the IP must be refreshed and intact: %+v", e)
	}
	t.Logf("intranet-outage safety OK: verified kept, refreshes on reconnect (round=%d unseen=0)", e.LastSeenRound)
}
