// This go -toolexec helper pauses only the test module's real compile action.
package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func main() {
	tool := os.Args[1]
	base := strings.TrimSuffix(filepath.Base(tool), ".exe")
	if base == "compile" && os.Getenv("TOOLEXEC_IMPORTPATH") == os.Getenv("GODE_TEST_COMPILE_PACKAGE") && !slices.Contains(os.Args[2:], "-V=full") {
		conn, err := net.DialTimeout("tcp", os.Getenv("GODE_TEST_COMPILE_GATE"), 5*time.Second)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		// The test closes the connection to let this compile action proceed.
		_, err = io.Copy(io.Discard, conn)
		_ = conn.Close()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}

	cmd := exec.Command(tool, os.Args[2:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
