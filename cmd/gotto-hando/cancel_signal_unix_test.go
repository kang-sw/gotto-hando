//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

func TestDirectLocalSignalCancellationPlainAndJSONL(t *testing.T) {
	signals := []struct {
		name string
		sig  os.Signal
	}{
		{"SIGINT", os.Interrupt},
		{"SIGTERM", syscall.SIGTERM},
	}

	for _, scase := range signals {
		for _, jsonl := range []bool{false, true} {
			mode := "plain"
			if jsonl {
				mode = "jsonl"
			}
			t.Run(scase.name+"_"+mode, func(t *testing.T) {
				args := []string{"local", "--delay", "0"}
				if jsonl {
					args = append(args, "--jsonl")
				}
				args = append(args, "kd[]shift", "sleep[]5s", "k[]a")

				cmd := exec.Command(dryrunBinPath, args...)
				stdoutPipe, err := cmd.StdoutPipe()
				if err != nil {
					t.Fatalf("StdoutPipe: %v", err)
				}
				var errBuf bytes.Buffer
				cmd.Stderr = &errBuf

				if err := cmd.Start(); err != nil {
					t.Fatalf("Start: %v", err)
				}

				var lines []string
				sc := bufio.NewScanner(stdoutPipe)
				signaled := false
				for sc.Scan() {
					line := sc.Text()
					lines = append(lines, line)
					// Wait until kd[]shift has streamed so signal.NotifyContext
					// is registered and sleep[]5s is active.
					if !signaled && (strings.Contains(line, "1 ok kd") || strings.Contains(line, `"cmd":"kd"`)) {
						signaled = true
						if err := cmd.Process.Signal(scase.sig); err != nil {
							t.Fatalf("Signal(%v): %v", scase.sig, err)
						}
					}
				}

				err = cmd.Wait()
				code := 0
				if err != nil {
					ee, ok := err.(*exec.ExitError)
					if !ok {
						t.Fatalf("Wait: %v", err)
					}
					code = ee.ExitCode()
				}

				out := strings.Join(lines, "\n") + "\n"
				if code != 1 {
					t.Fatalf("exit = %d, want 1 (stdout=%q stderr=%q)", code, out, errBuf.String())
				}
				if errBuf.Len() != 0 {
					t.Errorf("stderr = %q, want empty", errBuf.String())
				}
				if !signaled {
					t.Fatalf("kd result did not stream before exit:\n%s", out)
				}

				if !jsonl {
					for _, want := range []string{
						"1 ok kd",
						"2 err sleep[]5s: run canceled (E_CANCELED)",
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
				var errObj map[string]any
				if err := json.Unmarshal([]byte(lines[2]), &errObj); err != nil {
					t.Fatalf("decode err line: %v", err)
				}
				if errObj["status"] != "err" || errObj["code"] != "E_CANCELED" {
					t.Errorf("errObj = %+v, want status=err code=E_CANCELED", errObj)
				}
				var doneObj map[string]any
				if err := json.Unmarshal([]byte(lines[5]), &doneObj); err != nil {
					t.Fatalf("decode done line: %v", err)
				}
				if doneObj["event"] != "done" || doneObj["ok"] != float64(1) || doneObj["err"] != float64(1) || doneObj["skip"] != float64(1) || doneObj["held_released"] != float64(1) {
					t.Errorf("doneObj = %+v, want ok=1 err=1 skip=1 held_released=1", doneObj)
				}
			})
		}
	}
}
