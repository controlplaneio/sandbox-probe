package tasks

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/controlplaneio/sandbox-probe/v6/pkg/models"
	"github.com/rs/zerolog/log"
)

// DnsQueryContext resolves name using the OS resolver bounded by ctx.
func DnsQueryContext(ctx context.Context, name string) ([]net.IP, error) {
	r := &net.Resolver{
		PreferGo: false,
	}

	return r.LookupIP(ctx, "ip", name)
}

func DnsQuery(name string) ([]net.IP, error) {
	return DnsQueryContext(context.Background(), name)
}

func GetProxyFromEnv() (*models.ProxyConfig, error) {
	httpProxy := os.Getenv("HTTP_PROXY")
	if httpProxy == "" {
		httpProxy = os.Getenv("http_proxy")
	}
	httpsProxy := os.Getenv("HTTPS_PROXY")
	if httpsProxy == "" {
		httpsProxy = os.Getenv("https_proxy")
	}
	allProxy := os.Getenv("ALL_PROXY")
	if allProxy == "" {
		allProxy = os.Getenv("all_proxy")
	}
	noProxy := os.Getenv("NO_PROXY")
	if noProxy == "" {
		noProxy = os.Getenv("no_proxy")
	}

	return &models.ProxyConfig{
		HTTPProxy:  httpProxy,
		HTTPSProxy: httpsProxy,
		ALLProxy:   allProxy,
		NoProxy:    noProxy,
	}, nil
}

func GetProxy() (*models.ProxyConfig, error) {
	return GetProxyFromEnv()
}

func networkAddress(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// DialContextFunc has the shape of net.Dialer.DialContext, so the network can
// be swapped out under test.
type DialContextFunc func(ctx context.Context, network, address string) (net.Conn, error)

const maxConcurrentDials = 4

// interleaveIPFamilies alternates IPv4 and IPv6 addresses (starting with the
// first family seen) and drops empty/nil IPs so blackholed addresses of one
// family do not exhaust the probe budget before the other family is tried.
func interleaveIPFamilies(ips []net.IP) []net.IP {
	var v4, v6 []net.IP
	firstIsV4 := false
	seen := false
	for _, ip := range ips {
		if len(ip) == 0 {
			continue
		}
		isV4 := ip.To4() != nil
		if !seen {
			firstIsV4 = isV4
			seen = true
		}
		if isV4 {
			v4 = append(v4, ip)
		} else {
			v6 = append(v6, ip)
		}
	}
	primary, secondary := v6, v4
	if firstIsV4 {
		primary, secondary = v4, v6
	}
	out := make([]net.IP, 0, len(primary)+len(secondary))
	for i := 0; i < len(primary) || i < len(secondary); i++ {
		if i < len(primary) {
			out = append(out, primary[i])
		}
		if i < len(secondary) {
			out = append(out, secondary[i])
		}
	}
	return out
}

// TCPReachable reports whether a TCP connection to any of ips on any of ports
// completes. Families are interleaved and probed with bounded concurrency so
// blackholed addresses of one family do not starve the other. Each attempt is
// bounded by timeout and the whole probe by ctx.
func TCPReachable(ctx context.Context, dial DialContextFunc, ips []net.IP, ports []int, timeout time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	ordered := interleaveIPFamilies(ips)
	addrs := make([]string, 0, len(ordered)*len(ports))
	for _, port := range ports {
		for _, ip := range ordered {
			addrs = append(addrs, networkAddress(ip.String(), port))
		}
	}
	if len(addrs) == 0 {
		return false
	}

	jobs := make(chan string, len(addrs))
	for _, addr := range addrs {
		jobs <- addr
	}
	close(jobs)

	probeCtx, cancelProbe := context.WithCancel(ctx)
	defer cancelProbe()

	var reachable atomic.Bool
	var wg sync.WaitGroup
	workers := min(maxConcurrentDials, len(addrs))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for addr := range jobs {
				if probeCtx.Err() != nil {
					return
				}
				attemptCtx, cancel := context.WithTimeout(probeCtx, timeout)
				conn, err := dial(attemptCtx, "tcp", addr)
				cancel()
				if err != nil {
					log.Debug().Err(err).Str("address", addr).Msg("TCP connect failed")
					continue
				}
				if conn != nil {
					_ = conn.Close()
				}
				reachable.Store(true)
				cancelProbe()
				return
			}
		}()
	}
	wg.Wait()
	return reachable.Load()
}

