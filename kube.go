package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// What a pod can learn about itself without the Kubernetes API.
//
// The platform runs tenant pods with automountServiceAccountToken=false,
// enableServiceLinks=false and no Downward API, so everything here comes from
// the container's own view: the hostname, resolv.conf, mountinfo, cgroup v2
// files and /proc. Downward API variables are shown when present, so the page
// gets richer if the platform starts injecting them.

var startedAt = time.Now()

// fsRoot prefixes every file read, so tests can point it at a fixture tree.
var fsRoot = ""

func readFile(path string) string {
	b, err := os.ReadFile(fsRoot + path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

type kubeInfo struct {
	Pod       podInfo      `json:"pod"`
	Cluster   clusterInfo  `json:"cluster"`
	Resources resourceInfo `json:"resources"`
	Node      nodeInfo     `json:"node"`
	Process   processInfo  `json:"process"`
	Request   []pair       `json:"request"`
	Downward  []pair       `json:"downward_api"`
	Network   []netIface   `json:"network"`
}

type pair struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type podInfo struct {
	Name         string   `json:"name"`
	Namespace    string   `json:"namespace"`
	UID          string   `json:"uid,omitempty"`
	Container    string   `json:"container,omitempty"`
	IPs          []string `json:"ips"`
	ReadOnlyRoot bool     `json:"read_only_root_fs"`
	ServiceToken bool     `json:"service_account_token_mounted"`
}

type clusterInfo struct {
	Domain      string   `json:"cluster_domain"`
	APIServer   string   `json:"api_server"`
	APIVersion  string   `json:"api_version,omitempty"`
	APIPlatform string   `json:"api_platform,omitempty"`
	APIError    string   `json:"api_error,omitempty"`
	Nameservers []string `json:"nameservers"`
	Search      []string `json:"search"`
	Ndots       string   `json:"ndots,omitempty"`
}

type resourceInfo struct {
	CgroupV2     bool    `json:"cgroup_v2"`
	CPULimit     string  `json:"cpu_limit"` // "0.5" cores or "unlimited"
	CPUWeight    string  `json:"cpu_weight,omitempty"`
	CPUUsageSec  float64 `json:"cpu_usage_seconds"`
	Periods      int64   `json:"cpu_periods"`
	Throttled    int64   `json:"cpu_throttled_periods"`
	ThrottledSec float64 `json:"cpu_throttled_seconds"`
	MemLimit     int64   `json:"memory_limit_bytes"` // 0 = unlimited
	MemUsage     int64   `json:"memory_usage_bytes"`
	MemPeak      int64   `json:"memory_peak_bytes,omitempty"`
	OOMKills     int64   `json:"oom_kills"`
	PidsCurrent  string  `json:"pids_current,omitempty"`
	PidsMax      string  `json:"pids_max,omitempty"`
}

type nodeInfo struct {
	Kernel   string `json:"kernel"`
	UptimeS  int64  `json:"uptime_seconds"`
	Load     string `json:"load_average"`
	CPUs     int    `json:"cpus"`
	MemTotal int64  `json:"memory_total_bytes"`
}

type processInfo struct {
	PID        int    `json:"pid"`
	UID        int    `json:"uid"`
	GID        int    `json:"gid"`
	Started    string `json:"started_at"`
	UptimeS    int64  `json:"uptime_seconds"`
	GoVersion  string `json:"go_version"`
	Platform   string `json:"platform"`
	GOMAXPROCS int    `json:"gomaxprocs"`
	Goroutines int    `json:"goroutines"`
	HeapBytes  int64  `json:"heap_bytes"`
	SysBytes   int64  `json:"sys_bytes"`
}

type netIface struct {
	Name  string   `json:"name"`
	MTU   int      `json:"mtu"`
	MAC   string   `json:"mac,omitempty"`
	Addrs []string `json:"addrs"`
}

// ---------- parsers (pure, unit-tested) ----------

type resolv struct {
	Nameservers, Search []string
	Ndots               string
}

func parseResolv(s string) resolv {
	var r resolv
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "nameserver":
			r.Nameservers = append(r.Nameservers, f[1])
		case "search":
			r.Search = f[1:]
		case "options":
			for _, o := range f[1:] {
				if v, ok := strings.CutPrefix(o, "ndots:"); ok {
					r.Ndots = v
				}
			}
		}
	}
	return r
}

// namespaceFromSearch reads "<ns>.svc.<domain>" from the search list that the
// kubelet writes for ClusterFirst pods.
func namespaceFromSearch(search []string) (ns, domain string) {
	for _, s := range search {
		if i := strings.Index(s, ".svc."); i > 0 {
			return s[:i], s[i+len(".svc."):]
		}
	}
	return "", ""
}

