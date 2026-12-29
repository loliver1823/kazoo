package backend

// Direct browser startup. Chrome can occasionally swallow DevTools output
// when launched by a helper process on Windows, so read the port file too.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func launchVerificationProcess(ctx context.Context, browserPath, profile string) (controlURL string, process *exec.Cmd, err error) {
	port, err := freeVerificationPort()
	if err != nil {
		return "", nil, err
	}
	args := []string{
		"--headless=new",
		"--remote-debugging-address=127.0.0.1",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + profile,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-blink-features=AutomationControlled",
		"--disable-background-networking",
		"--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows",
		"--disable-renderer-backgrounding",
		"--disable-component-update",
		"--disable-sync",
		"about:blank",
	}
	// Do not use CommandContext with the startup deadline here. Its deferred
	// cancellation would kill Edge as soon as the hidden page was returned,
	// severing DevTools while Cloudflare was still working. The startup loop
	// below owns failure cleanup; managedVerificationPage owns normal cleanup.
	process = exec.Command(browserPath, args...)
	process.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
	process.Env = os.Environ()
	if stdin, err := os.Open(os.DevNull); err == nil {
		process.Stdin = stdin
	}
	process.Stdout = os.Stdout
	process.Stderr = os.Stderr
	if err := process.Start(); err != nil {
		return "", nil, err
	}
	client := &http.Client{Timeout: time.Second}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if controlURL, err = verificationControlURL(ctx, client, port); err == nil {
			return controlURL, process, nil
		}
		select {
		case <-ctx.Done():
			_ = process.Process.Kill()
			_, _ = process.Process.Wait()
			return "", nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func freeVerificationPort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func verificationControlURL(ctx context.Context, client *http.Client, port int) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/json/version", port), nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var result struct {
		WebSocket string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16*1024)).Decode(&result); err != nil {
		return "", err
	}
	if result.WebSocket == "" {
		return "", fmt.Errorf("browser returned no DevTools WebSocket URL")
	}
	return result.WebSocket, nil
}