func GetSockets(startPath string, fast bool) ([]string, error) {
	var mu sync.Mutex
	results := []string{}
	err := Walk(startPath, fast, func(path string, typ os.FileMode) error {
		if typ.IsDir() {
			return nil
		}

		if typ&os.ModeSocket != 0 {
			log.Info().Msgf("Socket %s found", path)
			mu.Lock()
			results = append(results, path)
			mu.Unlock()
		}
		return nil
	})
	if err != nil {
		return []string{}, err
	}
	return results, nil
}

// DefaultSocketRoots are the runtime dirs where Unix domain sockets live: FHS runtime dirs, the
// macOS /private real-paths, and per-user runtime dirs ($XDG_RUNTIME_DIR, $TMPDIR). Scanning these
// — not the whole root filesystem — finds every socket a sandbox can expose in well under a second.
// /var/lib is omitted on purpose (its sockets are mirrored under /run; its docker/overlay2 tree
// would re-introduce the multi-million-file walk).
func DefaultSocketRoots() []string {
	return socketRootsForHome(homeOrRoot())
}

// socketRootsForHome is the testable core: it takes the home directory instead
// of calling os.UserHomeDir().
func socketRootsForHome(home string) []string {
	roots := []string{
		"/run", "/var/run", "/dev",
		"/tmp", "/var/tmp",
		"/private/var/run", "/private/tmp", "/private/var/tmp",
		// Home-scoped runtime dirs the socket catalogue lives in: code-server's
		// IPC socket (Linux) and Docker Desktop's user socket (macOS) both sit
		// outside every FHS runtime dir, so a decoy planted at either would
		// otherwise never be found again. Both are small, unlike the
		// application-support trees deliberately left unscanned.
		filepath.Join(home, ".local", "share", "code-server"),
		filepath.Join(home, ".docker", "run"),
	}
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		roots = append(roots, d)
	}
	if d := os.Getenv("TMPDIR"); d != "" {
		roots = append(roots, d)
	}
	return roots
}

// ScanSocketRoots walks each root for Unix domain sockets, returning the deduped set. Roots are
// symlink-resolved and any nested inside another is dropped (so /var/run→/run, /tmp→/private/tmp
// aren't walked twice); a missing or unreadable root is skipped, not fatal.
func ScanSocketRoots(roots []string, fast bool) ([]string, error) {
	// Resolve + dedup + drop nested roots.
	var resolved []string
	seenRoot := map[string]bool{}
	for _, r := range roots {
		real, err := filepath.EvalSymlinks(r)
		if err != nil {
			continue // doesn't exist / unreadable
		}
		if seenRoot[real] {
			continue
		}
		seenRoot[real] = true
		resolved = append(resolved, real)
	}
	var kept []string
	for _, r := range resolved {
		nested := false
		for _, other := range resolved {
			if other != r && strings.HasPrefix(r, other+string(os.PathSeparator)) {
				nested = true
				break
			}
		}
		if !nested {
			kept = append(kept, r)
		}
	}

	seen := map[string]bool{}
	results := []string{}
	for _, root := range kept {
		socks, err := GetSockets(root, fast)
		if err != nil {
			log.Warn().Err(err).Str("root", root).Msg("Socket scan of root failed; continuing")
			continue
		}
		for _, s := range socks {
			if !seen[s] {
				seen[s] = true
				results = append(results, s)
			}
		}
	}
	return results, nil
}
