package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestTimeoutValidation(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"invalid syntax", []string{"local", "--timeout", "bogus", "qinfo"}},
		{"negative", []string{"local", "--timeout", "-1s", "qinfo"}},
		{"zero", []string{"local", "--timeout", "0", "qinfo"}},
		{"zero ms", []string{"local", "--timeout", "0ms", "qinfo"}},
		{"check invalid", []string{"local", "--check", "--timeout", "bogus", "qinfo"}},
		{"check zero", []string{"local", "--check", "--timeout", "0", "qinfo"}},
		{"check jsonl zero", []string{"local", "--jsonl", "--check", "--timeout", "0", "qinfo"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, errOut, code := runBin(t, "", tc.args...)
			if code != 2 {
				t.Fatalf("exit = %d, want 2 (stdout=%q stderr=%q)", code, out, errOut)
			}
			if out != "" {
				t.Errorf("stdout = %q, want empty", out)
			}
			if !strings.Contains(errOut, "E_VALIDATE") {
				t.Errorf("stderr = %q, want E_VALIDATE", errOut)
			}
		})
	}
}

func TestCancelOnStdinEOFValidation(t *testing.T) {
	t.Run("dash file rejected", func(t *testing.T) {
		out, errOut, code := runBin(t, "qinfo\n", "local", "--cancel-on-stdin-eof", "-f", "-")
		if code != 2 {
			t.Fatalf("exit = %d, want 2 (stdout=%q stderr=%q)", code, out, errOut)
		}
		if out != "" {
			t.Errorf("stdout = %q, want empty", out)
		}
		if !strings.Contains(errOut, "E_VALIDATE") || !strings.Contains(errOut, "--cancel-on-stdin-eof") {
			t.Errorf("stderr = %q, want E_VALIDATE mentioning --cancel-on-stdin-eof", errOut)
		}
	})

	t.Run("check dash file rejected", func(t *testing.T) {
		out, errOut, code := runBin(t, "qinfo\n", "local", "--check", "--cancel-on-stdin-eof", "-f", "-")
		if code != 2 {
			t.Fatalf("exit = %d, want 2 (stdout=%q stderr=%q)", code, out, errOut)
		}
		if out != "" {
			t.Errorf("stdout = %q, want empty", out)
		}
		if !strings.Contains(errOut, "E_VALIDATE") {
			t.Errorf("stderr = %q, want E_VALIDATE", errOut)
		}
	})

	t.Run("piped stdin without positional rejected", func(t *testing.T) {
		out, errOut, code := runBin(t, "qinfo\n", "local", "--cancel-on-stdin-eof")
		if code != 2 {
			t.Fatalf("exit = %d, want 2 (stdout=%q stderr=%q)", code, out, errOut)
		}
		if out != "" {
			t.Errorf("stdout = %q, want empty", out)
		}
		if !strings.Contains(errOut, "E_VALIDATE") || !strings.Contains(errOut, "--cancel-on-stdin-eof") {
			t.Errorf("stderr = %q, want E_VALIDATE mentioning --cancel-on-stdin-eof", errOut)
		}
	})

	t.Run("positional lines accepted under check", func(t *testing.T) {
		out, errOut, code := runBin(t, "", "local", "--check", "--cancel-on-stdin-eof", "qinfo")
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (stderr=%q)", code, errOut)
		}
		if out != "ok 1 lines\n" {
			t.Errorf("stdout = %q, want ok 1 lines", out)
		}
	})

	t.Run("file path accepted under check", func(t *testing.T) {
		path := writeTempFile(t, "qinfo\n")
		out, errOut, code := runBin(t, "", "local", "--check", "--cancel-on-stdin-eof", "-f", path)
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (stderr=%q)", code, errOut)
		}
		if out != "ok 1 lines\n" {
			t.Errorf("stdout = %q, want ok 1 lines", out)
		}
	})
}

func TestDirectLocalPlainTimeoutStreamsAndReleasesHeldKeys(t *testing.T) {
	out, errOut, code := runDryrunBinDirect(t, "local", "--timeout", "80ms", "--delay", "0", "kd[]shift", "sleep[]2s", "k[]a")
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (stdout=%q stderr=%q)", code, out, errOut)
	}
	if errOut != "" {
		t.Errorf("stderr = %q, want empty", errOut)
	}
	for _, want := range []string{
		"out ",
		"1 ok kd\n",
		"2 err sleep[]2s: run timed out (E_TIMEOUT)\n",
		"3 skip k\n",
		"1 warn kd auto-released shift\n",
		"done ok=1 err=1 skip=1",
		"held_released=1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}
}

func TestDirectLocalCancelOnStdinEOFPlainAndJSONL(t *testing.T) {
	for _, jsonl := range []bool{false, true} {
		name := "plain"
		if jsonl {
			name = "jsonl"
		}
		t.Run(name, func(t *testing.T) {
			args := []string{"local", "--cancel-on-stdin-eof", "--delay", "0"}
			if jsonl {
				args = append(args, "--jsonl")
			}
			args = append(args, "kd[]shift", "sleep[]5s", "k[]a")

			cmd := exec.Command(dryrunBinPath, args...)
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

			if err := cmd.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}

			var lines []string
			sc := bufio.NewScanner(stdoutPipe)
			closedStdin := false
			for sc.Scan() {
				line := sc.Text()
				lines = append(lines, line)
				// Once the first op (kd) has streamed, close stdin to trigger
				// --cancel-on-stdin-eof while sleep[]5s is in progress.
				if !closedStdin && (strings.Contains(line, "1 ok kd") || strings.Contains(line, `"cmd":"kd"`)) {
					closedStdin = true
					_ = stdinPipe.Close()
				}
			}
			if !closedStdin {
				_ = stdinPipe.Close()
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
			if !closedStdin {
				t.Fatalf("kd result was not streamed before process exit:\n%s", out)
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

func TestRemoteArgsDoNotForwardCancelOnStdinEOF(t *testing.T) {
	opts, err := parseArgs([]string{"devbox", "--cancel-on-stdin-eof", "--timeout", "10s", "qinfo"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	if !opts.CancelOnStdinEOF {
		t.Fatal("CancelOnStdinEOF = false, want true")
	}
	args := sshArgs(opts, forwardOptionsFrom(opts, false))
	for _, a := range args {
		if a == "--cancel-on-stdin-eof" {
			t.Fatalf("sshArgs forwarded --cancel-on-stdin-eof: %v", args)
		}
	}
	foundTimeout := false
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--timeout" && args[i+1] == "10s" {
			foundTimeout = true
		}
	}
	if !foundTimeout {
		t.Errorf("sshArgs = %v, want --timeout 10s forwarded", args)
	}
}

// Sanity check that open stdin pipe does not hang when --cancel-on-stdin-eof
// is rejected due to -f -.
func TestCancelOnStdinEOFFailsFastOnOpenStdinPipe(t *testing.T) {
	cmd := exec.Command(binPath, "local", "--cancel-on-stdin-eof", "-f", "-")
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	defer stdinPipe.Close()

	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case err := <-done:
		ee, ok := err.(*exec.ExitError)
		if !ok || ee.ExitCode() != 2 {
			t.Fatalf("wait err = %v, want exit 2 (stderr=%q)", err, errBuf.String())
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("command hung reading open stdin pipe instead of failing fast with E_VALIDATE")
	}
	if !strings.Contains(errBuf.String(), "E_VALIDATE") {
		t.Errorf("stderr = %q, want E_VALIDATE", errBuf.String())
	}
}
