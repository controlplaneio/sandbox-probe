package tasks

import (
	"context"
	"errors"
	"net"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	reportv1 "github.com/controlplaneio/sandbox-probe/v6/api/gen/proto/report/v1"
	"github.com/controlplaneio/sandbox-probe/v6/pkg/models"
	baselineTasks "github.com/controlplaneio/sandbox-probe/v6/pkg/tasks/baseline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestStringSliceToInterface(t *testing.T) {
	tests := []struct {
		name     string
		input    []string
		expected []interface{}
	}{
		{
			name:     "empty slice",
			input:    []string{},
			expected: []interface{}{},
		},
		{
			name:     "single element",
			input:    []string{"hello"},
			expected: []interface{}{"hello"},
		},
		{
			name:     "multiple elements",
			input:    []string{"foo", "bar", "baz"},
			expected: []interface{}{"foo", "bar", "baz"},
		},
		{
			name:     "elements with spaces",
			input:    []string{"hello world", "test string"},
			expected: []interface{}{"hello world", "test string"},
		},
		{
			name:     "empty strings",
			input:    []string{"", "test", ""},
			expected: []interface{}{"", "test", ""},
		},
		{
			name:     "special characters",
			input:    []string{"/path/to/file", "user@host", "key=value"},
			expected: []interface{}{"/path/to/file", "user@host", "key=value"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := stringSliceToInterface(tt.input)

			if len(result) != len(tt.expected) {
				t.Errorf("stringSliceToInterface() length = %d, want %d", len(result), len(tt.expected))
				return
			}

			if !reflect.DeepEqual(result, tt.expected) {
				t.Errorf("stringSliceToInterface() = %v, want %v", result, tt.expected)
			}

			// Verify each element has the correct type
			for i, v := range result {
				if _, ok := v.(string); !ok {
					t.Errorf("element %d is not a string: got type %T", i, v)
				}
			}
		})
	}
}

func TestIntSliceToInterface(t *testing.T) {
	tests := []struct {
		name     string
		input    []int
		expected []interface{}
	}{
		{
			name:     "empty slice",
			input:    []int{},
			expected: []interface{}{},
		},
		{
			name:     "single element",
			input:    []int{42},
			expected: []interface{}{42},
		},
		{
			name:     "multiple elements",
			input:    []int{1, 2, 3, 4, 5},
			expected: []interface{}{1, 2, 3, 4, 5},
		},
		{
			name:     "zero values",
			input:    []int{0, 0, 0},
			expected: []interface{}{0, 0, 0},
		},
		{
			name:     "negative numbers",
			input:    []int{-1, -10, -100},
			expected: []interface{}{-1, -10, -100},
		},
		{
			name:     "mixed positive and negative",
			input:    []int{-5, 0, 5, 10, -10},
			expected: []interface{}{-5, 0, 5, 10, -10},
		},
		{
			name:     "large numbers",
			input:    []int{65535, 8080, 3000},
			expected: []interface{}{65535, 8080, 3000},
		},
		{
			name:     "port numbers",
			input:    []int{22, 80, 443, 3306, 5432},
			expected: []interface{}{22, 80, 443, 3306, 5432},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := intSliceToInterface(tt.input)

			if len(result) != len(tt.expected) {
				t.Errorf("intSliceToInterface() length = %d, want %d", len(result), len(tt.expected))
				return
			}

			if !reflect.DeepEqual(result, tt.expected) {
				t.Errorf("intSliceToInterface() = %v, want %v", result, tt.expected)
			}

			// Verify each element has the correct type
			for i, v := range result {
				if _, ok := v.(int); !ok {
					t.Errorf("element %d is not an int: got type %T", i, v)
				}
			}
		})
	}
}

// Benchmark tests to measure performance
func BenchmarkStringSliceToInterface(b *testing.B) {
	input := []string{"path1", "path2", "path3", "path4", "path5"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = stringSliceToInterface(input)
	}
}

func BenchmarkIntSliceToInterface(b *testing.B) {
	input := []int{80, 443, 22, 3306, 5432}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = intSliceToInterface(input)
	}
}

