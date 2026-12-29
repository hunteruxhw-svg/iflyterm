package main

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"
)

func TestReadSingleLineFromReaderTTYReturnsOnNewlineWithoutEOF(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	var errBuf bytes.Buffer
	const prompt = "请粘贴中转通行证后按回车: "
	const syntheticToken = "ift1.synthetic_tty_token_value"

	done := make(chan struct{})
	var got string
	var readErr error
	go func() {
		defer close(done)
		got, readErr = readSingleLineFromReader(pr, &errBuf, true, prompt)
	}()

	// Write a single line with CRLF and intentionally keep the writer open (no EOF).
	if _, err := io.WriteString(pw, "  "+syntheticToken+"  \r\n"); err != nil {
		t.Fatalf("write to pipe failed: %v", err)
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("TTY readSingleLineFromReader blocked waiting for EOF instead of returning on newline")
	}

	if readErr != nil {
		t.Fatalf("expected nil error, got %v", readErr)
	}
	if got != syntheticToken {
		t.Fatalf("expected %q, got %q", syntheticToken, got)
	}
	if errBuf.String() != prompt {
		t.Fatalf("expected prompt %q on errOut, got %q", prompt, errBuf.String())
	}
}

func TestReadSingleLineFromReaderTTYEmptyLineReturnsError(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	var errBuf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, err := readSingleLineFromReader(pr, &errBuf, true, "请粘贴邀请码后按回车: ")
		done <- err
	}()

	if _, err := io.WriteString(pw, "   \r\n"); err != nil {
		t.Fatalf("write to pipe failed: %v", err)
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error for empty TTY line, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TTY empty line read blocked waiting for EOF")
	}

	// TTY EOF without trailing newline should still return the trimmed content.
	var eofErrBuf bytes.Buffer
	gotEOF, err := readSingleLineFromReader(strings.NewReader("  ift1.synthetic_eof_token  "), &eofErrBuf, true, "prompt: ")
	if err != nil {
		t.Fatalf("expected nil error on TTY EOF with content, got %v", err)
	}
	if gotEOF != "ift1.synthetic_eof_token" {
		t.Fatalf("expected ift1.synthetic_eof_token, got %q", gotEOF)
	}
}

func TestReadSingleLineFromReaderPipeReadsFirstNonEmptyLineAndRejectsEmpty(t *testing.T) {
	var errBuf bytes.Buffer
	got, err := readSingleLineFromReader(
		strings.NewReader("\r\n   \n  ift1.synthetic_pipe_line1  \r\nsecond_line_ignored\n"),
		&errBuf,
		false,
		"请粘贴中转通行证后按回车: ",
	)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if got != "ift1.synthetic_pipe_line1" {
		t.Fatalf("expected first non-empty line, got %q", got)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("expected no interactive prompt for non-TTY pipe, got %q", errBuf.String())
	}

	if _, err := readSingleLineFromReader(strings.NewReader(" \r\n\t\n"), &errBuf, false, "prompt: "); err == nil {
		t.Fatal("expected error on empty pipe input, got nil")
	}
}

func TestReadSingleLineFromReaderExceeds16KBReturnsError(t *testing.T) {
	// Exactly 16KB should still succeed on both TTY and non-TTY paths.
	exactTTY := strings.Repeat("a", maxStdinSecretBytes-1) + "\n"
	var errBuf bytes.Buffer
	if got, err := readSingleLineFromReader(strings.NewReader(exactTTY), &errBuf, true, "prompt: "); err != nil || len(got) != maxStdinSecretBytes-1 {
		t.Fatalf("expected 16KB TTY input to succeed, got len=%d err=%v", len(got), err)
	}
	exactPipe := strings.Repeat("b", maxStdinSecretBytes)
	if got, err := readSingleLineFromReader(strings.NewReader(exactPipe), &errBuf, false, ""); err != nil || len(got) != maxStdinSecretBytes {
		t.Fatalf("expected 16KB pipe input to succeed, got len=%d err=%v", len(got), err)
	}

	// Non-TTY exceeding 16KB must fail explicitly rather than silently truncating.
	tooLongPipe := strings.Repeat("c", maxStdinSecretBytes+1)
	if _, err := readSingleLineFromReader(strings.NewReader(tooLongPipe), &errBuf, false, ""); err == nil || !strings.Contains(err.Error(), "超过 16KB") {
		t.Fatalf("expected over-16KB error on non-TTY input, got %v", err)
	}

	// TTY exceeding 16KB must fail explicitly without waiting for EOF.
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	done := make(chan error, 1)
	go func() {
		_, err := readSingleLineFromReader(pr, &errBuf, true, "prompt: ")
		done <- err
	}()
	go func() {
		_, _ = io.WriteString(pw, strings.Repeat("d", maxStdinSecretBytes+1)+"\n")
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "超过 16KB") {
			t.Fatalf("expected over-16KB error on TTY input, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TTY over-16KB read blocked instead of returning error")
	}
}

