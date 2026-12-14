package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const mountinfoFixture = `1200 1100 0:120 / / ro,relatime master:1 - overlay overlay rw,lowerdir=/x
1210 1200 8:1 /var/lib/kubelet/pods/0b6f8a2e-3c1d-4e5f-9a7b-1c2d3e4f5a6b/etc-hosts /etc/hosts rw,relatime - xfs /dev/sda1 rw
1211 1200 8:1 /var/lib/kubelet/pods/0b6f8a2e-3c1d-4e5f-9a7b-1c2d3e4f5a6b/containers/app/4a1b2c3d /dev/termination-log rw,relatime - xfs /dev/sda1 rw
`

func TestParseMountinfo(t *testing.T) {
	uid, c, ro, token := parseMountinfo(mountinfoFixture)
	if uid != "0b6f8a2e-3c1d-4e5f-9a7b-1c2d3e4f5a6b" || c != "app" || !ro || token {
		t.Fatalf("got uid=%q container=%q ro=%v token=%v", uid, c, ro, token)
	}
}

func TestParseResolv(t *testing.T) {
	r := parseResolv("search tenant-a.svc.cluster.local svc.cluster.local cluster.local\nnameserver 10.96.5.5\noptions ndots:5\n")
	if !reflect.DeepEqual(r.Nameservers, []string{"10.96.5.5"}) || r.Ndots != "5" || len(r.Search) != 3 {
		t.Fatalf("got %+v", r)
	}
	if ns, d := namespaceFromSearch(r.Search); ns != "tenant-a" || d != "cluster.local" {
		t.Fatalf("got ns=%q domain=%q", ns, d)
	}
	if ns, _ := namespaceFromSearch([]string{"example.com"}); ns != "" {
		t.Fatalf("non-cluster search gave %q", ns)
	}
}

func TestParseCPUMax(t *testing.T) {
	for in, want := range map[string]string{"50000 100000": "0.5", "200000 100000": "2", "max 100000": "unlimited", "": ""} {
		if got := parseCPUMax(in); got != want {
			t.Errorf("parseCPUMax(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBytesHuman(t *testing.T) {
	for in, want := range map[int64]string{512: "512 B", 134217728: "128.0 MiB", 1536: "1.5 KiB"} {
		if got := bytesHuman(in); got != want {
			t.Errorf("bytesHuman(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestKubePage(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"/etc/resolv.conf":                  "search shop.svc.cluster.local svc.cluster.local\nnameserver 10.96.5.5\n",
		"/proc/self/mountinfo":              mountinfoFixture,
		"/sys/fs/cgroup/cgroup.controllers": "cpu memory pids",
		"/sys/fs/cgroup/cpu.max":            "50000 100000",
		"/sys/fs/cgroup/cpu.stat":           "usage_usec 2500000\nnr_periods 10\nnr_throttled 3\nthrottled_usec 400000\n",
		"/sys/fs/cgroup/memory.max":         "268435456",
		"/sys/fs/cgroup/memory.current":     "67108864",
		"/sys/fs/cgroup/memory.events":      "low 0\noom 1\noom_kill 1\n",
	}
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := fsRoot
	fsRoot = root
	t.Cleanup(func() { fsRoot = old })
	t.Setenv("KUBERNETES_SERVICE_HOST", "") // no API call in tests
	t.Setenv("POD_NAMESPACE", "")

	a := &app{hostname: "web-7f9c", pages: loadPages()}
	w := httptest.NewRecorder()
	a.routes().ServeHTTP(w, httptest.NewRequest("GET", "/kubernetes", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{"shop", "0b6f8a2e-3c1d-4e5f-9a7b-1c2d3e4f5a6b", "0.5", "64.0 MiB", "256.0 MiB", "1 OOM kills", "Read-only"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}

	w = httptest.NewRecorder()
	a.routes().ServeHTTP(w, httptest.NewRequest("GET", "/api/pod", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"namespace":"shop"`) {
		t.Fatalf("api: %d %s", w.Code, w.Body.String())
	}
}