var (
	rePodUID    = regexp.MustCompile(`/pods/([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/`)
	reContainer = regexp.MustCompile(`/pods/[0-9a-f-]{36}/containers/([^/\s]+)/`)
)

// parseMountinfo finds the pod UID and container name in the kubelet paths
// bind-mounted into the container (/etc/hosts, /dev/termination-log), and
// whether the root filesystem is read-only.
func parseMountinfo(s string) (uid, container string, roRoot, token bool) {
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 6 {
			continue
		}
		if uid == "" {
			if m := rePodUID.FindStringSubmatch(f[3]); m != nil {
				uid = m[1]
			}
		}
		if container == "" {
			if m := reContainer.FindStringSubmatch(f[3]); m != nil {
				container = m[1]
			}
		}
		if f[4] == "/" {
			roRoot = strings.Split(f[5], ",")[0] == "ro"
		}
		if f[4] == "/var/run/secrets/kubernetes.io/serviceaccount" {
			token = true
		}
	}
	return
}

// parseCPUMax turns cgroup v2 cpu.max ("50000 100000" or "max 100000") into cores.
func parseCPUMax(s string) string {
	f := strings.Fields(s)
	if len(f) != 2 {
		return ""
	}
	if f[0] == "max" {
		return "unlimited"
	}
	q, err1 := strconv.ParseFloat(f[0], 64)
	p, err2 := strconv.ParseFloat(f[1], 64)
	if err1 != nil || err2 != nil || p == 0 {
		return ""
	}
	return strconv.FormatFloat(q/p, 'f', -1, 64)
}

// parseFlat reads "key value" lines (cpu.stat, memory.events, meminfo).
func parseFlat(s string) map[string]int64 {
	m := map[string]int64{}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(strings.Replace(line, ":", " ", 1))
		if len(f) >= 2 {
			if n, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				m[f[0]] = n
			}
		}
	}
	return m
}

func parseInt(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// ---------- collection ----------

func collectResources() resourceInfo {
	r := resourceInfo{CgroupV2: readFile("/sys/fs/cgroup/cgroup.controllers") != ""}
	if !r.CgroupV2 {
		return r
	}
	r.CPULimit = parseCPUMax(readFile("/sys/fs/cgroup/cpu.max"))
	r.CPUWeight = readFile("/sys/fs/cgroup/cpu.weight")
	cs := parseFlat(readFile("/sys/fs/cgroup/cpu.stat"))
	r.CPUUsageSec = float64(cs["usage_usec"]) / 1e6
	r.Periods, r.Throttled = cs["nr_periods"], cs["nr_throttled"]
	r.ThrottledSec = float64(cs["throttled_usec"]) / 1e6
	if v := readFile("/sys/fs/cgroup/memory.max"); v != "max" {
		r.MemLimit = parseInt(v)
	}
	r.MemUsage = parseInt(readFile("/sys/fs/cgroup/memory.current"))
	r.MemPeak = parseInt(readFile("/sys/fs/cgroup/memory.peak"))
	r.OOMKills = parseFlat(readFile("/sys/fs/cgroup/memory.events"))["oom_kill"]
	r.PidsCurrent = readFile("/sys/fs/cgroup/pids.current")
	r.PidsMax = readFile("/sys/fs/cgroup/pids.max")
	return r
}

func collectNode() nodeInfo {
	n := nodeInfo{CPUs: runtime.NumCPU()}
	if v := strings.Fields(readFile("/proc/version")); len(v) >= 3 {
		n.Kernel = v[2]
	}
	if v := strings.Fields(readFile("/proc/uptime")); len(v) > 0 {
		f, _ := strconv.ParseFloat(v[0], 64)
		n.UptimeS = int64(f)
	}
	if v := strings.Fields(readFile("/proc/loadavg")); len(v) >= 3 {
		n.Load = strings.Join(v[:3], " · ")
	}
	n.MemTotal = parseFlat(readFile("/proc/meminfo"))["MemTotal"] * 1024
	return n
}

func collectProcess() processInfo {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return processInfo{
		PID: os.Getpid(), UID: os.Getuid(), GID: os.Getgid(),
		Started:    startedAt.UTC().Format("2006-01-02 15:04:05"),
		UptimeS:    int64(time.Since(startedAt).Seconds()),
		GoVersion:  runtime.Version(),
		Platform:   runtime.GOOS + "/" + runtime.GOARCH,
		GOMAXPROCS: runtime.GOMAXPROCS(0),
		Goroutines: runtime.NumGoroutine(),
		HeapBytes:  int64(ms.HeapAlloc),
		SysBytes:   int64(ms.Sys),
	}
}

func collectNetwork() (ifaces []netIface, ips []string) {
	list, _ := net.Interfaces()
	for _, i := range list {
		if i.Flags&net.FlagLoopback != 0 || i.Flags&net.FlagUp == 0 {
			continue
		}
		ni := netIface{Name: i.Name, MTU: i.MTU, MAC: i.HardwareAddr.String()}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			ni.Addrs = append(ni.Addrs, a.String())
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.IsGlobalUnicast() {
				ips = append(ips, ipn.IP.String())
			}
		}
		ifaces = append(ifaces, ni)
	}
	return
}

