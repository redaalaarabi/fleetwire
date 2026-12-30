package chaos

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"plain":     `'plain'`,
		"a b":       `'a b'`,
		"it's":      `'it'\''s'`,
		"$(rm -rf)": `'$(rm -rf)'`,
		"":          `''`,
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

// The start script is run by a real shell with a stand-in for the load
// generator: the token must reach it through the environment only, its
// arguments must arrive unchanged, and the exit status must be recorded.
func TestRemoteStartScript(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake loadgen")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$FLEETWIRE_TENANT_TOKEN\" \"$@\" > \"$(dirname \"$0\")/seen\"\nexit 3\n"
	if err := os.WriteFile(bin, []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	ctl := filepath.Join(dir, "run's dir")
	args := []string{"run", "-ca-file", "/with space/ca.pem", "-api", "https://h:8443/$x"}
	script := remoteStartScript(ctl, bin, args)
	if strings.Contains(script, "fwt_secret") {
		t.Fatal("script contains the token")
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.Stdin = strings.NewReader("fwt_secret\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script: %v: %s", err, out)
	}
	var rc []byte
	for range 100 {
		var err error
		if rc, err = os.ReadFile(filepath.Join(ctl, "rc")); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if strings.TrimSpace(string(rc)) != "3" {
		t.Fatalf("rc = %q, want 3", rc)
	}
	seen, err := os.ReadFile(filepath.Join(dir, "seen"))
	if err != nil {
		t.Fatal(err)
	}
	want := "fwt_secret\n" + strings.Join(args, "\n") + "\n"
	if string(seen) != want {
		t.Fatalf("loadgen saw %q, want %q", seen, want)
	}
	if pid, err := os.ReadFile(filepath.Join(ctl, "pid")); err != nil || strings.TrimSpace(string(pid)) == "" {
		t.Fatalf("pid file: %q, %v", pid, err)
	}
}

func TestValidateRemote(t *testing.T) {
	ok := Options{LoadgenHost: "me@10.0.0.2", RemoteDir: "/tmp/x", RemoteBin: "/opt/bin", RemoteCA: "/opt/ca.pem", LoadgenListen: "10.0.0.2:9466"}
	if err := validateRemote(ok); err != nil {
		t.Fatal(err)
	}
	if err := validateRemote(Options{}); err != nil {
		t.Fatalf("a local run needs no remote options: %v", err)
	}
	for name, mod := range map[string]func(*Options){
		"relative dir":         func(o *Options) { o.RemoteDir = "x" },
		"relative bin":         func(o *Options) { o.RemoteBin = "bin" },
		"relative ca":          func(o *Options) { o.RemoteCA = "ca.pem" },
		"option as host":       func(o *Options) { o.LoadgenHost = "-oProxyCommand=x" },
		"gateway address":      func(o *Options) { o.LoadgenListen = "172.31.250.1:9466" },
		"loopback address":     func(o *Options) { o.LoadgenListen = "127.0.0.1:9466" },
		"address without port": func(o *Options) { o.LoadgenListen = "10.0.0.2" },
	} {
		o := ok
		mod(&o)
		if err := validateRemote(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