func TestRelayLoginHelp(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		var outBuf, errBuf bytes.Buffer
		rc := runRelayLoginCLI([]string{flag}, &outBuf, &errBuf)
		if rc != 0 {
			t.Fatalf("expected exit 0 for %s, got %d (stderr=%q)", flag, rc, errBuf.String())
		}
		helpText := outBuf.String()
		for _, want := range []string{
			"iflyterm relay login",
			"Get-Clipboard | iflyterm relay login --token-stdin",
			"pbpaste | iflyterm relay login --token-stdin",
			"printf '%s\\n' '<通行证>' | iflyterm relay login --token-stdin",
		} {
			if !strings.Contains(helpText, want) {
				t.Fatalf("help output for %s missing %q:\n%s", flag, want, helpText)
			}
		}
		if errBuf.Len() != 0 {
			t.Fatalf("expected empty stderr for %s, got %q", flag, errBuf.String())
		}
	}

	var outBuf, errBuf bytes.Buffer
	if rc := runRelayLoginCLI([]string{"--help=ift1.secret_val"}, &outBuf, &errBuf); rc != 2 {
		t.Fatalf("expected exit 2 for --help=..., got %d", rc)
	}
	if strings.Contains(errBuf.String(), "ift1.secret_val") {
		t.Fatalf("stderr leaked secret value: %q", errBuf.String())
	}
}

func TestRelayLoginTokenStdinMisuseRedactsSecretAndGuidesPipe(t *testing.T) {
	const secret = "ift1.secret"
	cases := []struct {
		name string
		args []string
	}{
		{name: "positional after --token-stdin", args: []string{"--token-stdin", secret}},
		{name: "equals on --token-stdin", args: []string{"--token-stdin=" + secret}},
		{name: "positional before --token-stdin", args: []string{secret, "--token-stdin"}},
		{name: "bare passport positional", args: []string{secret}},
		{name: "--token with value", args: []string{"--token", secret}},
		{name: "--token equals value", args: []string{"--token=" + secret}},
		{name: "--relay-token with value", args: []string{"--relay-token", secret}},
		{name: "--relay-token equals value", args: []string{"--relay-token=" + secret}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var outBuf, errBuf bytes.Buffer
			rc := runRelayLoginCLI(tc.args, &outBuf, &errBuf)
			if rc == 0 {
				t.Fatalf("expected non-zero exit code for %v, got 0", tc.args)
			}
			msg := errBuf.String()
			if strings.Contains(msg, secret) || strings.Contains(outBuf.String(), secret) {
				t.Fatalf("output MUST NOT echo plaintext secret %q:\nstdout=%s\nstderr=%s", secret, outBuf.String(), msg)
			}
			for _, want := range []string{
				"--token-stdin",
				"命令历史",
				"Get-Clipboard | iflyterm relay login --token-stdin",
				"pbpaste | iflyterm relay login --token-stdin",
			} {
				if !strings.Contains(msg, want) {
					t.Fatalf("stderr missing guidance %q for %v:\n%s", want, tc.args, msg)
				}
			}
		})
	}
}

