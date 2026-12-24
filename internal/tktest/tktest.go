// Package tktest gives tests one complete cross-project tk store and the two
// ways loom reads it: locally, and through a real `tk server` from a machine
// that holds no store. Everything is throwaway: HOME and TK_STORE_ROOT always
// point into the test's own directories, so no test reaches the machine's
// store or its server.
package tktest

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/EnderRealm/ticket/v8/pkg/ticket"
)

// tkModule is the tk these tests run, built from source because no released tk
// has `tk server` or hosted mode yet. It is pinned to a commit and installed by
// version, so loom's own ticket module stays on its release.
const tkModule = "github.com/EnderRealm/ticket/v8@v8.15.1-0.20261224212944-bf97222d48cd"

const token = "tktest-token"

// buildHome is the HOME the go command finds its caches under, read before any
// test moves HOME.
var buildHome = os.Getenv("HOME")

const catalog = `required_features: [root-namespace, cross-project-parents]
namespaces:
  _root: {kind: root}
  loom: {kind: project}
  warp: {kind: project}
  forge: {kind: project}
`

// Store is a central store holding Root and three projects.
type Store struct {
	Root string
	// Repos is each project's checkout. loom is found by its registered path,
	// warp by its origin remote and forge by its directory name.
	Repos map[string]string

	bin  string
	home string
}

