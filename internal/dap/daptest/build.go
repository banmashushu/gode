// Package daptest supplies fixtures for integration tests that launch real Delve.
package daptest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// DuringBuild calls during while Delve's go build is blocked invoking the
// target package's compiler. Returning from during releases the build; calling
// cancel instead keeps it blocked until launch returns, to test process cleanup.
func DuringBuild(t *testing.T, root, module string, launch func(context.Context, string) error, during func(context.CancelFunc)) error {
	t.Helper()
	dir := t.TempDir()
	const toolName = "gode-test-compile-gate"
	bin := filepath.Join(dir, toolName)
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, "gode/internal/dap/daptest/testdata/tool")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build compiler gate: %v\n%s", err, out)
	}
	// Force this package through the compiler even with a warm build cache.
	source := fmt.Sprintf("package main\nconst compileGateNonce = %q\n", dir)
	if err := os.WriteFile(filepath.Join(root, "compile_gate_nonce.go"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	deadline, _ := ctx.Deadline()
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GODE_TEST_COMPILE_PACKAGE", module)
	t.Setenv("GODE_TEST_COMPILE_GATE", listener.Addr().String())

	done := make(chan struct{})
	var launchErr error
	go func() {
		launchErr = launch(ctx, "-toolexec="+toolName)
		_ = listener.Close() // Unblock Accept on early launch failure.
		close(done)
	}()
	defer func() {
		cancel()
		<-done
	}()
	conn, err := listener.Accept()
	if err != nil {
		if errors.Is(err, net.ErrClosed) {
			<-done
			if launchErr != nil {
				return launchErr
			}
		}
		t.Fatalf("Delve did not reach the target compiler: %v", err)
	}
	defer conn.Close()
	during(cancel)
	if ctx.Err() == nil {
		_ = conn.Close()
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-done:
		if ctx.Err() != nil {
			// Keep the gate closed: the compiler helper must disappear as a
			// consequence of launch cancellation, not by completing the build.
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			var b [1]byte
			if _, err := conn.Read(b[:]); !errors.Is(err, io.EOF) {
				t.Errorf("compiler helper still connected after cancellation: %v", err)
			}
		}
		return launchErr
	case <-timer.C:
		t.Fatal("debug launch did not finish before its deadline")
		return nil
	}
}