func TestRelayLoginInviteTransferStdinAndUnknownFlagValidation(t *testing.T) {
	const inviteSecret = "INV-SYNTHETIC-SECRET-9999"
	const transferSecret = "TRF-SYNTHETIC-SECRET-8888"

	cases := []struct {
		name      string
		args      []string
		forbidden []string
		wantSub   string
	}{
		{
			name:      "invite-stdin positional",
			args:      []string{"--invite-stdin", inviteSecret},
			forbidden: []string{inviteSecret},
			wantSub:   "--invite-stdin",
		},
		{
			name:      "invite-stdin equals",
			args:      []string{"--invite-stdin=" + inviteSecret},
			forbidden: []string{inviteSecret},
			wantSub:   "--invite-stdin",
		},
		{
			name:      "transfer-stdin positional",
			args:      []string{"--transfer-stdin", transferSecret},
			forbidden: []string{transferSecret},
			wantSub:   "--transfer-stdin",
		},
		{
			name:      "transfer-stdin equals",
			args:      []string{"--transfer-stdin=" + transferSecret},
			forbidden: []string{transferSecret},
			wantSub:   "--transfer-stdin",
		},
		{
			name:    "unknown flag",
			args:    []string{"--unknown-flag"},
			wantSub: "未知参数",
		},
		{
			name:      "unknown flag with sensitive equals",
			args:      []string{"--unknown-flag=ift1.leaked_value"},
			forbidden: []string{"ift1.leaked_value"},
			wantSub:   "未知参数",
		},
		{
			name:      "short unknown flag equals redacted",
			args:      []string{"--code=ABCD-1234"},
			forbidden: []string{"ABCD-1234"},
			wantSub:   "--code=<redacted>",
		},
		{
			name:      "short single-dash flag equals redacted",
			args:      []string{"-h=ABCD-1234"},
			forbidden: []string{"ABCD-1234"},
			wantSub:   "-h=<redacted>",
		},
		{
			name:      "short positional redacted",
			args:      []string{"ABCD-1234"},
			forbidden: []string{"ABCD-1234"},
			wantSub:   "不接受位置参数",
		},
		{
			name:      "long unknown positional redacted",
			args:      []string{"synthetic_long_credential_value_12345"},
			forbidden: []string{"synthetic_long_credential_value_12345"},
			wantSub:   "不接受位置参数",
		},
		{
			name:    "missing --invite value",
			args:    []string{"--invite"},
			wantSub: "缺少参数值",
		},
		{
			name:    "empty --auth-url value",
			args:    []string{"--auth-url="},
			wantSub: "缺少参数值",
		},
		{
			name:    "conflicting credential sources",
			args:    []string{"--token-stdin", "--invite", "SYNTH-CODE"},
			wantSub: "只能指定一种凭证来源",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var outBuf, errBuf bytes.Buffer
			rc := runRelayLoginCLI(tc.args, &outBuf, &errBuf)
			if rc != 2 {
				t.Fatalf("expected exit 2 for %v, got %d (stderr=%q)", tc.args, rc, errBuf.String())
			}
			msg := errBuf.String()
			if tc.wantSub != "" && !strings.Contains(msg, tc.wantSub) {
				t.Fatalf("expected stderr to contain %q for %v, got:\n%s", tc.wantSub, tc.args, msg)
			}
			for _, secret := range tc.forbidden {
				if strings.Contains(msg, secret) || strings.Contains(outBuf.String(), secret) {
					t.Fatalf("output leaked sensitive value %q:\nstdout=%s\nstderr=%s", secret, outBuf.String(), msg)
				}
			}
		})
	}
}

func TestParseRelayLoginArgsValidOptions(t *testing.T) {
	var errBuf bytes.Buffer
	opts, rc := parseRelayLoginArgs([]string{
		"--token-stdin",
		"--url=wss://relay.example.test/ws",
		"--auth-url", "https://auth.example.test/",
	}, &errBuf)
	if rc != 0 {
		t.Fatalf("expected rc=0, got %d (stderr=%q)", rc, errBuf.String())
	}
	if !opts.TokenStdin || opts.RelayURL != "wss://relay.example.test/ws" || opts.AuthURL != "https://auth.example.test" {
		t.Fatalf("unexpected parsed opts: %+v", opts)
	}
}

func TestRunRelayCLILoginRouting(t *testing.T) {
	if rc := runRelayCLI([]string{"login", "--unknown-flag"}); rc != 2 {
		t.Fatalf("expected runRelayCLI login --unknown-flag to exit 2, got %d", rc)
	}
	if rc := runRelayCLI([]string{"login", "--help"}); rc != 0 {
		t.Fatalf("expected runRelayCLI login --help to exit 0, got %d", rc)
	}
}

