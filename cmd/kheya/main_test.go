package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmdArgs := append([]string{"-test.run=TestHelperProcess", "--"}, args...)
	cmd := exec.Command(os.Args[0], cmdArgs...)
	cmd.Env = append(os.Environ(), "KHEYA_TEST_HELPER=1")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestHelperProcess(t *testing.T) {
	if os.Getenv("KHEYA_TEST_HELPER") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	os.Args = append([]string{"kheya"}, args...)
	main()
	os.Exit(0)
}

func TestVersionFlag(t *testing.T) {
	out, err := runCLI(t, "-version")
	if err != nil {
		t.Fatalf("version failed: %v: %s", err, out)
	}
	if !strings.HasPrefix(out, "kheya ") {
		t.Fatalf("unexpected version output: %q", out)
	}
}

func TestMissingConfigFlag(t *testing.T) {
	out, err := runCLI(t)
	if err == nil {
		t.Fatalf("expected non-zero exit, got output %q", out)
	}
	if !strings.Contains(out, "-config is required") {
		t.Fatalf("unexpected error output: %q", out)
	}
}
