package chaos

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
	root := filepath.Join(dir, "state root")
	script := remoteStartScript(root, ctl, bin, args)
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
		"unspecified address":  func(o *Options) { o.LoadgenListen = "0.0.0.0:9466" },
		"IPv6 loopback":        func(o *Options) { o.LoadgenListen = "[::1]:9466" },
		"other loopback":       func(o *Options) { o.LoadgenListen = "127.0.0.2:9466" },
		"no host":              func(o *Options) { o.LoadgenListen = ":9466" },
	} {
		o := ok
		mod(&o)
		if err := validateRemote(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The wait script returns the exit status, or "lost" for a process that is
// gone without one, instead of waiting for ever.
func TestRemoteWaitScript(t *testing.T) {
	wait := func(dir string) string {
		out, err := exec.Command("sh", "-c", remoteWaitScript(dir)).Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(dir, name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	done := t.TempDir()
	write(done, "pid", "1\n")
	write(done, "rc", "137\n")
	if got := wait(done); got != "137" {
		t.Errorf("finished process: %q", got)
	}
	gone := t.TempDir()
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	write(gone, "pid", strconv.Itoa(dead.Process.Pid)+"\n")
	if got := wait(gone); got != "lost" {
		t.Errorf("vanished process: %q", got)
	}
}

// A state directory that is a symlink could be anyone's.
func TestOwnDirScript(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "state")
	if out, err := exec.Command("sh", "-c", ownDirScript(dir)).CombinedOutput(); err != nil {
		t.Fatalf("own directory: %v: %s", err, out)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode: %v, %v", st.Mode(), err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("sh", "-c", ownDirScript(link)).Run(); err == nil {
		t.Error("a symlink was accepted")
	}
}

func TestClockOffset(t *testing.T) {
	at := func(ms int) time.Time { return time.UnixMilli(int64(1_000_000 + ms)) }
	// The quickest exchange decides: 10 ms round trip, the other clock
	// 2 s ahead of its midpoint.
	off, unc := clockOffset([]clockSample{
		{sent: at(0), received: at(400), remote: at(2390)},
		{sent: at(500), received: at(510), remote: at(2505)},
	})
	if off != 2*time.Second || unc != 5*time.Millisecond {
		t.Fatalf("offset %s ± %s", off, unc)
	}
	for _, c := range []struct {
		off, unc time.Duration
		ok       bool
	}{
		{20 * time.Millisecond, 5 * time.Millisecond, true},
		{-20 * time.Millisecond, 5 * time.Millisecond, true},
		{2 * time.Second, 5 * time.Millisecond, false},
		{-2 * time.Second, 5 * time.Millisecond, false},
		{0, time.Second, false},
	} {
		if err := clocksAgree(c.off, c.unc); (err == nil) != c.ok {
			t.Errorf("clocksAgree(%s, %s) = %v", c.off, c.unc, err)
		}
	}
	if got, err := parseUnixTime("1700000000.000000005\n"); err != nil || !got.Equal(time.Unix(1700000000, 5)) {
		t.Errorf("parseUnixTime: %v, %v", got, err)
	}
	// A date without %N prints it back.
	if _, err := parseUnixTime("1700000000.%N"); err == nil {
		t.Error("accepted a date without nanoseconds")
	}
}

func TestRemoteDefaults(t *testing.T) {
	got := remoteDefaults(Options{}, "/home/ubuntu", "1000")
	if got.RemoteBin != "/home/ubuntu/.fleetwire/bin" || got.RemoteCA != "/home/ubuntu/.fleetwire/ca-bundle.pem" || got.RemoteDir != "/var/tmp/fleetwire-chaos-1000" {
		t.Errorf("defaults: %+v", got)
	}
	given := Options{RemoteBin: "/a", RemoteCA: "/b", RemoteDir: "/c"}
	if got := remoteDefaults(given, "/home/ubuntu", "1000"); got.RemoteBin != "/a" || got.RemoteCA != "/b" || got.RemoteDir != "/c" {
		t.Errorf("given paths replaced: %+v", got)
	}
	if err := validateRemote(Options{LoadgenHost: "h", LoadgenListen: "10.0.0.2:9466"}); err != nil {
		t.Errorf("paths left to the defaults: %v", err)
	}
}