// downwardVars are shown only when set; none hold secrets.
var downwardVars = []string{"POD_NAME", "POD_NAMESPACE", "POD_IP", "POD_SERVICE_ACCOUNT", "NODE_NAME", "HOST_IP",
	"CPU_REQUEST", "CPU_LIMIT", "MEMORY_REQUEST", "MEMORY_LIMIT", "PORT"}

var requestHeaders = []string{"X-Forwarded-For", "X-Real-Ip", "X-Forwarded-Proto", "X-Forwarded-Host", "X-Request-Id", "Via", "Cf-Ray", "Cf-Ipcountry"}

// apiVersionCache keeps the API server answer for a while: the call can hang
// until its timeout when a network policy drops it.
var apiVersionCache struct {
	sync.Mutex
	at                     time.Time
	version, platform, err string
}

// apiServerVersion calls GET /version anonymously. No credentials are sent,
// so the server certificate is not verified (the pod has no CA mounted).
func apiServerVersion(ctx context.Context, hostport string) (version, platform, errMsg string) {
	c := &apiVersionCache
	c.Lock()
	defer c.Unlock()
	if time.Since(c.at) < 5*time.Minute {
		return c.version, c.platform, c.err
	}
	c.version, c.platform, c.err = fetchVersion(ctx, hostport)
	c.at = time.Now()
	return c.version, c.platform, c.err
}

func fetchVersion(ctx context.Context, hostport string) (string, string, string) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+hostport+"/version", nil)
	cl := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} // #nosec G402 -- anonymous, no credentials
	resp, err := cl.Do(req)
	if err != nil {
		return "", "", err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Sprintf("GET /version: HTTP %d (anonymous access not allowed)", resp.StatusCode)
	}
	var v struct{ GitVersion, Platform string }
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", "", err.Error()
	}
	return v.GitVersion, v.Platform, ""
}

func (a *app) kube(r *http.Request) kubeInfo {
	var k kubeInfo
	k.Pod.Name = a.hostname
	rc := parseResolv(readFile("/etc/resolv.conf"))
	k.Cluster.Nameservers, k.Cluster.Search, k.Cluster.Ndots = rc.Nameservers, rc.Search, rc.Ndots
	k.Pod.Namespace, k.Cluster.Domain = namespaceFromSearch(rc.Search)
	if v := os.Getenv("POD_NAMESPACE"); v != "" {
		k.Pod.Namespace = v
	}
	k.Pod.UID, k.Pod.Container, k.Pod.ReadOnlyRoot, k.Pod.ServiceToken = parseMountinfo(readFile("/proc/self/mountinfo"))
	k.Network, k.Pod.IPs = collectNetwork()
	k.Resources = collectResources()
	k.Node = collectNode()
	k.Process = collectProcess()

	if h, p := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT"); h != "" {
		k.Cluster.APIServer = net.JoinHostPort(h, p)
		k.Cluster.APIVersion, k.Cluster.APIPlatform, k.Cluster.APIError = apiServerVersion(r.Context(), k.Cluster.APIServer)
	}
	for _, name := range downwardVars {
		if v := os.Getenv(name); v != "" {
			k.Downward = append(k.Downward, pair{name, v})
		}
	}
	k.Request = append(k.Request, pair{"Host", r.Host}, pair{"Remote address", r.RemoteAddr}, pair{"Protocol", r.Proto})
	for _, h := range requestHeaders {
		if v := r.Header.Get(h); v != "" {
			k.Request = append(k.Request, pair{h, v})
		}
	}
	return k
}

func (a *app) kubePage(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, http.StatusOK, "kube", view{Title: "Kubernetes", Nav: "kube", Data: a.kube(r)})
}

func (a *app) apiKube(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.kube(r))
}

// bytesHuman formats bytes as "123 MiB".
func bytesHuman(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
