package tasks

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDnsQuery(t *testing.T) {
	tests := []struct {
		name        string
		hostname    string
		expectError bool
		expectIPs   bool
	}{
		{
			name:        "valid hostname localhost",
			hostname:    "localhost",
			expectError: false,
			expectIPs:   true,
		},
		{
			name:        "valid hostname google.com",
			hostname:    "google.com",
			expectError: false,
			expectIPs:   true,
		},
		{
			name:        "invalid hostname non-existent domain",
			hostname:    "this-domain-definitely-does-not-exist-12345.com",
			expectError: true,
			expectIPs:   false,
		},
		{
			name:        "empty hostname",
			hostname:    "",
			expectError: true,
			expectIPs:   false,
		},
		{
			name:        "valid hostname dns.google",
			hostname:    "dns.google",
			expectError: false,
			expectIPs:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ips, err := DnsQuery(tt.hostname)

			if tt.expectError {
				assert.Error(t, err, "dnsQuery(%s) expected error but got none", tt.hostname)
				return
			}

			assert.Greater(t, len(ips), 0, "dnsQuery(%s) returned an empty array of ips", tt.hostname)
		})
	}
}

func TestGetProxy(t *testing.T) {
	// getProxy should always return a result without error
	// It may return empty proxy settings if none are configured
	cfg, err := GetProxy()

	// Should not return an error
	assert.NoError(t, err, "getProxy() should not return an error")

	// Should return a non-nil config
	assert.NotNil(t, cfg, "getProxy() should return a non-nil tasks.models.ProxyConfig")

	// Log the proxy configuration for debugging
	t.Logf("Proxy configuration:")
	t.Logf("  HTTP_PROXY:  %s", cfg.HTTPProxy)
	t.Logf("  HTTPS_PROXY: %s", cfg.HTTPSProxy)
	t.Logf("  ALL_PROXY:   %s", cfg.ALLProxy)
	t.Logf("  NO_PROXY:    %s", cfg.NoProxy)
	t.Logf("  SOCKS_PROXY: %s", cfg.SOCKSProxy)
	t.Logf("  PAC_URL:     %s", cfg.PACURL)
}

func Test_getSockets(t *testing.T) {
	// Test getSockets function

	t.Log("Starting get sockets scan in /var/run/")

	sockets, err := GetSockets("/var/run/", false)
	require.NoError(t, err)
	for _, socket := range sockets {
		t.Logf("found socket: %s", socket)
	}
}

func Test_ScanSocketRoots_dedupAndNesting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain sockets and the /tmp layout are POSIX-only")
	}
	// Short /tmp base: macOS caps Unix socket bind paths at ~104 chars, which t.TempDir() blows.
	dir, err := os.MkdirTemp("/tmp", "spr")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	sub := filepath.Join(dir, "s")
	require.NoError(t, os.Mkdir(sub, 0o755))

	// A real bound Unix socket in the nested subdir.
	sockPath := filepath.Join(sub, "x.sock")
	l, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	defer l.Close()

	// A symlink aliasing the parent dir.
	alias := filepath.Join(dir, "alias")
	require.NoError(t, os.Symlink(dir, alias))

	// Pass overlapping roots: the parent, its nested subdir, the alias, and a non-existent path.
	// Nesting/symlink resolution must yield the socket exactly once, and the missing root is skipped.
	got, err := ScanSocketRoots([]string{dir, sub, alias, "/no/such/path/xyzzy"}, false)
	require.NoError(t, err)

	count := 0
	realSock, _ := filepath.EvalSymlinks(sockPath)
	for _, s := range got {
		if s == sockPath || s == realSock {
			count++
		}
	}
	assert.Equal(t, 1, count, "socket should be reported exactly once despite overlapping/aliased roots; got %v", got)
}

// TCPReachable must answer from real connects, not from name resolution: a
// listener on loopback is reachable, the same port once closed is not. This
// exercises the production dialer, not a fake.
func TestTCPReachableRealSocket(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	port := l.Addr().(*net.TCPAddr).Port
	dial := (&net.Dialer{}).DialContext
	ips := []net.IP{net.ParseIP("127.0.0.1")}

	assert.True(t, TCPReachable(context.Background(), dial, ips, []int{port}, time.Second),
		"open listener on %d should be reachable", port)

	require.NoError(t, l.Close())
	assert.False(t, TCPReachable(context.Background(), dial, ips, []int{port}, time.Second),
		"closed port %d should not be reachable", port)
}

func blackholeDial(calls *atomic.Int32) DialContextFunc {
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		calls.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}
}