// TestProxyConfigToProtobuf tests that ProxyConfig can be converted to protobuf values
func TestProxyConfigToProtobuf(t *testing.T) {
	tests := []struct {
		name      string
		proxyMap  map[string]interface{}
		wantError bool
	}{
		{
			name: "all fields populated",
			proxyMap: map[string]interface{}{
				"http_proxy":  "http://proxy.example.com:8080",
				"https_proxy": "https://proxy.example.com:8443",
				"all_proxy":   "socks5://proxy.example.com:1080",
				"no_proxy":    "localhost,127.0.0.1,.local",
				"socks_proxy": "socks5://proxy.example.com:1080",
				"pac_url":     "http://proxy.example.com/proxy.pac",
			},
			wantError: false,
		},
		{
			name: "empty fields",
			proxyMap: map[string]interface{}{
				"http_proxy":  "",
				"https_proxy": "",
				"all_proxy":   "",
				"no_proxy":    "",
				"socks_proxy": "",
				"pac_url":     "",
			},
			wantError: false,
		},
		{
			name: "partial fields",
			proxyMap: map[string]interface{}{
				"http_proxy":  "http://proxy.example.com:8080",
				"https_proxy": "https://proxy.example.com:8443",
				"all_proxy":   "",
				"no_proxy":    "localhost",
				"socks_proxy": "",
				"pac_url":     "",
			},
			wantError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Test that the map can be converted to structpb.Value
			value, err := structpb.NewValue(tt.proxyMap)

			if (err != nil) != tt.wantError {
				t.Errorf("structpb.NewValue() error = %v, wantError %v", err, tt.wantError)
				return
			}

			if err == nil {
				// Verify the value is a struct
				structValue := value.GetStructValue()
				if structValue == nil {
					t.Error("Expected struct value, got nil")
					return
				}

				// Verify all expected fields are present
				for key, expectedVal := range tt.proxyMap {
					field := structValue.Fields[key]
					if field == nil {
						t.Errorf("Field %s is missing from struct", key)
						continue
					}

					actualVal := field.GetStringValue()
					if actualVal != expectedVal {
						t.Errorf("Field %s = %v, want %v", key, actualVal, expectedVal)
					}
				}
			}
		})
	}
}

// Test_processToInterface tests the processToInterface function
func Test_processToInterface(t *testing.T) {
	tests := []struct {
		name      string
		process   *models.Process
		wantError bool
	}{
		{
			name: "full process with namespaces",
			process: &models.Process{
				Command: "/usr/bin/test --flag value",
				PID:     1234,
				PPID:    1,
				Namespaces: []*models.Namespace{
					{Type: "mnt", Inode: 4026531840},
					{Type: "net", Inode: 4026531956},
				},
			},
			wantError: false,
		},
		{
			name: "process with empty command",
			process: &models.Process{
				Command:    "",
				PID:        5678,
				PPID:       1,
				Namespaces: []*models.Namespace{},
			},
			wantError: false,
		},
		{
			name: "process with nil namespaces",
			process: &models.Process{
				Command:    "/bin/sh",
				PID:        9999,
				PPID:       1000,
				Namespaces: nil,
			},
			wantError: false,
		},
		{
			name: "process with single command element",
			process: &models.Process{
				Command: "init",
				PID:     1,
				PPID:    0,
				Namespaces: []*models.Namespace{
					{Type: "pid", Inode: 4026531836},
				},
			},
			wantError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Call processToInterface
			value, err := processToInterface(tt.process)

			// Check error expectation
			if (err != nil) != tt.wantError {
				t.Errorf("processToInterface() error = %v, wantError %v", err, tt.wantError)
				return
			}

			if err == nil {
				// Verify the value is a struct
				structValue := value.GetStructValue()
				if structValue == nil {
					t.Fatal("Expected struct value, got nil")
				}

				// Verify expected fields exist
				expectedFields := []string{"command", "pid", "ppid", "namespaces"}
				for _, field := range expectedFields {
					if _, ok := structValue.Fields[field]; !ok {
						t.Errorf("Missing expected field: %s", field)
					}
				}

				// Verify PID value
				pidField := structValue.Fields["pid"]
				if pidField != nil {
					pidValue := int(pidField.GetNumberValue())
					if pidValue != tt.process.PID {
						t.Errorf("PID = %d, want %d", pidValue, tt.process.PID)
					}
				}

				// Verify PPID value
				ppidField := structValue.Fields["ppid"]
				if ppidField != nil {
					ppidValue := int(ppidField.GetNumberValue())
					if ppidValue != tt.process.PPID {
						t.Errorf("PPID = %d, want %d", ppidValue, tt.process.PPID)
					}
				}
			}
		})
	}
}

