//go:build windows

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func windowsDryrunBin(t *testing.T) string {
	t.Helper()
	if os.Getenv("GOTTO_HANDO_SKIP_SUBPROCESS_BUILDS") == "1" {
		t.Skip("subprocess builds disabled (GOTTO_HANDO_SKIP_SUBPROCESS_BUILDS=1)")
	}
	if dryrunBinPath != "" {
		return dryrunBinPath
	}
	bin := filepath.Join(t.TempDir(), "gotto-hando.exe")
	cmd := exec.Command("go", "build", "-tags", "dryrun", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build -tags dryrun: %v\n%s", err, out)
	}
	return bin
}

func runCtrlBreakAttempt(t *testing.T, bin string, jsonl bool) (lines []string, stderr string, exitCode int, elapsed time.Duration, signaled bool, ctrlErr error) {
	t.Helper()
	args := []string{"local", "--delay", "0"}
	if jsonl {
		args = append(args, "--jsonl")
	}
	args = append(args, "kd[]shift", "sleep[]10s", "k[]a")

	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf

	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	sc := bufio.NewScanner(stdoutPipe)
	for sc.Scan() {
		line := sc.Text()
		lines = append(lines, line)
		if !signaled && (strings.Contains(line, "1 ok kd") || strings.Contains(line, `"cmd":"kd"`)) {
			signaled = true
			if gerr := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(cmd.Process.Pid)); gerr != nil {
				ctrlErr = gerr
				_ = cmd.Process.Kill()
				break
			}
		}
	}

	err = cmd.Wait()
	elapsed = time.Since(start)
	stderr = errBuf.String()
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("Wait: %v", err)
		}
		exitCode = ee.ExitCode()
	}
	return lines, stderr, exitCode, elapsed, signaled, ctrlErr
}

func tryAllocConsole() bool {
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("AllocConsole")
	r1, _, _ := proc.Call()
	return r1 != 0
}

func assertWindowsCancelOutput(t *testing.T, lines []string, stderr string, exitCode int, elapsed time.Duration, signaled bool, jsonl bool) {
	t.Helper()
	out := strings.Join(lines, "\n") + "\n"
	if exitCode != 1 {
		t.Fatalf("exit = %d, want 1 (stdout=%q stderr=%q)", exitCode, out, stderr)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty", stderr)
	}
	if !signaled {
		t.Fatalf("kd result did not stream before exit:\n%s", out)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("cancel took %s, want prompt cancellation well under 10s", elapsed)
	}

	if !jsonl {
		for _, want := range []string{
			"1 ok kd",
			"2 err sleep[]10s: run canceled (E_CANCELED)",
			"3 skip k",
			"1 warn kd auto-released shift",
			"done ok=1 err=1 skip=1",
			"held_released=1",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("plain stdout missing %q:\n%s", want, out)
			}
		}
		return
	}

	if len(lines) != 6 {
		t.Fatalf("jsonl lines = %d, want 6 (start, ok, err, skip, warn, done):\n%s", len(lines), out)
	}
	var errObj, warnObj, doneObj map[string]any
	if err := json.Unmarshal([]byte(lines[2]), &errObj); err != nil {
		t.Fatalf("decode err line: %v", err)
	}
	if errObj["status"] != "err" || errObj["code"] != "E_CANCELED" {
		t.Errorf("errObj = %+v, want status=err code=E_CANCELED", errObj)
	}
	if err := json.Unmarshal([]byte(lines[4]), &warnObj); err != nil {
		t.Fatalf("decode warn line: %v", err)
	}
	if warnObj["status"] != "warn" || warnObj["cmd"] != "kd" {
		t.Errorf("warnObj = %+v, want status=warn cmd=kd", warnObj)
	}
	if err := json.Unmarshal([]byte(lines[5]), &doneObj); err != nil {
		t.Fatalf("decode done line: %v", err)
	}
	if doneObj["event"] != "done" || doneObj["ok"] != float64(1) || doneObj["err"] != float64(1) || doneObj["skip"] != float64(1) || doneObj["held_released"] != float64(1) {
		t.Errorf("doneObj = %+v, want ok=1 err=1 skip=1 held_released=1", doneObj)
	}
}

func TestWindowsConsoleCtrlBreakCancellationPlainAndJSONL(t *testing.T) {
	bin := windowsDryrunBin(t)
	for _, jsonl := range []bool{false, true} {
		mode := "plain"
		if jsonl {
			mode = "jsonl"
		}
		t.Run(mode, func(t *testing.T) {
			lines, stderr, code, elapsed, signaled, ctrlErr := runCtrlBreakAttempt(t, bin, jsonl)
			if errors.Is(ctrlErr, windows.ERROR_INVALID_HANDLE) && tryAllocConsole() {
				lines, stderr, code, elapsed, signaled, ctrlErr = runCtrlBreakAttempt(t, bin, jsonl)
			}
			if ctrlErr != nil {
				if errors.Is(ctrlErr, windows.ERROR_INVALID_HANDLE) {
					t.Skipf("no console attached for GenerateConsoleCtrlEvent: %v", ctrlErr)
				}
				t.Fatalf("GenerateConsoleCtrlEvent(CTRL_BREAK_EVENT): %v", ctrlErr)
			}
			assertWindowsCancelOutput(t, lines, stderr, code, elapsed, signaled, jsonl)
		})
	}
}

func TestWindowsCancelOnStdinEOFPlainAndJSONL(t *testing.T) {
	bin := windowsDryrunBin(t)
	for _, jsonl := range []bool{false, true} {
		mode := "plain"
		if jsonl {
			mode = "jsonl"
		}
		t.Run(mode, func(t *testing.T) {
			args := []string{"local", "--cancel-on-stdin-eof", "--delay", "0"}
			if jsonl {
				args = append(args, "--jsonl")
			}
			args = append(args, "kd[]shift", "sleep[]10s", "k[]a")

			cmd := exec.Command(bin, args...)
			stdinPipe, err := cmd.StdinPipe()
			if err != nil {
				t.Fatalf("StdinPipe: %v", err)
			}
			stdoutPipe, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatalf("StdoutPipe: %v", err)
			}
			var errBuf bytes.Buffer
			cmd.Stderr = &errBuf

			start := time.Now()
			if err := cmd.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}

			var lines []string
			sc := bufio.NewScanner(stdoutPipe)
			closedStdin := false
			for sc.Scan() {
				line := sc.Text()
				lines = append(lines, line)
				if !closedStdin && (strings.Contains(line, "1 ok kd") || strings.Contains(line, `"cmd":"kd"`)) {
					closedStdin = true
					_ = stdinPipe.Close()
				}
			}
			if !closedStdin {
				_ = stdinPipe.Close()
			}

			err = cmd.Wait()
			elapsed := time.Since(start)
			code := 0
			if err != nil {
				ee, ok := err.(*exec.ExitError)
				if !ok {
					t.Fatalf("Wait: %v", err)
				}
				code = ee.ExitCode()
			}
			assertWindowsCancelOutput(t, lines, errBuf.String(), code, elapsed, closedStdin, jsonl)
		})
	}
}