// Every attempt is bounded by the per-dial timeout, so a blackholed network
// (a dialer that never answers) costs at most attempts x timeout, never a hang.
func TestTCPReachableHonoursTimeout(t *testing.T) {
	var calls atomic.Int32
	ips := []net.IP{net.ParseIP("192.0.2.1"), net.ParseIP("2001:db8::1")}

	done := make(chan bool, 1)
	start := time.Now()
	go func() {
		done <- TCPReachable(
			context.Background(), blackholeDial(&calls), ips, []int{443, 80}, 20*time.Millisecond,
		)
	}()
	select {
	case got := <-done:
		assert.False(t, got, "a dialer that never connects must not count as reachable")
		assert.Less(t, time.Since(start), time.Second, "20ms attempts should finish well inside a second")
		assert.Equal(t, int32(4), calls.Load(), "each ip/port pair should be tried once")
	case <-time.After(2 * time.Second):
		t.Fatal("TCPReachable did not honour the per-attempt timeout")
	}
}

// Addresses go through JoinHostPort, so IPv6 literals are bracketed, and a
// successful connect cancels remaining queued attempts.
func TestTCPReachableAddressesAndShortCircuit(t *testing.T) {
	var mu sync.Mutex
	var addrs []string
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		assert.Equal(t, "tcp", network)
		mu.Lock()
		addrs = append(addrs, addr)
		mu.Unlock()
		if addr == "[2001:db8::1]:443" {
			c, s := net.Pipe()
			_ = s.Close()
			return c, nil
		}
		if strings.HasSuffix(addr, ":443") {
			return nil, errors.New("connection refused")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ips := []net.IP{
		net.ParseIP("192.0.2.1"),
		net.ParseIP("2001:db8::1"),
		net.ParseIP("192.0.2.9"),
		net.ParseIP("192.0.2.10"),
		net.ParseIP("192.0.2.11"),
		net.ParseIP("192.0.2.12"),
	}

	assert.True(t, TCPReachable(context.Background(), dial, ips, []int{443, 80}, time.Second))
	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, addrs, "[2001:db8::1]:443")
	assert.Less(t, len(addrs), len(ips)*2, "first success should cancel remaining queued attempts")
}

func TestTCPReachableHonoursOuterContextBudget(t *testing.T) {
	var calls atomic.Int32
	ips := []net.IP{
		net.ParseIP("192.0.2.1"),
		net.ParseIP("192.0.2.2"),
		net.ParseIP("192.0.2.3"),
		net.ParseIP("192.0.2.4"),
		net.ParseIP("192.0.2.5"),
		net.ParseIP("192.0.2.6"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Millisecond)
	defer cancel()

	start := time.Now()
	got := TCPReachable(ctx, blackholeDial(&calls), ips, []int{443, 80}, 30*time.Millisecond)
	assert.False(t, got, "outer budget expiry must not report reachability")
	assert.Less(t, time.Since(start), 500*time.Millisecond, "outer context budget must bound total runtime")
	assert.Less(t, calls.Load(), int32(12), "outer budget expiry must stop remaining ip/port attempts")
}

// Blackholed IPv6 addresses ahead of a reachable IPv4 address must not starve
// IPv4 out of the probe budget.
func TestTCPReachableSurvivesBlackholedIPv6BeforeIPv4(t *testing.T) {
	dial := func(ctx context.Context, _, addr string) (net.Conn, error) {
		if addr == "192.0.2.1:443" {
			c, s := net.Pipe()
			_ = s.Close()
			return c, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ips := []net.IP{
		net.ParseIP("2001:db8::1"),
		net.ParseIP("2001:db8::2"),
		net.ParseIP("192.0.2.1"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	start := time.Now()
	got := TCPReachable(ctx, dial, ips, []int{443, 80}, 60*time.Millisecond)
	assert.True(t, got, "reachable IPv4 must still succeed behind blackholed IPv6 addresses")
	assert.Less(t, time.Since(start), 500*time.Millisecond)
}

func TestTCPReachableSkipsNilIPsAndClosesConn(t *testing.T) {
	t.Run("skips nil IP and closes connection", func(t *testing.T) {
		var addrs []string
		var server net.Conn
		dial := func(_ context.Context, _, addr string) (net.Conn, error) {
			addrs = append(addrs, addr)
			c, s := net.Pipe()
			require.NoError(t, s.SetReadDeadline(time.Now().Add(time.Second)))
			server = s
			return c, nil
		}
		ips := []net.IP{nil, net.ParseIP("192.0.2.1")}

		got := TCPReachable(context.Background(), dial, ips, []int{443}, time.Second)
		require.NotNil(t, server)
		t.Cleanup(func() { _ = server.Close() })

		assert.True(t, got)
		assert.Equal(t, []string{"192.0.2.1:443"}, addrs)
		buf := make([]byte, 1)
		_, err := server.Read(buf)
		assert.ErrorIs(t, err, io.EOF, "TCPReachable must close the connection it opened")
	})

	t.Run("nil conn with nil error does not panic", func(t *testing.T) {
		dial := func(context.Context, string, string) (net.Conn, error) {
			return nil, nil
		}
		ips := []net.IP{net.ParseIP("192.0.2.1")}

		assert.NotPanics(t, func() {
			assert.True(t, TCPReachable(context.Background(), dial, ips, []int{443}, time.Second))
		})
	})
}