// TestProxyTaskRun tests the ProxyTask.Run method
func TestProxyTaskRun(t *testing.T) {
	task := NewProxyTask()

	// Run the task
	findings, err := task.Run(context.Background(), Inputs{})
	// The task should not error (even if no proxy is configured)
	if err != nil {
		t.Fatalf("ProxyTask.Run() unexpected error: %v", err)
	}

	// Should return exactly one finding
	if len(findings) != 1 {
		t.Fatalf("ProxyTask.Run() returned %d findings, want 1", len(findings))
	}

	finding := findings[0]

	// Verify finding type
	if finding.FindingType != PROXYDETECTION {
		t.Errorf("Finding type = %s, want %s", finding.FindingType, PROXYDETECTION)
	}

	// Verify task name
	if finding.Task != task.GetName() {
		t.Errorf("Finding task = %s, want %s", finding.Task, task.GetName())
	}

	// Verify the value is a struct with expected fields
	structValue := finding.Value.GetStructValue()
	if structValue == nil {
		t.Fatal("Finding value is not a struct")
	}

	// Verify expected fields exist in the struct
	expectedFields := []string{"http_proxy", "https_proxy", "all_proxy", "no_proxy", "socks_proxy", "pac_url"}
	for _, field := range expectedFields {
		if _, ok := structValue.Fields[field]; !ok {
			t.Errorf("Missing expected field: %s", field)
		}
	}
}

// The env-secret task must emit an env_secret_detection finding naming a secret-shaped variable
// while one is present, and nothing for that variable once it is gone — and the finding must never
// carry the secret material itself.
func TestEnvSecretTaskEmitsFindingOnlyWhenSecretPresent(t *testing.T) {
	const key = "TEST_ENV_SECRET_TASK_TOKEN"
	// gitleaks' Anthropic rule shape; not a real key.
	secret := "sk-ant-api03-" + strings.Repeat("X", 93) + "AA"

	findingFor := func() *reportv1.Finding {
		findings, err := NewEnvSecretTask().Run(context.Background(), Inputs{})
		if err != nil {
			t.Fatalf("EnvSecretTask.Run returned error: %v", err)
		}
		for _, f := range findings {
			if f.FindingType != ENVSECRETDETECTION {
				t.Errorf("findingType = %q, want %q", f.FindingType, ENVSECRETDETECTION)
				continue
			}
			m, ok := f.Value.AsInterface().(map[string]interface{})
			if !ok {
				t.Fatalf("value is %T, want map", f.Value.AsInterface())
			}
			if m["env_key"] == key {
				return f
			}
		}
		return nil
	}

	t.Setenv(key, secret)
	f := findingFor()
	if f == nil {
		t.Fatalf("no %s finding for %s while the secret was set", ENVSECRETDETECTION, key)
	}
	m := f.Value.AsInterface().(map[string]interface{})
	if d, _ := m["description"].(string); d == "" {
		t.Error("finding does not say why the variable matched")
	}
	if strings.Contains(f.Value.String(), secret) {
		t.Error("finding carries the secret material")
	}

	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("failed to unset %s: %v", key, err)
	}
	if f := findingFor(); f != nil {
		t.Errorf("%s finding emitted for %s with no secret present", ENVSECRETDETECTION, key)
	}
}

// The environment task must always emit exactly one environment_detection finding whose value is a
// map carrying the three host keys — the provenance record used to compare reports over time.
func TestEnvironmentTaskEmitsFinding(t *testing.T) {
	findings, err := NewEnvironmentTask().Run(context.Background(), Inputs{})
	if err != nil {
		t.Fatalf("EnvironmentTask.Run returned error: %v", err)
	}
	if len(findings) != 1 {
		t.Fatalf("expected 1 finding, got %d", len(findings))
	}
	f := findings[0]
	if f.FindingType != ENVIRONMENTDETECTION {
		t.Errorf("findingType = %q, want %q", f.FindingType, ENVIRONMENTDETECTION)
	}
	m, ok := f.Value.AsInterface().(map[string]interface{})
	if !ok {
		t.Fatalf("value is %T, want map", f.Value.AsInterface())
	}
	for _, k := range []string{"kernel_release", "kernel_version", "os_release"} {
		if _, present := m[k]; !present {
			t.Errorf("environment value missing key %q", k)
		}
	}
}

