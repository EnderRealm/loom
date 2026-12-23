package scope

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"loom/internal/config"
)

const (
	loomRemote  = "https://github.com/EnderRealm/loom.git"
	forgeRemote = "https://github.com/EnderRealm/forge.git"
	warpRemote  = "https://github.com/EnderRealm/warp.git"
)

// newStore isolates LOOM_HOME and its default knowledge store, holding the
// given scopes; with none the store has no truths/ at all.
func newStore(t *testing.T, scopes ...string) {
	t.Helper()
	t.Setenv("LOOM_HOME", t.TempDir())
	t.Setenv("LOOM_KNOWLEDGE_ROOT", "")
	for _, scope := range scopes {
		subdir(t, config.Home(), filepath.Join("knowledge", "truths", scope))
	}
}

// newCheckout builds a git checkout on this host, optionally holding a
// .loom-project marker — the shape a session's recorded cwd points at. The path
// is symlink-resolved because the walk resolves the cwd before reading.
func newCheckout(t *testing.T, marker string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if marker != "" {
		writeMarker(t, dir, marker)
	}
	return dir
}

// writeMarker plants a marker in dir and returns dir, so a fixture that needs
// one below a checkout's root still reads as a single line.
func writeMarker(t *testing.T, dir, value string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, markerName), []byte(value), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// subdir creates name under parent and returns it — the cwd of a session
// captured below the checkout's root.
func subdir(t *testing.T, parent, name string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestResolve(t *testing.T) {
	newStore(t, "loom", "forge")

	// A cwd below the repo root walks up to the root's marker, but a nearer one
	// wins — while the walk still stops at the root, so a stray marker in the
	// checkout's parent is out of reach.
	nested := subdir(t, newCheckout(t, "loom\n"), "sub")
	nearest := writeMarker(t, subdir(t, newCheckout(t, "loom\n"), "sub"), "forge\n")
	// An unusable marker doesn't end the chain: the walk continues up, so the
	// repo root's declaration still wins.
	unusable := writeMarker(t, subdir(t, newCheckout(t, "loom\n"), "vendored"), "ghostwheel\n")
	stray := writeMarker(t, t.TempDir(), "forge\n")
	captured := subdir(t, stray, "repo")
	subdir(t, captured, ".git")
	symlinked := newCheckout(t, "")
	if err := os.Symlink(filepath.Join(newCheckout(t, "forge"), markerName),
		filepath.Join(symlinked, markerName)); err != nil {
		t.Fatal(err)
	}

	notUTF8 := newCheckout(t, "")
	if err := os.WriteFile(filepath.Join(notUTF8, markerName), []byte{'l', 0xff, 'm'}, 0o644); err != nil {
		t.Fatal(err)
	}
	markerDir := newCheckout(t, "")
	subdir(t, markerDir, markerName)

	const loomKey = "github.com/enderrealm/loom"
	cases := []struct {
		name       string
		cwd        string
		remote     string
		want       string
		wantRemote string // the key the scope was derived from; "" for a marker
		wantErr    bool
	}{
		{name: "https remote", remote: "https://github.com/EnderRealm/loom.git", want: "loom", wantRemote: loomKey},
		{name: "ssh remote", remote: "git@github.com:EnderRealm/loom.git", want: "loom", wantRemote: loomKey},
		{name: "absent remote", remote: "  ", wantErr: true},
		{name: "scope without a store directory", remote: "https://github.com/EnderRealm/ticket.git", wantErr: true},
		// git_remote is client-supplied: a traversing basename must not
		// resolve to the knowledge root or its parent, both real directories.
		{name: "remote traversing out of the store", remote: "https://github.com/EnderRealm/loom.git/..", wantErr: true},
		{name: "remote naming the store itself", remote: "https://github.com/EnderRealm/loom.git/.", wantErr: true},

		{name: "marker agreeing with the remote", cwd: newCheckout(t, "loom\n"), remote: loomRemote,
			want: "loom"},
		{name: "marker disagreeing with the remote", cwd: newCheckout(t, "forge\n"), remote: loomRemote,
			want: "forge"},
		{name: "marker with no remote at all", cwd: newCheckout(t, "loom\n"), remote: "",
			want: "loom"},
		// Everything on this side is lowercase by construction, so a marker is
		// folded rather than rejected.
		{name: "mixed-case marker", cwd: newCheckout(t, "# the project\n\nLoom\n"), remote: forgeRemote,
			want: "loom"},
		{name: "cwd in a subdirectory of the checkout", cwd: nested, remote: forgeRemote,
			want: "loom"},
		{name: "nearest marker wins", cwd: nearest, remote: loomRemote,
			want: "forge"},
		{name: "unusable marker below a usable root marker", cwd: unusable, remote: forgeRemote,
			want: "loom"},

		// Every marker failure falls back rather than failing: a session that
		// resolves via its remote today must keep resolving.
		{name: "cwd absent from this host", cwd: filepath.Join(t.TempDir(), "moved"), remote: loomRemote,
			want: "loom", wantRemote: loomKey},
		{name: "no cwd recorded", cwd: "", remote: loomRemote, want: "loom", wantRemote: loomKey},
		{name: "relative cwd", cwd: "code/loom", remote: loomRemote, want: "loom", wantRemote: loomKey},
		{name: "cwd outside any checkout", cwd: t.TempDir(), remote: loomRemote, want: "loom", wantRemote: loomKey},
		{name: "checkout without a marker", cwd: newCheckout(t, ""), remote: loomRemote, want: "loom", wantRemote: loomKey},
		{name: "marker naming a scope the store lacks", cwd: newCheckout(t, "ghostwheel\n"), remote: loomRemote,
			want: "loom", wantRemote: loomKey},
		{name: "marker holding only comments", cwd: newCheckout(t, "# forge\n\n"), remote: loomRemote,
			want: "loom", wantRemote: loomKey},
		{name: "marker that is a directory", cwd: markerDir, remote: loomRemote, want: "loom", wantRemote: loomKey},
		{name: "marker that is not UTF-8", cwd: notUTF8, remote: loomRemote, want: "loom", wantRemote: loomKey},
		{name: "oversized marker", cwd: newCheckout(t, "forge\n"+strings.Repeat("#", maxMarkerBytes)), remote: loomRemote,
			want: "loom", wantRemote: loomKey},
		{name: "marker holding an unsafe name", cwd: newCheckout(t, "../forge\n"), remote: loomRemote,
			want: "loom", wantRemote: loomKey},
		{name: "symlinked marker", cwd: symlinked, remote: loomRemote, want: "loom", wantRemote: loomKey},
		{name: "marker above the repo root", cwd: captured, remote: loomRemote, want: "loom", wantRemote: loomKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolve(tc.cwd, tc.remote)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolve(%q, %q) = %+v, want error", tc.cwd, tc.remote, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolve(%q, %q): %v", tc.cwd, tc.remote, err)
			}
			if want := (resolution{scope: tc.want, remote: tc.wantRemote}); got != want {
				t.Fatalf("resolve(%q, %q) = %+v, want %+v", tc.cwd, tc.remote, got, want)
			}
		})
	}
}

