package shipper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/transport/internal/source"
	"loom/transport/internal/wire"
	"loom/transport/receiver"
)

const hookToken = "proxy-held-token"

// egressProxy stands in for the cloud VM's egress proxy: it attaches the
// receiver's bearer token, which the shipper does not hold, and records what
// the shipper sent and what the receiver answered.
type egressProxy struct {
	mu    sync.Mutex
	sent  []string // Authorization header as the shipper sent it
	froms []int64
	codes []int
}

func (p *egressProxy) record(auth string, from int64, code int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, auth)
	p.froms = append(p.froms, from)
	p.codes = append(p.codes, code)
}

func (p *egressProxy) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent, p.froms, p.codes = nil, nil, nil
}

// statusRecorder records the receiver's status before it reaches the
// shipper, so the record is complete by the time Hook returns.
type statusRecorder struct {
	http.ResponseWriter
	onStatus func(code int)
}

func (s *statusRecorder) WriteHeader(code int) {
	s.onStatus(code)
	s.ResponseWriter.WriteHeader(code)
}

// startHookReceiver runs the real receiver with a token behind an egressProxy
// and points LOOM_SERVER_URL at the proxy.
func startHookReceiver(t *testing.T, storage string) *egressProxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- receiver.Run(ctx, receiver.Options{Addr: addr, Storage: storage, Token: hookToken})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("receiver: %v", err)
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("receiver did not answer /healthz")
		}
		time.Sleep(10 * time.Millisecond)
	}

	p := &egressProxy{}
	rp := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: addr})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req wire.IngestRequest
		_ = json.Unmarshal(body, &req)
		auth := r.Header.Get("Authorization")
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+hookToken)
		rp.ServeHTTP(&statusRecorder{ResponseWriter: w, onStatus: func(code int) {
			p.record(auth, req.FromOffset, code)
		}}, r)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv(ServerURLEnv, proxy.URL)
	return p
}

func runHook(t *testing.T, transcript, cwd string) {
	t.Helper()
	in := fmt.Sprintf(`{"session_id":"ignored","transcript_path":%q,"cwd":%q,"hook_event_name":"Stop","stop_hook_active":false}`, transcript, cwd)
	if err := Hook(strings.NewReader(in)); err != nil {
		t.Fatalf("Hook: %v", err)
	}
}

func assertReceived(t *testing.T, received, transcript string) {
	t.Helper()
	want, err := os.ReadFile(transcript)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(received)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("received file differs from transcript:\ngot  %q\nwant %q", got, want)
	}
}

// Each invocation starts from offset 0 with no local state, as on a fresh
// VM: the first ships the whole transcript; a later one is refused with the
// receiver's resume point and sends only the bytes past it; one with nothing
// new is a replay. The received file stays byte-identical to the transcript
// throughout, and the shipper never sends a token of its own.
func TestHookShipsFromZeroAndResumesAtExpectedFrom(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LOOM_HOME", filepath.Join(home, ".loom"))
	storage := filepath.Join(home, "received")
	proxy := startHookReceiver(t, storage)

	const project = "-home-user-repo"
	const session = "0b6f9c1e-2d3a-4b5c-8d7e-6f5a4b3c2d1e"
	cwd := filepath.Join(home, "repo")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(home, ".claude", "projects", project, session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o755); err != nil {
		t.Fatal(err)
	}
	first := `{"type":"user","cwd":"/home/user/repo","message":"one"}` + "\n" +
		`{"type":"assistant","message":"two"}` + "\n"
	if err := os.WriteFile(transcript, []byte(first+`{"type":"partial`), 0o644); err != nil {
		t.Fatal(err)
	}
	received := filepath.Join(storage, source.ClaudeAgent, project, session+".jsonl")

	runHook(t, transcript, cwd)
	shipped := filepath.Join(home, "shipped.jsonl")
	if err := os.WriteFile(shipped, []byte(first), 0o644); err != nil {
		t.Fatal(err)
	}
	assertReceived(t, received, shipped)
	if fmt.Sprint(proxy.froms, proxy.codes) != "[0] [200]" {
		t.Fatalf("first ship: froms=%v codes=%v", proxy.froms, proxy.codes)
	}

	// The partial line completes and more turns land, as on a restored VM.
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`"}` + "\n" + `{"type":"assistant","message":"three"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	proxy.reset()
	runHook(t, transcript, cwd)
	assertReceived(t, received, transcript)
	if want := fmt.Sprintf("[0 %d] [409 200]", len(first)); fmt.Sprint(proxy.froms, proxy.codes) != want {
		t.Fatalf("resume: froms=%v codes=%v, want %s", proxy.froms, proxy.codes, want)
	}

	proxy.reset()
	runHook(t, transcript, cwd)
	assertReceived(t, received, transcript)
	if fmt.Sprint(proxy.froms, proxy.codes) != "[0] [200]" {
		t.Fatalf("replay: froms=%v codes=%v", proxy.froms, proxy.codes)
	}

	for _, auth := range proxy.sent {
		if auth != "" {
			t.Fatalf("shipper sent Authorization %q; the proxy holds the token", auth)
		}
	}
	meta, err := os.ReadFile(filepath.Join(storage, source.ClaudeAgent, project, session+".meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var identity wire.ProjectIdentity
	if err := json.Unmarshal(meta, &identity); err != nil || identity.Cwd != cwd || identity.RootSlug != project {
		t.Fatalf("identity = %+v, %v", identity, err)
	}
}

// LOOM_SERVER_URL is held to the same transport rule as server_url, and a
// refusal sends nothing.
func TestHookRefusesPlaintextServerURL(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	received := &capture{}
	srv := httptest.NewServer(received)
	defer srv.Close()
	tlsSrv := httptest.NewTLSServer(received)
	defer tlsSrv.Close()
	routeToServers(t, tlsSrv, srv)
	t.Setenv(ServerURLEnv, fmt.Sprintf("http://%s:%s", tlsHost, port(t, srv)))

	err := Hook(strings.NewReader(`{"transcript_path":"/nonexistent/p/s.jsonl","cwd":"/"}`))
	if !errors.Is(err, ErrTransportRefused) {
		t.Fatalf("err = %v, want a transport refusal", err)
	}
	if hits, _ := received.snapshot(); hits != 0 {
		t.Fatalf("receiver got %d requests", hits)
	}
}