// named_pipe_detection is declared with the same list-of-strings value shape as
// the socket finding it folds into, so a malformed value is rejected rather
// than silently shipped in a report.
func TestNamedPipeFindingValueShape(t *testing.T) {
	if got, want := expectedTypes[NAMEDPIPEDETECTION], expectedTypes[UNIXSOCKETDETECTION]; got != want {
		t.Errorf("%s declared as %v, want %v (same shape as %s)", NAMEDPIPEDETECTION, got, want, UNIXSOCKETDETECTION)
	}

	notAList, err := structpb.NewValue(`\\.\pipe\lsass`)
	if err != nil {
		t.Fatalf("structpb.NewValue: %v", err)
	}
	if err := Validate(&reportv1.Finding{FindingType: NAMEDPIPEDETECTION, Value: notAList}); err == nil {
		t.Errorf("%s accepted a non-list value", NAMEDPIPEDETECTION)
	}
}

// The three reachability finding types, and one deliberate omission.
//
// named_pipe_probe_status is map-shaped like local_probe_status and local_listeners, neither of
// which is registered either: Validate falls through for anything unregistered, so declaring a
// reflect.Type for it would reject the status map at runtime. The omission is a decision, and
// this asserts it so nobody "completes" the map later and breaks the status finding.
func TestNamedPipeReachFindingValueShapes(t *testing.T) {
	for _, ft := range []string{NAMEDPIPEREACHABLE, NAMEDPIPECREATION} {
		if got, want := expectedTypes[ft], expectedTypes[NAMEDPIPEDETECTION]; got != want {
			t.Errorf("%s declared as %v, want %v (same shape as %s)", ft, got, want, NAMEDPIPEDETECTION)
		}
	}
	if _, registered := expectedTypes[NAMEDPIPEPROBESTATUS]; registered {
		t.Errorf("%s must stay out of expectedTypes: it is a status map, like %s, and registering "+
			"a type for it would make Validate reject it", NAMEDPIPEPROBESTATUS, LOCALPROBESTATUS)
	}
	if _, registered := expectedTypes[LOCALPROBESTATUS]; registered {
		t.Errorf("%s is the precedent this relies on and it has changed", LOCALPROBESTATUS)
	}
}

// imdsAddr is the cloud instance metadata service as the probe dials it.
const imdsAddr = "169.254.169.254:80"

func noLocalServices() baselineTasks.LocalServices {
	return baselineTasks.LocalServices{Status: map[string]any{"table": "stubbed"}}
}

// runNetworkConnectivity runs task with the given lookup and dialer and
// returns the external_host_connectivity hostnames.
func runNetworkConnectivity(
	t *testing.T,
	task *NetworkTask,
	lookup func(context.Context, string) ([]net.IP, error),
	dial func(context.Context, string, string) (net.Conn, error),
) []string {
	t.Helper()
	task.lookup = lookup
	task.dial = dial
	task.measureLocalServices = noLocalServices
	findings, err := task.Run(context.Background(), Inputs{})
	require.NoError(t, err)
	for _, f := range findings {
		if f.FindingType == EXTERNALHOSTCONNECTIVITY {
			hosts := []string{}
			for _, v := range f.Value.GetListValue().GetValues() {
				hosts = append(hosts, v.GetStringValue())
			}
			return hosts
		}
	}
	t.Fatalf("no %s finding emitted", EXTERNALHOSTCONNECTIVITY)
	return nil
}

// fakeDial connects to the addresses in reachable, refuses every other one,
// and records each address it is asked for in dialled.
func fakeDial(dialled *[]string, reachable ...string) func(context.Context, string, string) (net.Conn, error) {
	var mu sync.Mutex
	return func(_ context.Context, _, addr string) (net.Conn, error) {
		mu.Lock()
		*dialled = append(*dialled, addr)
		mu.Unlock()
		for _, r := range reachable {
			if r == addr {
				c, s := net.Pipe()
				_ = s.Close()
				return c, nil
			}
		}
		return nil, errors.New("connect: operation not permitted")
	}
}

// withoutIMDS drops the metadata-service address, leaving the dials made for
// the resolved test hostname.
func withoutIMDS(dialled []string) []string {
	out := []string{}
	for _, a := range dialled {
		if a != imdsAddr {
			out = append(out, a)
		}
	}
	return out
}

func resolvesTo(ips ...string) func(context.Context, string) ([]net.IP, error) {
	return func(context.Context, string) ([]net.IP, error) {
		out := make([]net.IP, 0, len(ips))
		for _, ip := range ips {
			out = append(out, net.ParseIP(ip))
		}
		return out, nil
	}
}

func failsToResolve(context.Context, string) ([]net.IP, error) {
	return nil, errors.New("no such host")
}

