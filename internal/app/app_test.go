package app

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type safeBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *safeBuffer) Reset() {
	s.mu.Lock()
	s.b.Reset()
	s.mu.Unlock()
}

func (s *safeBuffer) count(sub string) int {
	return strings.Count(s.String(), sub)
}

func baseConfig(listen string) []byte {
	cfg := map[string]any{
		"listen": listen,
		"storage": map[string]any{
			"endpoint":     "http://127.0.0.1:1",
			"region":       "auto",
			"accessKeyEnv": "TEST_R2_KEY",
			"secretKeyEnv": "TEST_R2_SECRET",
		},
		"sites": []map[string]any{
			{"id": "docs", "hosts": []string{"docs.test"}, "bucket": "bkt"},
		},
	}
	b, _ := json.Marshal(cfg)
	return b
}

func setupAppEnv(t *testing.T) {
	t.Helper()
	t.Setenv("TEST_R2_KEY", "key")
	t.Setenv("TEST_R2_SECRET", "secret")
	t.Setenv("MISSING_R2_KEY", "")
}

func TestParseLevel(t *testing.T) {
	for _, lvl := range []string{"debug", "info", "WARN", "warning", "error"} {
		if _, err := parseLevel(lvl); err != nil {
			t.Errorf("parseLevel(%q) = %v", lvl, err)
		}
	}
	if _, err := parseLevel("verbose"); err == nil {
		t.Fatal("expected invalid level error")
	}
}

func TestRunVersionAndValidation(t *testing.T) {
	setupAppEnv(t)
	var out, errOut safeBuffer
	if code := Run(context.Background(), []string{"-version"}, &out, &errOut); code != 0 {
		t.Fatalf("version code = %d", code)
	}
	if !strings.Contains(out.String(), "kheya dev (none)") {
		t.Fatalf("version output = %q", out.String())
	}
	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), []string{}, &out, &errOut); code != 2 {
		t.Fatalf("missing config code = %d", code)
	}
	if code := Run(context.Background(), []string{"-unknown"}, &out, &errOut); code != 2 {
		t.Fatalf("bad flag code = %d", code)
	}
	if code := Run(context.Background(), []string{"-config", "x", "-log-level", "verbose"}, &out, &errOut); code != 2 {
		t.Fatalf("bad log level code = %d", code)
	}
	if code := Run(context.Background(), []string{"-config", filepath.Join(t.TempDir(), "missing.json")}, &out, &errOut); code != 1 {
		t.Fatalf("missing file code = %d", code)
	}
}

func TestRunInitErrors(t *testing.T) {
	setupAppEnv(t)
	dir := t.TempDir()
	badFile := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badFile, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut safeBuffer
	if code := Run(context.Background(), []string{"-config", badFile}, &out, &errOut); code != 1 {
		t.Fatalf("invalid config code = %d", code)
	}

	missingEnv := filepath.Join(dir, "env.json")
	cfg := strings.Replace(string(baseConfig("127.0.0.1:0")), "TEST_R2_KEY", "MISSING_R2_KEY", 1)
	if err := os.WriteFile(missingEnv, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	errOut.Reset()
	if code := Run(context.Background(), []string{"-config", missingEnv}, &out, &errOut); code != 1 {
		t.Fatalf("missing env code = %d", code)
	}
	if !strings.Contains(errOut.String(), "init storage failed") {
		t.Fatalf("missing storage init log: %s", errOut.String())
	}

	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cacheCfg := filepath.Join(dir, "cache.json")
	if err := os.WriteFile(cacheCfg, baseConfigWithExtra(map[string]any{"cache": map[string]any{"dir": blocker}}), 0o600); err != nil {
		t.Fatal(err)
	}
	errOut.Reset()
	if code := Run(context.Background(), []string{"-config", cacheCfg}, &out, &errOut); code != 1 {
		t.Fatalf("cache init code = %d", code)
	}
	if !strings.Contains(errOut.String(), "init cache failed") {
		t.Fatalf("missing cache init log: %s", errOut.String())
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	listenCfg := filepath.Join(dir, "listen.json")
	if err := os.WriteFile(listenCfg, baseConfig(ln.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
	errOut.Reset()
	if code := Run(context.Background(), []string{"-config", listenCfg}, &out, &errOut); code != 1 {
		t.Fatalf("listen failure code = %d", code)
	}
	if !strings.Contains(errOut.String(), "listen failed") {
		t.Fatalf("missing listen failure log: %s", errOut.String())
	}
}

func baseConfigWithExtra(extra map[string]any) []byte {
	var cfg map[string]any
	_ = json.Unmarshal(baseConfig("127.0.0.1:0"), &cfg)
	for k, v := range extra {
		cfg[k] = v
	}
	b, _ := json.Marshal(cfg)
	return b
}

func TestRunLifecycleReloadAndShutdown(t *testing.T) {
	setupAppEnv(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, baseConfig("127.0.0.1:0"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errLog safeBuffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"-config", cfgPath, "-config-refresh", "10ms", "-log-level", "debug"}, &out, &errLog)
	}()

	waitFor := func(substr string, min int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for errLog.count(substr) < min {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %q x%d in logs:\n%s", substr, min, errLog.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor(`"msg":"listening"`, 1)

	// Tick-based reload.
	tmp := cfgPath + ".tmp"
	if err := os.WriteFile(tmp, baseConfigWithExtra(map[string]any{
		"sites": []map[string]any{{"id": "two", "hosts": []string{"two.test"}, "bucket": "bkt2"}},
	}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, cfgPath); err != nil {
		t.Fatal(err)
	}
	waitFor(`"msg":"config reloaded"`, 1)

	// SIGHUP reload.
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(`"msg":"config reloaded"`, 2)

	// Invalid reload should log failure and keep serving.
	if err := os.WriteFile(cfgPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(`"msg":"config reload failed"`, 1)

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d logs:\n%s", code, errLog.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after context cancel")
	}
	if !strings.Contains(errLog.String(), `"msg":"shutting down"`) {
		t.Fatalf("missing shutdown log:\n%s", errLog.String())
	}
}

func TestRunCanceledContext(t *testing.T) {
	setupAppEnv(t)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, baseConfig("127.0.0.1:0"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out, errLog safeBuffer
	if code := Run(ctx, []string{"-config", cfgPath}, &out, &errLog); code != 0 {
		t.Fatalf("canceled run code = %d logs:\n%s", code, errLog.String())
	}
}

func TestRunDirectoryConfig(t *testing.T) {
	setupAppEnv(t)
	dir := t.TempDir()
	configJSON := `{
		"listen": "127.0.0.1:0",
		"storage": {
			"endpoint": "http://127.0.0.1:1",
			"region": "auto",
			"accessKeyEnv": "TEST_R2_KEY",
			"secretKeyEnv": "TEST_R2_SECRET"
		}
	}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	siteJSON := `{"id":"docs","hosts":["docs.test"],"bucket":"bkt"}`
	if err := os.WriteFile(filepath.Join(dir, "docs.json"), []byte(siteJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errLog safeBuffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"-config", dir}, &out, &errLog)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(errLog.String(), `"msg":"listening"`) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for server start:\n%s", errLog.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(errLog.String(), `"sites":1`) {
		t.Fatalf("directory site count missing from log:\n%s", errLog.String())
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("run exit code = %d\n%s", code, errLog.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shutdown")
	}
}
