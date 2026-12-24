package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTicketConfig(t *testing.T, content string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TK_STORE_ROOT", "")
	os.Unsetenv("TK_STORE_ROOT")
	dir := filepath.Join(home, ".ticket")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestHostedTicketsSetting(t *testing.T) {
	const def = "<dir>/server-token"
	for _, c := range []struct {
		name, config string
		url, token   string
		err          string
	}{
		{name: "no server key", config: "central_root: /x\nprojects:\n  loom:\n    server: https://nested.example\n"},
		{name: "commented out", config: "# server: https://tk.example\n"},
		{name: "empty", config: "server: \"\"\n"},
		{name: "null", config: "server: ~\n"},
		{name: "https, slash trimmed", config: "server: https://tk.example/\n", url: "https://tk.example", token: def},
		{name: "quoted, commented", config: "server: \"https://tk.example\"  # studio\nserver_token_file: /etc/tk token   # the default\n", url: "https://tk.example", token: "/etc/tk token"},
		{name: "loopback http", config: "server: http://127.0.0.1:7600\n", url: "http://127.0.0.1:7600", token: def},
		{name: "loopback v6", config: "server: http://[::1]:7600\n", url: "http://[::1]:7600", token: def},
		{name: "plain http", config: "server: http://tk.example\n", err: "plain http to a non-loopback host"},
		{name: "plain http by name", config: "server: http://localhost:7600\n", err: "plain http to a non-loopback host"},
		{name: "no host", config: "server: tk.example\n", err: "not an http(s) URL"},
		{name: "relative token file", config: "server: https://tk.example\nserver_token_file: tok\n", err: "must be an absolute path"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := writeTicketConfig(t, c.config)
			got, err := HostedTickets()
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("err = %v, want %q", err, c.err)
				}
				return
			}
			want := TicketServer{URL: c.url, TokenFile: strings.ReplaceAll(c.token, "<dir>", dir)}
			if err != nil || got != want {
				t.Errorf("HostedTickets = %+v, %v, want %+v", got, err, want)
			}
		})
	}

	// An isolated store is never hosted, whatever the machine's config says,
	// and a broken override is an error rather than a way back to it.
	writeTicketConfig(t, "server: https://tk.example\n")
	t.Setenv("TK_STORE_ROOT", t.TempDir())
	if got, err := HostedTickets(); err != nil || got.URL != "" {
		t.Errorf("under TK_STORE_ROOT: %+v, %v, want the local store", got, err)
	}
	t.Setenv("TK_STORE_ROOT", "")
	if _, err := HostedTickets(); err == nil {
		t.Error("an empty TK_STORE_ROOT was accepted")
	}

	// No config at all is a machine without tk, not a hosted one.
	t.Setenv("HOME", t.TempDir())
	os.Unsetenv("TK_STORE_ROOT")
	if got, err := HostedTickets(); err != nil || got.URL != "" {
		t.Errorf("without a config: %+v, %v, want the local store", got, err)
	}
}

func TestTicketServerToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server-token")
	s := TicketServer{URL: "https://tk.example", TokenFile: path}
	if _, err := s.Token(); err == nil {
		t.Error("a missing token file was accepted")
	}
	for _, c := range []struct {
		content string
		mode    os.FileMode
		want    string
		err     string
	}{
		{" secret\n", 0o600, "secret", ""},
		{"secret\n", 0o640, "", "chmod 600"},
		{"secret\n", 0o604, "", "chmod 600"},
		{"\n", 0o600, "", "is empty"},
	} {
		if err := os.WriteFile(path, []byte(c.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, c.mode); err != nil {
			t.Fatal(err)
		}
		got, err := s.Token()
		if got != c.want || (c.err == "") != (err == nil) || (err != nil && (!strings.Contains(err.Error(), c.err) || strings.Contains(err.Error(), "secret"))) {
			t.Errorf("Token of %q mode %o = %q, %v, want %q, %q", c.content, c.mode, got, err, c.want, c.err)
		}
	}
}