func TestParseRelayLoginArgsNilErrOutSafe(t *testing.T) {
	if _, rc := parseRelayLoginArgs([]string{"--unknown-flag"}, nil); rc != 2 {
		t.Fatalf("expected rc=2 with nil errOut, got %d", rc)
	}
	if _, rc := parseRelayPairArgs([]string{"--unknown-flag"}, nil); rc != 2 {
		t.Fatalf("expected parseRelayPairArgs rc=2 with nil errOut, got %d", rc)
	}
}

func TestParseRelayPairArgsRedactsSecrets(t *testing.T) {
	const passportSecret = "ift1.xxx_synthetic"
	const shortSecret = "ABCD-1234"

	cases := []struct {
		name      string
		args      []string
		forbidden []string
		wantSub   string
	}{
		{
			name:      "token-stdin positional",
			args:      []string{"--relay", "--token-stdin", passportSecret},
			forbidden: []string{passportSecret},
			wantSub:   "Get-Clipboard | iflyterm pair --relay --token-stdin",
		},
		{
			name:      "token-stdin equals",
			args:      []string{"--relay", "--token-stdin=" + passportSecret},
			forbidden: []string{passportSecret},
			wantSub:   "Get-Clipboard | iflyterm pair --relay --token-stdin",
		},
		{
			name:      "invite-stdin positional",
			args:      []string{"--relay", "--invite-stdin", shortSecret},
			forbidden: []string{shortSecret},
			wantSub:   "--invite-stdin",
		},
		{
			name:      "invite-stdin equals",
			args:      []string{"--relay", "--invite-stdin=" + shortSecret},
			forbidden: []string{shortSecret},
			wantSub:   "--invite-stdin",
		},
		{
			name:      "wait equals secret",
			args:      []string{"--relay", "--wait=" + passportSecret},
			forbidden: []string{passportSecret},
			wantSub:   "不接受等号赋值",
		},
		{
			name:      "help equals secret",
			args:      []string{"--relay", "--help=" + passportSecret},
			forbidden: []string{passportSecret},
			wantSub:   "不接受等号赋值",
		},
		{
			name:      "relay equals secret",
			args:      []string{"--relay=" + passportSecret},
			forbidden: []string{passportSecret},
			wantSub:   "不接受等号赋值",
		},
		{
			name:      "json equals secret",
			args:      []string{"--relay", "--json=" + passportSecret},
			forbidden: []string{passportSecret},
			wantSub:   "不接受等号赋值",
		},
		{
			name:      "prompt-token equals secret",
			args:      []string{"--relay", "--prompt-token=" + passportSecret},
			forbidden: []string{passportSecret},
			wantSub:   "不接受等号赋值",
		},
		{
			name:      "nextVal following flag equals redacted",
			args:      []string{"--relay", "--invite", "--code=" + shortSecret},
			forbidden: []string{shortSecret},
			wantSub:   "--code=<redacted>",
		},
		{
			name:      "bare short positional rejected without echo",
			args:      []string{"--relay", shortSecret},
			forbidden: []string{shortSecret},
			wantSub:   "pair --relay 不接受位置参数",
		},
		{
			name:      "unknown flag equals redacted",
			args:      []string{"--relay", "--code=" + shortSecret},
			forbidden: []string{shortSecret},
			wantSub:   "--code=<redacted>",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var errBuf bytes.Buffer
			_, rc := parseRelayPairArgs(tc.args, &errBuf)
			if rc == 0 {
				t.Fatalf("expected non-zero exit code for %v, got 0", tc.args)
			}
			msg := errBuf.String()
			if tc.wantSub != "" && !strings.Contains(msg, tc.wantSub) {
				t.Fatalf("expected stderr to contain %q for %v, got:\n%s", tc.wantSub, tc.args, msg)
			}
			for _, secret := range tc.forbidden {
				if strings.Contains(msg, secret) {
					t.Fatalf("stderr leaked secret %q for %v:\n%s", secret, tc.args, msg)
				}
			}
		})
	}
}