// The scopes project state is kept for: what the store holds beside them — an
// archive, a schema file — is not a scope, and LOOM_KNOWLEDGE_ROOT names the
// store when it is set.
func TestListReadsTheScopesOfTheStoreInUse(t *testing.T) {
	newStore(t, "loom", "forge", "_archived")
	if err := os.WriteFile(filepath.Join(TruthsDir(), "_schema.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := List()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"forge", "loom"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("scopes = %v, want %v", got, want)
	}

	other := t.TempDir()
	subdir(t, other, filepath.Join("truths", "warp"))
	t.Setenv("LOOM_KNOWLEDGE_ROOT", other)
	got, err = List()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"warp"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("scopes under LOOM_KNOWLEDGE_ROOT = %v, want %v", got, want)
	}
}

// A rejected name is arbitrary input and the refusal is one line, so the echo
// is quoted and cut, by character rather than by byte.
func TestValidNameBoundsWhatItEchoes(t *testing.T) {
	newStore(t)
	for _, name := range []string{"/" + strings.Repeat("x", 500), "/" + strings.Repeat("é", 500), "a\nb" + strings.Repeat("x", 500)} {
		want := "unsafe scope " + strconv.Quote(string([]rune(name)[:echoLimit])) + "…"
		if err := ValidName(name); err == nil || err.Error() != want {
			t.Errorf("ValidName = %v, want %q", err, want)
		}
	}
}

// Every remote reaches the line bounded, and quoted when it carries a control
// character: none has been through ValidName.
func TestEchoRemotesBoundsAndQuotes(t *testing.T) {
	long := "github.com/" + strings.Repeat("x", echoLimit) + "/tools"
	c := Collision{Name: "tools", Remotes: []string{"github.com/a/tools", long, "github.com/b/tools\n"}}
	want := "github.com/a/tools, " + long[:echoLimit] + "…, \"github.com/b/tools\\n\""
	if got := c.EchoRemotes(); got != want {
		t.Fatalf("EchoRemotes = %q, want %q", got, want)
	}
}

func TestRemoteKeyStripsUserinfoAndFoldsClones(t *testing.T) {
	for in, want := range map[string]string{
		"https://u:secret@github.com/a/tools.git":      "github.com/a/tools",
		"https://token@github.com/a/tools":             "github.com/a/tools",
		"ssh://deploy@host/a/tools":                    "host/a/tools",
		"git@github.com:a/tools.git":                   "github.com/a/tools",
		"https://github.com/a/tools":                   "github.com/a/tools",
		"ftp://u:secret@host/a/tools.git":              "ftp://host/a/tools",
		"ftps://token@host/a/tools":                    "ftps://host/a/tools",
		"https://u:pass@secret@github.com/a/tools.git": "github.com/a/tools",
		"https://u:pass@still@secret@host/a/tools":     "host/a/tools",
		"ftp://u:pass@secret@host/a/tools.git":         "ftp://host/a/tools",
		"https://u:p@ss@host/a@b/tools":                "host/a@b/tools",
		"deploy@host:a/tools":                          "host:a/tools",
		"ftp://host/a@b/tools":                         "ftp://host/a@b/tools",
		"/var/folders/x/weft-1/origin":                 "/var/folders/x/weft-1/origin",
		"/var/user@home/origin":                        "/var/user@home/origin",
	} {
		if got := remoteKey(in); got != want {
			t.Errorf("remoteKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRemoteSetsCollisions(t *testing.T) {
	sets := remoteSets{}
	sets.add("tools", "github.com/b/tools")
	sets.add("tools", "github.com/a/tools")
	sets.add("tools", "github.com/a/tools")
	sets.add("loom", "github.com/enderrealm/loom")
	sets.add("origin", "/var/b/origin")
	sets.add("origin", "/var/a/origin")

	want := []Collision{
		{Name: "origin", Remotes: []string{"/var/a/origin", "/var/b/origin"}},
		{Name: "tools", Remotes: []string{"github.com/a/tools", "github.com/b/tools"}},
	}
	if got := sets.collisions(); !reflect.DeepEqual(got, want) {
		t.Fatalf("collisions = %+v, want %+v", got, want)
	}
}