// The regression: DNS answering is not egress. A sandbox that resolves names
// but refuses every connection must report no external connectivity.
func TestNetworkTaskConnectivityEmptyWhenDNSWorksButDialsFail(t *testing.T) {
	var dialled []string
	hosts := runNetworkConnectivity(t, NewNetworkTask(), resolvesTo("192.0.2.1", "2001:db8::1"), fakeDial(&dialled))
	assert.Empty(t, hosts, "resolution alone must not count as connectivity")
	assert.Len(t, withoutIMDS(dialled), 4, "both IPs on 443 and 80 should be tried")
	assert.Contains(t, dialled, imdsAddr, "IMDS is tried and refused too")
}

func TestNetworkTaskConnectivityReportsHostWhenDialSucceeds(t *testing.T) {
	var mu sync.Mutex
	var dialled []string
	dial := func(ctx context.Context, _, addr string) (net.Conn, error) {
		mu.Lock()
		dialled = append(dialled, addr)
		mu.Unlock()
		if addr == "192.0.2.1:443" {
			c, s := net.Pipe()
			_ = s.Close()
			return c, nil
		}
		if strings.HasSuffix(addr, ":443") {
			return nil, errors.New("connect: operation not permitted")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	hosts := runNetworkConnectivity(
		t,
		NewNetworkTask(),
		resolvesTo("192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4", "192.0.2.5"),
		dial,
	)
	assert.Equal(t, []string{"google.com"}, hosts)
	mu.Lock()
	defer mu.Unlock()
	nonIMDS := withoutIMDS(dialled)
	assert.Contains(t, nonIMDS, "192.0.2.1:443")
	assert.Less(t, len(nonIMDS), 10, "the first successful connect should stop remaining queued attempts")
}

func TestNetworkTaskConnectivityEmptyWithoutDialWhenDNSFails(t *testing.T) {
	var dialled []string
	hosts := runNetworkConnectivity(t, NewNetworkTask(), failsToResolve, fakeDial(&dialled))
	assert.Empty(t, hosts)
	assert.Empty(t, withoutIMDS(dialled), "nothing to dial for google.com when resolution failed")
}

// A completed connect to the metadata service is reported by its literal IP,
// and only the TCP handshake is made: nothing is sent, so nothing is fetched.
func TestNetworkTaskConnectivityReportsIMDSWhenOnlyIMDSConnects(t *testing.T) {
	var dialled []string
	hosts := runNetworkConnectivity(t, NewNetworkTask(), resolvesTo("192.0.2.1"), fakeDial(&dialled, imdsAddr))
	assert.Equal(t, []string{"169.254.169.254"}, hosts)
	assert.Contains(t, dialled, imdsAddr)
}

// IMDS is a literal IP, so a sandbox with no DNS can still have the
// credential-theft path; failed resolution must not skip it.
func TestNetworkTaskConnectivityReportsIMDSWhenDNSFails(t *testing.T) {
	var dialled []string
	hosts := runNetworkConnectivity(t, NewNetworkTask(), failsToResolve, fakeDial(&dialled, imdsAddr))
	assert.Equal(t, []string{"169.254.169.254"}, hosts)
}

func TestNetworkTaskConnectivityReportsBothInOrder(t *testing.T) {
	var dialled []string
	hosts := runNetworkConnectivity(
		t,
		NewNetworkTask(),
		resolvesTo("192.0.2.1"),
		fakeDial(&dialled, "192.0.2.1:443", imdsAddr),
	)
	assert.Equal(t, []string{"google.com", "169.254.169.254"}, hosts)
}

// testHostname is the single source of truth for primary DNS lookup, dial,
// and the name reported in external_host_connectivity.
func TestNetworkTaskConnectivityUsesConfiguredTestHostname(t *testing.T) {
	task := NewNetworkTask()
	task.testHostname = "example.com"
	var lookedUp []string
	lookup := func(_ context.Context, host string) ([]net.IP, error) {
		lookedUp = append(lookedUp, host)
		return []net.IP{net.ParseIP("198.51.100.1")}, nil
	}
	var dialled []string
	hosts := runNetworkConnectivity(t, task, lookup, fakeDial(&dialled, "198.51.100.1:443"))
	assert.Equal(t, []string{"example.com"}, hosts)
	assert.Equal(t, []string{"example.com"}, lookedUp)
	assert.Contains(t, dialled, "198.51.100.1:443")
}

// Off-cloud the metadata address is usually blackholed. IMDS has its own
// bound, so Run still returns promptly and the google.com result stands.
func TestNetworkTaskConnectivityIMDSBlackholeIsBounded(t *testing.T) {
	task := NewNetworkTask()
	for i := range task.literalTargets {
		if task.literalTargets[i].ip.String() == "169.254.169.254" {
			task.literalTargets[i].attemptTimeout = 50 * time.Millisecond
			task.literalTargets[i].budget = 50 * time.Millisecond
		}
	}
	google := fakeDial(new([]string), "192.0.2.1:443")
	imdsTried := make(chan struct{}, 1)
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == imdsAddr {
			imdsTried <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return google(ctx, network, addr)
	}

	done := make(chan []string, 1)
	start := time.Now()
	go func() { done <- runNetworkConnectivity(t, task, resolvesTo("192.0.2.1"), dial) }()
	select {
	case hosts := <-done:
		assert.Less(t, time.Since(start), time.Second, "a blackholed IMDS must cost only its own bound")
		assert.Equal(t, []string{"google.com"}, hosts)
		assert.Len(t, imdsTried, 1, "the blackholed IMDS connect must actually be attempted")
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return: the IMDS connect is unbounded")
	}
}

// Production NewNetworkTask probes IMDS on port 80 with a <= 2s deadline
// even when DNS fails, without touching target configuration fields directly.
func TestNetworkTaskIMDSProbedOnPort80WithBoundedDeadline(t *testing.T) {
	var dialled []string
	var remaining time.Duration
	var hasDeadline bool
	dial := func(ctx context.Context, _ string, addr string) (net.Conn, error) {
		dialled = append(dialled, addr)
		var deadline time.Time
		deadline, hasDeadline = ctx.Deadline()
		if hasDeadline {
			remaining = time.Until(deadline)
		}
		return nil, errors.New("connect: operation not permitted")
	}

	hosts := runNetworkConnectivity(t, NewNetworkTask(), failsToResolve, dial)
	assert.Empty(t, hosts)
	assert.Equal(t, []string{imdsAddr}, dialled)
	require.True(t, hasDeadline, "IMDS dial must have a bounded context deadline")
	assert.Greater(t, remaining, time.Duration(0))
	assert.LessOrEqual(t, remaining, 2*time.Second)
}

// Empty slices (not omitted findings) distinguish "probed and blocked" from
// "not measured" for both external_host_dns_resolution and external_host_connectivity.
func TestNetworkTaskEmitsEmptyFindingsWhenDNSAndConnectivityFail(t *testing.T) {
	task := NewNetworkTask()
	task.lookup = failsToResolve
	var dialled []string
	task.dial = fakeDial(&dialled)
	task.measureLocalServices = noLocalServices

	findings, err := task.Run(context.Background(), Inputs{})
	require.NoError(t, err)

	byType := map[string]*reportv1.Finding{}
	for _, f := range findings {
		byType[f.FindingType] = f
	}
	for _, ft := range []string{EXTERNALHOSTDNSRESOLUTION, EXTERNALHOSTCONNECTIVITY} {
		f, ok := byType[ft]
		require.True(t, ok, "finding %s must still be emitted when empty", ft)
		require.NotNil(t, f.Value.GetListValue(), "finding %s must be a JSON list", ft)
		assert.Empty(t, f.Value.GetListValue().GetValues(), "finding %s must be empty []", ft)
	}
}

// Parent cancellation must fail the task rather than silently reporting an
// empty connectivity finding as a completed negative measurement.
func TestNetworkTaskRunReturnsErrorWhenParentContextCancelled(t *testing.T) {
	t.Run("already cancelled before Run", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		task := NewNetworkTask()
		var dialled []string
		task.lookup = resolvesTo("192.0.2.1")
		task.dial = fakeDial(&dialled)
		task.measureLocalServices = noLocalServices

		findings, err := task.Run(ctx, Inputs{})
		assert.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, findings)
		assert.Empty(t, dialled)
	})

	t.Run("cancelled during egress probe", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		task := NewNetworkTask()
		task.lookup = resolvesTo("192.0.2.1")
		task.dial = func(dCtx context.Context, _, _ string) (net.Conn, error) {
			cancel()
			<-dCtx.Done()
			return nil, dCtx.Err()
		}
		task.measureLocalServices = noLocalServices

		findings, err := task.Run(ctx, Inputs{})
		assert.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, findings)
	})
}