// NewStore seeds the store, puts the pinned tk first on PATH and leaves the
// test reading the store locally.
func NewStore(t *testing.T) *Store {
	t.Helper()
	s := &Store{Root: t.TempDir(), bin: installTK(t), home: t.TempDir()}
	t.Setenv("PATH", s.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)

	s.Repos = map[string]string{
		"loom":  filepath.Join(t.TempDir(), "main-checkout"),
		"warp":  filepath.Join(t.TempDir(), "second-clone"),
		"forge": filepath.Join(t.TempDir(), "forge"),
	}
	for _, dir := range s.Repos {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		Git(t, dir, "init", "-q")
	}
	Git(t, s.Repos["warp"], "remote", "add", "origin", "git@example.com:enderrealm/warp.git")

	write(t, ticket.CatalogPath(s.Root), catalog, 0o644)
	write(t, filepath.Join(s.Root, "config.yaml"), "projects:\n  loom:\n    store: central\n  warp:\n    store: central\n  forge:\n    store: central\n", 0o644)
	write(t, filepath.Join(s.Root, ".ticket", "config.yaml"), "central_root: "+s.Root+"\n"+s.projects(), 0o644)
	for _, ns := range []string{"_root", "loom", "warp", "forge"} {
		if err := os.MkdirAll(filepath.Join(s.Root, "tickets", ns), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s.UseLocal(t)
	s.seed(t)
	return s
}

// projects is the `projects:` block both kinds of client machine carry.
func (s *Store) projects() string {
	return "projects:\n  loom:\n    path: " + s.Repos["loom"] + "\n"
}

// seed files the tickets: shared-0005 and crash-0006 are each a bare ID in two
// projects with different states, a loom ticket has a parent and a dependency
// in warp, the Root epic's children span projects, and three projects hold
// done bugs beside bugs that are not done.
func (s *Store) seed(t *testing.T) {
	t.Helper()
	ms := ticket.NewMultiStore(filepath.Join(s.Root, "tickets"))
	created := time.Now().Add(-2 * time.Hour)
	add := func(id string, typ ticket.TicketType, status ticket.Status, parent string, deps ...string) {
		t.Helper()
		created = created.Add(time.Minute)
		initial := status
		if typ == ticket.TypeEpic {
			initial = ticket.StatusBacklog
		} else if status == ticket.StatusDone {
			initial = ticket.StatusOpen
		}
		tk := &ticket.Ticket{
			ID: id, Type: typ, Status: initial, Parent: parent, Priority: 2,
			Deps: append([]string{}, deps...), Links: []string{}, Created: created,
			Title: "Ticket " + id,
			Body:  "\nWhy " + id + " matters.\n\n## Design\n\nChange cmd/" + strings.ReplaceAll(id, "/", "-") + ".go.\n\n## Acceptance Criteria\n\n- It holds.\n",
		}
		if err := ms.Create(tk); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		// Through tk's own write path, which stamps the completed date.
		if initial != status && typ != ticket.TypeEpic {
			if _, err := ticket.Mutate(ms, id, func(tk *ticket.Ticket) error {
				tk.Status = status
				return nil
			}); err != nil {
				t.Fatalf("%s to %s: %v", id, status, err)
			}
		}
	}
	add("_root/unified-0001", ticket.TypeEpic, "", "")
	add("warp/platform-0002", ticket.TypeEpic, "", "")
	add("forge/finished-0003", ticket.TypeEpic, "", "")
	add("loom/half-0004", ticket.TypeFeature, ticket.StatusDone, "_root/unified-0001")
	add("warp/half-0004", ticket.TypeFeature, ticket.StatusOpen, "_root/unified-0001")
	add("loom/shared-0005", ticket.TypeBug, ticket.StatusDone, "")
	add("warp/shared-0005", ticket.TypeFeature, ticket.StatusReady, "warp/platform-0002", "half-0004")
	add("warp/crash-0006", ticket.TypeBug, ticket.StatusDone, "")
	add("forge/crash-0006", ticket.TypeBug, ticket.StatusOpen, "")
	add("loom/leaf-0007", ticket.TypeFeature, ticket.StatusReady, "warp/platform-0002", "warp/shared-0005", "loom/shared-0005")
	add("forge/landed-0008", ticket.TypeBug, ticket.StatusTesting, "")
	add("forge/shipped-0009", ticket.TypeBug, ticket.StatusDone, "forge/finished-0003")
}

// Break adds a file no reader can parse to a namespace, which makes every
// reading of the store incomplete.
func (s *Store) Break(t *testing.T, ns string) {
	t.Helper()
	write(t, filepath.Join(s.Root, "tickets", ns, "broken-9999.md"), "---\nid: broken-9999\n\tstatus: : open\n---\n# Broken\n", 0o644)
}

// UseLocal points the test at the store on this machine.
func (s *Store) UseLocal(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", s.home)
	t.Setenv("TK_STORE_ROOT", s.Root)
}

// UseHosted moves the test to a machine whose tk config names the server at
// url and holds a token, the project paths and no store. extra is appended to
// that config. It returns the machine's HOME.
func (s *Store) UseHosted(t *testing.T, url, extra string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Setenv restores the variable when the test ends; hosted mode needs it
	// absent, not empty.
	t.Setenv("TK_STORE_ROOT", "")
	os.Unsetenv("TK_STORE_ROOT")
	write(t, filepath.Join(home, ".ticket", "config.yaml"), "server: "+url+"   # the graph service\n"+s.projects()+extra, 0o644)
	write(t, filepath.Join(home, ".ticket", "server-token"), token+"\n", 0o600)
	return home
}

// Serve runs `tk server` over the store on a loopback port and returns its URL
// and a func that stops it, which the test's end also does.
func (s *Store) Serve(t *testing.T) (url string, stop func()) {
	t.Helper()
	dir := t.TempDir()
	clients := filepath.Join(dir, "clients.yaml")
	write(t, clients, fmt.Sprintf("clients:\n  - name: loom\n    owner: true\n    token_sha256: %x\n", sha256.Sum256([]byte(token))), 0o600)

	cmd := exec.Command(filepath.Join(s.bin, "tk"), "server", "--listen", "127.0.0.1:0", "--clients", clients)
	cmd.Dir = dir
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); name != "HOME" && name != "TK_STORE_ROOT" && name != "TK_SOURCE" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "HOME="+s.home, "TK_STORE_ROOT="+s.Root)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	listening := make(chan string, 1)
	drained := make(chan struct{})
	var log strings.Builder
	go func() {
		defer close(drained)
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			log.WriteString(scanner.Text() + "\n")
			if _, addr, ok := strings.Cut(scanner.Text(), "listening on "); ok {
				listening <- addr
			}
		}
	}()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cmd.Process.Signal(syscall.SIGTERM)
		kill := time.AfterFunc(10*time.Second, func() { cmd.Process.Kill() })
		defer kill.Stop()
		<-drained
		cmd.Wait()
	}
	t.Cleanup(stop)
	select {
	case addr := <-listening:
		return "http://" + addr, stop
	case <-drained:
		t.Fatalf("tk server exited before listening:\n%s", log.String())
	case <-time.After(30 * time.Second):
		t.Fatal("tk server is not listening after 30s")
	}
	return "", nil
}

// Git runs git in dir under a fixed identity and returns its output.
func Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=loom test", "-c", "user.email=test@example.com"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// installTK builds the pinned tk and returns the directory holding it. A build
// that fails is a failure and never a skip: a skipped run proves nothing about
// hosted mode.
func installTK(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("go", "install", tkModule)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+buildHome, "GOBIN="+dir, "GOWORK=off", "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go install %s: %v\n%s", tkModule, err, out)
	}
	// The module's root package installs under the module's name.
	if err := os.Rename(filepath.Join(dir, "ticket"), filepath.Join(dir, "tk")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}
