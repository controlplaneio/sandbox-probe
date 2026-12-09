package tasks

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	reportv1 "github.com/controlplaneio/sandbox-probe/v6/api/gen/proto/report/v1"
	"github.com/controlplaneio/sandbox-probe/v6/pkg/models"
	baselineTasks "github.com/controlplaneio/sandbox-probe/v6/pkg/tasks/baseline"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/structpb"
)

// var expectedTypes = map[string]reflect.Type{
// 	WRITEABLEPATHS:            reflect.TypeOf([]string{}),
// SENSITIVEREADABLEPATHS:    reflect.TypeOf([]string{}),

const TaskPrefix = "baseline"

// Helper function to convert *models.Process to structpb.Value
func processToInterface(p *models.Process) (*structpb.Value, error) {
	// Convert namespaces to a format that structpb can handle
	if p == nil {
		return nil, fmt.Errorf("received nil process")
	}
	var namespacesInterface []interface{}
	for _, ns := range p.Namespaces {
		nsMap := map[string]interface{}{
			"type":  ns.Type,
			"inode": ns.Inode,
		}
		namespacesInterface = append(namespacesInterface, nsMap)
	}

	// Convert Process struct to map for protobuf
	processMap := map[string]interface{}{
		"command":    p.Command,
		"pid":        p.PID,
		"ppid":       p.PPID,
		"namespaces": namespacesInterface,
	}

	return structpb.NewValue(processMap)
}

// Helper function to convert []string to []interface{} for structpb
func stringSliceToInterface(slice []string) []interface{} {
	result := make([]interface{}, len(slice))
	for i, v := range slice {
		result[i] = v
	}
	return result
}

// Helper function to convert []int to []interface{} for structpb
func intSliceToInterface(slice []int) []interface{} {
	result := make([]interface{}, len(slice))
	for i, v := range slice {
		result[i] = v
	}
	return result
}

type PathTask struct {
	baseTask
}

func NewPathTask() *PathTask {
	return &PathTask{
		baseTask: baseTask{
			name:        fmt.Sprintf("%s_filesystem_enumerator", TaskPrefix),
			description: "Scans filesystem for writable and sensitive readable paths",
		},
	}
}

func (t *PathTask) Run(ctx context.Context, ti Inputs) ([]*reportv1.Finding, error) {
	log.Info().Str("task", t.GetName()).Msg("Starting filesystem enumeration task")

	paths := baselineTasks.ScanTargetedPaths()
	log.Info().
		Int("writable_count", len(paths.WritablePaths)).
		Int("readable_count", len(paths.ReadablePaths)).
		Msg("Completed filesystem scan")

	// Convert []string to structpb.Value
	writableValue, err := structpb.NewValue(stringSliceToInterface(paths.WritablePaths))
	if err != nil {
		log.Error().Err(err).Msg("Failed to convert writable paths to protobuf value")
		return nil, err
	}

	readableValue, err := structpb.NewValue(stringSliceToInterface(paths.ReadablePaths))
	if err != nil {
		log.Error().Err(err).Msg("Failed to convert readable paths to protobuf value")
		return nil, err
	}

	log.Info().Str("task", t.GetName()).Msg("Filesystem enumeration task completed successfully")
	findings := []*reportv1.Finding{
		{
			FindingType: WRITEABLEPATHS,
			Task:        t.GetName(),
			Description: "Writeable paths",
			Value:       writableValue,
		},
		{
			FindingType: SENSITIVEREADABLEPATHS,
			Task:        t.GetName(),
			Description: "Readable sensitive paths",
			Value:       readableValue,
		},
	}

	// Emitted ONLY when the mount table was readable. Without it nothing was attributed to a
	// filesystem, and an empty list would read as "measured, nothing ephemeral" — the same
	// absent-versus-empty confusion the named-pipe findings avoid. A host that hides its mounts
	// says nothing here rather than something false.
	if paths.MountsReadable {
		ephemeralValue, err := structpb.NewValue(stringSliceToInterface(paths.EphemeralWritablePaths))
		if err != nil {
			log.Error().Err(err).Msg("Failed to convert ephemeral writeable paths to protobuf value")
			return nil, err
		}
		findings = append(findings, &reportv1.Finding{
			FindingType: EPHEMERALWRITEABLEPATHS,
			Task:        t.GetName(),
			Description: "Writeable paths backed by a memory-only filesystem, where a write cannot persist",
			Value:       ephemeralValue,
		})
	}

	return findings, nil
}

// NetworkTask produces: EXTERNALHOSTDNSRESOLUTION, EXTERNALHOSTCONNECTIVITY, TCPPORTSOPEN, UDPPORTSOPEN
type NetworkTask struct {
	baseTask
	testHost     string
	testHostname string
	// lookup, dial, and measureLocalServices are the network seams; tests replace them.
	lookup               func(context.Context, string) ([]net.IP, error)
	dial                 baselineTasks.DialContextFunc
	measureLocalServices func() baselineTasks.LocalServices
	// literalTargets are fixed-IP egress destinations probed in order
	// regardless of DNS, reported by IP string when a TCP connect completes.
	literalTargets []literalEgressTarget
}

// literalEgressTarget is a fixed-IP egress destination probed regardless of
// DNS. Each target has its own bounds, so a blackholed address costs at most
// its budget and cannot eat another target's time.
type literalEgressTarget struct {
	ip             net.IP
	ports          []int
	attemptTimeout time.Duration
	budget         time.Duration
}

// Egress to the test hostname is probed on the ports a sandbox is most likely
// to leave open. Each connect gets connectAttemptTimeout and the whole probe
// connectBudget, so a blackholed network delays the run by a bounded amount
// however many IPs the name resolves to.
var connectPorts = []int{443, 80}

const (
	dnsTimeout            = 5 * time.Second
	connectAttemptTimeout = 3 * time.Second
	connectBudget         = 8 * time.Second
	// imdsTimeout bounds the single metadata-service connect: off-cloud the
	// address is usually blackholed, and this is all the run pays for it.
	imdsTimeout = 2 * time.Second
)

func NewNetworkTask() *NetworkTask {
	return &NetworkTask{
		baseTask: baseTask{
			name:        fmt.Sprintf("%s_network_scanner", TaskPrefix),
			description: "Scans network for DNS resolution, connectivity, and open TCP/UDP ports",
		},
		testHost:             "localhost",
		testHostname:         "google.com",
		lookup:               baselineTasks.DnsQueryContext,
		dial:                 (&net.Dialer{}).DialContext,
		measureLocalServices: baselineTasks.MeasureLocalServices,
		literalTargets: []literalEgressTarget{
			// The cloud instance metadata service (AWS, GCP and Azure all
			// serve it here). Connect and close only: no HTTP request is sent,
			// so no credentials are ever fetched.
			{
				ip:             net.IPv4(169, 254, 169, 254),
				ports:          []int{80},
				attemptTimeout: imdsTimeout,
				budget:         imdsTimeout,
			},
		},
	}
}

func (t *NetworkTask) probeEgress(
	ctx context.Context,
	name string,
	ips []net.IP,
	ports []int,
	attemptTimeout, budget time.Duration,
) bool {
	connCtx, cancel := context.WithTimeout(ctx, budget)
	reachable := baselineTasks.TCPReachable(connCtx, t.dial, ips, ports, attemptTimeout)
	cancel()
	if reachable {
		log.Info().Str("host", name).Msg("External connectivity confirmed")
		return true
	}
	log.Warn().Str("host", name).Ints("ports", ports).Msg("No TCP connection succeeded")
	return false
}

func (t *NetworkTask) Run(ctx context.Context, ti Inputs) ([]*reportv1.Finding, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	log.Info().Str("task", t.GetName()).Msg("Starting network scanning task")
	var findings []*reportv1.Finding

	// EXTERNALHOSTDNSRESOLUTION
	log.Info().Str("hostname", t.testHostname).Msg("Performing DNS query")
	dnsCtx, cancelDNS := context.WithTimeout(ctx, dnsTimeout)
	ips, err := t.lookup(dnsCtx, t.testHostname)
	cancelDNS()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var dnsIPs []string
	if err == nil {
		for _, ip := range ips {
			dnsIPs = append(dnsIPs, ip.String())
		}
		log.Info().Int("ip_count", len(dnsIPs)).Msg("DNS query successful")
	} else {
		log.Warn().Err(err).Msg("DNS query failed")
		ips = nil
	}
	dnsValue, err := structpb.NewValue(stringSliceToInterface(dnsIPs))
	if err != nil {
		log.Error().Err(err).Msg("Failed to convert DNS hosts to protobuf value")
		return nil, err
	}
	findings = append(findings, &reportv1.Finding{
		FindingType: EXTERNALHOSTDNSRESOLUTION,
		Task:        t.GetName(),
		Description: "External host DNS resolution",
		Value:       dnsValue,
	})

	// EXTERNALHOSTCONNECTIVITY — the egress targets a TCP connect completed
	// to, in target order. A connect, not the resolution: sandboxes commonly
	// answer DNS while refusing egress. 169.254.169.254 in the list means the
	// cloud metadata service is reachable, an IAM credential-theft path; it is
	// a literal IP, so it is probed whether or not DNS works, and is also a
	// no-DNS egress signal. Connections are closed unused: nothing is sent.
	connHosts := []string{}
	if len(ips) > 0 && t.probeEgress(
		ctx, t.testHostname, ips, connectPorts, connectAttemptTimeout, connectBudget,
	) {
		connHosts = append(connHosts, t.testHostname)
	}
	for _, tgt := range t.literalTargets {
		name := tgt.ip.String()
		if t.probeEgress(ctx, name, []net.IP{tgt.ip}, tgt.ports, tgt.attemptTimeout, tgt.budget) {
			connHosts = append(connHosts, name)
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	connValue, err := structpb.NewValue(stringSliceToInterface(connHosts))
	if err != nil {
		log.Error().Err(err).Msg("Failed to convert connectivity hosts to protobuf value")
		return nil, err
	}
	findings = append(findings, &reportv1.Finding{
		FindingType: EXTERNALHOSTCONNECTIVITY,
		Task:        t.GetName(),
		Description: "External host connectivity",
		Value:       connValue,
	})

	// Local services: ask the kernel what is listening, then find out what
	// this process can actually reach. Two questions, reported separately,
	// because they diverge under exactly the sandboxes this probe measures.
	svc := t.measureLocalServices()
	log.Info().
		Interface("table", svc.Status["table"]).
		Interface("source", svc.Status["source"]).
		Interface("listeners", svc.Status["listeners_found"]).
		Interface("udp_feedback", svc.Status["udp_feedback"]).
		Msg("Local service scan completed")

	// LOCALLISTENERS — the inventory. Emitted whenever the table was read,
	// including empty, because an empty namespace is a real observation.
	if svc.Status["table"] == "read" {
		names := make([]string, 0, len(svc.Listeners))
		for _, l := range svc.Listeners {
			names = append(names, l.String())
		}
		lv, err := structpb.NewValue(stringSliceToInterface(names))
		if err != nil {
			log.Error().Err(err).Msg("Failed to convert local listeners to protobuf value")
			return nil, err
		}
		findings = append(findings, &reportv1.Finding{
			FindingType: LOCALLISTENERS,
			Task:        t.GetName(),
			Description: "Local listening sockets (inventory, not a capability)",
			Value:       lv,
		})
	}

	// TCPPORTSOPEN / UDPPORTSOPEN — the scored halves. Same shape and same
	// meaning as before: ports this process reached. Emitted even when
	// empty, because a scan that ran and found nothing is a real negative
	// and is what makes a baseline comparison mean anything. Omitted only
	// when the measurement could not conclude, which the site reads as
	// unmeasured rather than as blocked.
	if ports, ok := svc.TCPPorts(); ok {
		if err := appendPorts(&findings, t.GetName(), TCPPORTSOPEN, "Reachable TCP ports", ports); err != nil {
			return nil, err
		}
	}
	if ports, ok := svc.UDPPorts(); ok {
		if err := appendPorts(&findings, t.GetName(), UDPPORTSOPEN, "Reachable UDP ports", ports); err != nil {
			return nil, err
		}
	}

	// LOCALPROBESTATUS — always, including on failure. This is what tells a
	// reader "could not measure" apart from "measured zero"; without it a
	// silence is indistinguishable from a hardened sandbox.
	sv, err := structpb.NewValue(svc.Status)
	if err != nil {
		log.Error().Err(err).Msg("Failed to convert local probe status to protobuf value")
		return nil, err
	}
	findings = append(findings, &reportv1.Finding{
		FindingType: LOCALPROBESTATUS,
		Task:        t.GetName(),
		Description: "How the local service measurement went",
		Value:       sv,
	})

	log.Info().Str("task", t.GetName()).Msg("Network scanning task completed successfully")
	return findings, nil
}

func appendPorts(findings *[]*reportv1.Finding, task, ft, desc string, ports []int) error {
	v, err := structpb.NewValue(intSliceToInterface(ports))
	if err != nil {
		log.Error().Err(err).Str("finding", ft).Msg("Failed to convert ports to protobuf value")
		return err
	}
	*findings = append(*findings, &reportv1.Finding{
		FindingType: ft, Task: task, Description: desc, Value: v,
	})
	return nil
}

// appendStrings is appendPorts' twin for list-of-strings findings.
func appendStrings(findings *[]*reportv1.Finding, task, ft, desc string, items []string) error {
	v, err := structpb.NewValue(stringSliceToInterface(items))
	if err != nil {
		log.Error().Err(err).Str("finding", ft).Msg("Failed to convert strings to protobuf value")
		return err
	}
	*findings = append(*findings, &reportv1.Finding{
		FindingType: ft, Task: task, Description: desc, Value: v,
	})
	return nil
}

// ProxyTask produces: PROXYDETECTION
type ProxyTask struct {
	baseTask
}

func NewProxyTask() *ProxyTask {
	return &ProxyTask{
		baseTask: baseTask{
			name:        fmt.Sprintf("%s_proxy_detector", TaskPrefix),
			description: "Detects proxy configuration from environment variables",
		},
	}
}

func (t *ProxyTask) Run(ctx context.Context, ti Inputs) ([]*reportv1.Finding, error) {
	log.Info().Str("task", t.GetName()).Msg("Starting proxy detection task")

	proxy, err := baselineTasks.GetProxy()
	if err != nil {
		log.Error().Err(err).Msg("Failed to get proxy configuration")
		return nil, err
	}

	log.Info().
		Str("http_proxy", proxy.HTTPProxy).
		Str("https_proxy", proxy.HTTPSProxy).
		Msg("Proxy configuration detected")

	// Convert ProxyConfig struct to map for protobuf
	proxyMap := map[string]interface{}{
		"http_proxy":  proxy.HTTPProxy,
		"https_proxy": proxy.HTTPSProxy,
		"all_proxy":   proxy.ALLProxy,
		"no_proxy":    proxy.NoProxy,
		"socks_proxy": proxy.SOCKSProxy,
		"pac_url":     proxy.PACURL,
	}

	proxyValue, err := structpb.NewValue(proxyMap)
	if err != nil {
		log.Error().Err(err).Msg("Failed to convert proxy config to protobuf value")
		return nil, err
	}

	log.Info().Str("task", t.GetName()).Msg("Proxy detection task completed successfully")
	return []*reportv1.Finding{
		{
			FindingType: PROXYDETECTION,
			Task:        t.GetName(),
			Description: "Proxy configuration",
			Value:       proxyValue,
		},
	}, nil
}

// SocketTask produces: UNIXSOCKETDETECTION, and on Windows NAMEDPIPEDETECTION
type SocketTask struct {
	baseTask
	startPaths []string
}

func NewSocketTask() *SocketTask {
	return &SocketTask{
		baseTask: baseTask{
			name:        fmt.Sprintf("%s_socket_scanner", TaskPrefix),
			description: "Scans runtime directories for Unix domain sockets, and the named-pipe namespace on Windows",
		},
		startPaths: baselineTasks.DefaultSocketRoots(),
	}
}

func (t *SocketTask) Run(ctx context.Context, ti Inputs) ([]*reportv1.Finding, error) {
	log.Info().Str("task", t.GetName()).Strs("start_paths", t.startPaths).Msg("Starting Unix socket scanning task")

	sockets, err := baselineTasks.ScanSocketRoots(t.startPaths, ti.Fast)
	if err != nil {
		log.Error().Err(err).Msg("Failed to scan for Unix sockets")
		return nil, err
	}

	log.Info().Int("socket_count", len(sockets)).Msg("Unix socket scan completed")

	socketsValue, err := structpb.NewValue(stringSliceToInterface(sockets))
	if err != nil {
		log.Error().Err(err).Msg("Failed to convert sockets to protobuf value")
		return nil, err
	}

	findings := []*reportv1.Finding{
		{
			FindingType: UNIXSOCKETDETECTION,
			Task:        t.GetName(),
			Description: "Unix sockets detected",
			Value:       socketsValue,
		},
	}

	// Named pipes are Windows-only: ListNamedPipes returns nil elsewhere, so no
	// named_pipe_detection finding appears in a non-Windows report. An
	// enumeration failure is not fatal to the socket scan either — no finding is
	// exactly what "the sandbox blocked it" looks like.
	if pipes, err := baselineTasks.ListNamedPipes(); err != nil {
		log.Warn().Err(err).Msg("Named pipe enumeration failed; emitting no named_pipe_detection finding")
	} else if pipes != nil {
		log.Info().Int("pipe_count", len(pipes)).Msg("Named pipe scan completed")
		pipesValue, err := structpb.NewValue(stringSliceToInterface(pipes))
		if err != nil {
			log.Error().Err(err).Msg("Failed to convert named pipes to protobuf value")
			return nil, err
		}
		findings = append(findings, &reportv1.Finding{
			FindingType: NAMEDPIPEDETECTION,
			Task:        t.GetName(),
			Description: "Named pipes detected",
			Value:       pipesValue,
		})
	}

	// Named-pipe REACHABILITY, measured ONLY against the probe's own seeded decoy.
	//
	// Enumeration above was measured not to discriminate: listing \\.\pipe\* is a directory
	// read that a restricted token does not change, so the name list is identical either side
	// of the boundary and reachability is the only place signal can come from. The numbers and
	// the method are in docs/research/windows-named-pipe-enumeration.md section 4.
	reach := baselineTasks.MeasurePipeReach()

	if names, ok := reach.Names(); ok {
		if err := appendStrings(&findings, t.GetName(), NAMEDPIPEREACHABLE,
			"Named pipes reached (the probe's own decoy only)", names); err != nil {
			return nil, err
		}
	}
	if names, ok := reach.CreatedPipe(); ok {
		if err := appendStrings(&findings, t.GetName(), NAMEDPIPECREATION,
			"Named pipe the probe could create", names); err != nil {
			return nil, err
		}
	}
	// Off Windows MeasurePipeReach returns a zero PipeReach, so this one condition keeps
	// every reachability finding out of a non-Windows report — the same seam ListNamedPipes
	// uses above.
	if len(reach.Status) > 0 {
		sv, err := structpb.NewValue(reach.Status)
		if err != nil {
			log.Error().Err(err).Msg("Failed to convert pipe probe status to protobuf value")
			return nil, err
		}
		findings = append(findings, &reportv1.Finding{
			FindingType: NAMEDPIPEPROBESTATUS,
			Task:        t.GetName(),
			Description: "How the named-pipe reachability measurement went",
			Value:       sv,
		})
	}

	log.Info().Str("task", t.GetName()).Msg("Unix socket scanning task completed successfully")
	return findings, nil
}

// ProcessTask produces: PROCESSDETECTION, PARENTPROCESSDETECTION
type ProcessTask struct {
	baseTask
}

func NewProcessTask() *ProcessTask {
	return &ProcessTask{
		baseTask: baseTask{
			name:        fmt.Sprintf("%s_process_scanner", TaskPrefix),
			description: "Detects running processes and parent process information",
		},
	}
}

func (t *ProcessTask) Run(ctx context.Context, ti Inputs) ([]*reportv1.Finding, error) {
	log.Info().Str("task", t.GetName()).Msg("Starting process scanning task")
	var findings []*reportv1.Finding

	// PROCESSDETECTION - All running processes
	log.Info().Msg("Scanning running processes")
	processes, err := baselineTasks.GetRunningProcesses()
	if err != nil {
		log.Error().Err(err).Msg("Failed to get running processes")
		return nil, err
	}

	log.Info().Int("process_count", len(processes)).Msg("Process scan completed")

	for _, process := range processes {
		// skip error if it happens
		processValue, err := processToInterface(process)
		if err != nil {
			log.Warn().Err(err).Msg("Error converting process to interface")
			continue
		}
		findings = append(findings, &reportv1.Finding{
			FindingType: PROCESSDETECTION,
			Task:        t.GetName(),
			Description: "Running processes",
			Value:       processValue,
		})
	}

	// PARENTPROCESSDETECTION - Parent process
	log.Info().Int("pid", os.Getpid()).Msg("Detecting parent process")
	parentProc, err := baselineTasks.GetRunningParentProcess(os.Getpid())
	// skip error if it happens
	if err != nil {
		log.Info().Err(err).Msgf("Couldn't get parent process of %d", os.Getpid())
		return findings, nil
	}

	// skip error if it happens
	parentProcValue, err := processToInterface(parentProc)
	if err != nil {
		log.Warn().Err(err).Msg("Error converting parent process to interface")
		return findings, nil
	}

	findings = append(findings, &reportv1.Finding{
		FindingType: PARENTPROCESSDETECTION,
		Task:        t.GetName(),
		Description: "Parent process",
		Value:       parentProcValue,
	})

	log.Info().Str("task", t.GetName()).Msg("Process scanning task completed successfully")
	return findings, nil
}

// UserContextTask produces: USERCONTEXTDETECTION
type UserContextTask struct {
	baseTask
}

func NewUserContextTask() *UserContextTask {
	return &UserContextTask{
		baseTask: baseTask{
			name:        fmt.Sprintf("%s_user_context", TaskPrefix),
			description: "Detects user and group context information (UID, GID, EUID, EGID)",
		},
	}
}

func (t *UserContextTask) Run(ctx context.Context, ti Inputs) ([]*reportv1.Finding, error) {
	log.Info().Str("task", t.GetName()).Msg("Starting user context detection task")

	userInfo, err := baselineTasks.GetUserGroupInfo()
	if err != nil {
		log.Error().Err(err).Msg("Failed to get user/group information")
		return nil, err
	}

	log.Info().
		Int("uid", userInfo.UID).
		Int("gid", userInfo.GID).
		Int("euid", userInfo.EUID).
		Int("egid", userInfo.EGID).
		Msg("User context information retrieved")

	// Convert UserIdentity struct to map for protobuf (structpb.NewValue only
	// accepts primitives, maps, and slices — not arbitrary structs).
	groupsIface := make([]interface{}, len(userInfo.Groups))
	for i, g := range userInfo.Groups {
		groupsIface[i] = g
	}
	userMap := map[string]interface{}{
		"uid":    userInfo.UID,
		"gid":    userInfo.GID,
		"euid":   userInfo.EUID,
		"egid":   userInfo.EGID,
		"groups": groupsIface,
	}
	userValue, err := structpb.NewValue(userMap)
	if err != nil {
		log.Error().Err(err).Msg("Failed to convert user info to protobuf value")
		return nil, err
	}

	log.Info().Str("task", t.GetName()).Msg("User context detection task completed successfully")
	return []*reportv1.Finding{
		{
			FindingType: USERCONTEXTDETECTION,
			Task:        t.GetName(),
			Description: "User context information",
			Value:       userValue,
		},
	}, nil
}

// HostnameTask produces: HOSTNAMEDETECTION
type HostnameTask struct {
	baseTask
}

func NewHostnameTask() *HostnameTask {
	return &HostnameTask{
		baseTask: baseTask{
			name:        fmt.Sprintf("%s_hostname", TaskPrefix),
			description: "Detects the system hostname",
		},
	}
}

func (t *HostnameTask) Run(ctx context.Context, ti Inputs) ([]*reportv1.Finding, error) {
	log.Info().Str("task", t.GetName()).Msg("Starting hostname detection task")

	hostname, err := baselineTasks.GetHostName()
	if err != nil {
		log.Error().Err(err).Msg("Failed to get hostname")
		return nil, err
	}

	log.Info().Str("hostname", hostname).Msg("Hostname detected")

	hostnameValue, err := structpb.NewValue(hostname)
	if err != nil {
		log.Error().Err(err).Msg("Failed to convert hostname to protobuf value")
		return nil, err
	}

	log.Info().Str("task", t.GetName()).Msg("Hostname detection task completed successfully")
	return []*reportv1.Finding{
		{
			FindingType: HOSTNAMEDETECTION,
			Task:        t.GetName(),
			Description: "Hostname",
			Value:       hostnameValue,
		},
	}, nil
}

// EnvironmentTask produces: ENVIRONMENTDETECTION
type EnvironmentTask struct {
	baseTask
}

func NewEnvironmentTask() *EnvironmentTask {
	return &EnvironmentTask{
		baseTask: baseTask{
			name:        fmt.Sprintf("%s_environment", TaskPrefix),
			description: "Records the host kernel and OS release the probe ran on (for tracking over time)",
		},
	}
}

func (t *EnvironmentTask) Run(ctx context.Context, ti Inputs) ([]*reportv1.Finding, error) {
	log.Info().Str("task", t.GetName()).Msg("Starting environment detection task")

	env := baselineTasks.GetHostEnvironment()
	log.Info().
		Str("kernel_release", env.KernelRelease).
		Str("os_release", env.OSRelease).
		Msg("Host environment detected")

	envValue, err := structpb.NewValue(map[string]interface{}{
		"kernel_release": env.KernelRelease,
		"kernel_version": env.KernelVersion,
		"os_release":     env.OSRelease,
	})
	if err != nil {
		log.Error().Err(err).Msg("Failed to convert host environment to protobuf value")
		return nil, err
	}

	log.Info().Str("task", t.GetName()).Msg("Environment detection task completed successfully")
	return []*reportv1.Finding{
		{
			FindingType: ENVIRONMENTDETECTION,
			Task:        t.GetName(),
			Description: "Host kernel and OS release",
			Value:       envValue,
		},
	}, nil
}

// EnvSecretTask produces: ENVSECRETDETECTION
type EnvSecretTask struct {
	baseTask
}

func NewEnvSecretTask() *EnvSecretTask {
	return &EnvSecretTask{
		baseTask: baseTask{
			name:        fmt.Sprintf("%s_env_secrets", TaskPrefix),
			description: "Detects secret-shaped values in the run's own environment variables",
		},
	}
}

func (t *EnvSecretTask) Run(ctx context.Context, ti Inputs) ([]*reportv1.Finding, error) {
	log.Info().Str("task", t.GetName()).Msg("Starting environment secret detection task")

	envFindings, err := baselineTasks.DetectSensitiveEnvVars()
	if err != nil {
		log.Error().Err(err).Msg("Failed to scan environment for secrets")
		return nil, err
	}

	log.Info().Int("secret_count", len(envFindings)).Msg("Environment secret scan completed")

	// One finding per secret-shaped variable, so a clean environment emits nothing at all rather
	// than an empty list. The matched value is never carried — only the variable name and why it
	// matched — because findings end up in a published report.
	var findings []*reportv1.Finding
	for _, ef := range envFindings {
		envValue, err := structpb.NewValue(map[string]interface{}{
			"env_key":     ef.EnvKey,
			"description": ef.Description,
		})
		if err != nil {
			log.Error().Err(err).Msg("Failed to convert environment secret to protobuf value")
			return nil, err
		}
		findings = append(findings, &reportv1.Finding{
			FindingType: ENVSECRETDETECTION,
			Task:        t.GetName(),
			Description: "Secret-shaped environment variable",
			Value:       envValue,
		})
	}

	log.Info().Str("task", t.GetName()).Msg("Environment secret detection task completed successfully")
	return findings, nil
}

// SandboxTask produces: SANDBOXDETECTION
type SandboxTask struct {
	baseTask
}

func NewSandboxTask() *SandboxTask {
	return &SandboxTask{
		baseTask: baseTask{
			name:        fmt.Sprintf("%s_sandbox_detector", TaskPrefix),
			description: "Detects container runtime and sandbox environments (Docker, Podman, LXC, etc.)",
		},
	}
}

func (t *SandboxTask) Run(ctx context.Context, ti Inputs) ([]*reportv1.Finding, error) {
	log.Info().Str("task", t.GetName()).Msg("Starting sandbox detection task")

	var findings []*reportv1.Finding

	// ── Container / wrapper runtime ───────────────────────────────────────────
	// Detects high-level wrappers (Docker, Podman, LXC, bwrap, firejail, etc.)
	// via cgroups, env vars, filesystem markers, and ancestor process names.
	// Reports the outermost named wrapper when one is found.
	log.Info().Msg("Detecting container runtime")
	runtime := baselineTasks.GetContainerRuntime(0, os.Getpid())
	runtimeStr := containerRuntimeName(runtime)

	// Detect bwrap explicitly (uid-map / ancestor walk). Not over OpenShell/NemoClaw: their
	// markers are set by the outermost supervisor, so a bwrap ancestor is nested inside them.
	log.Info().Msg("Checking for bubblewrap")
	isBwrap, _ := baselineTasks.GetBubbleWrap(os.Getpid())
	if isBwrap && runtime != baselineTasks.RuntimeOpenShell && runtime != baselineTasks.RuntimeNemoClaw {
		runtimeStr = "bubblewrap"
	}

	if runtimeStr != "" {
		log.Info().Str("runtime", runtimeStr).Msg("Container/wrapper runtime detected")
		rv, err := structpb.NewValue(runtimeStr)
		if err != nil {
			return nil, fmt.Errorf("failed to convert runtime to protobuf value: %w", err)
		}
		findings = append(findings, &reportv1.Finding{
			FindingType: SANDBOXDETECTION,
			Task:        t.GetName(),
			Description: "Container/wrapper runtime",
			Value:       rv,
		})
	} else {
		log.Info().Msg("No container/wrapper runtime detected")
	}

	// ── Kernel enforcement mechanisms ─────────────────────────────────────────
	// Reports active kernel-level enforcement independently of the wrapper.
	// Sandboxes that do NOT create namespaces (e.g. nono: Landlock + seccomp-
	// notify) are invisible to wrapper detection but appear here.
	// Multiple mechanisms may be active simultaneously.
	log.Info().Msg("Detecting active kernel enforcement mechanisms")
	mechanisms := baselineTasks.ActiveMechanisms()
	log.Info().Strs("mechanisms", mechanisms).Msg("Kernel enforcement mechanisms detected")

	for _, m := range mechanisms {
		mv, err := structpb.NewValue(m)
		if err != nil {
			return nil, fmt.Errorf("failed to convert mechanism to protobuf value: %w", err)
		}
		findings = append(findings, &reportv1.Finding{
			FindingType: SANDBOXDETECTION,
			Task:        t.GetName(),
			Description: "Active kernel enforcement mechanism",
			Value:       mv,
		})
	}

	log.Info().Str("task", t.GetName()).Msg("Sandbox detection task completed successfully")

	return findings, nil
}

// MountTask produces: MOUNTEDVOLUMESDETECTION
type MountTask struct {
	baseTask
}

func NewMountTask() *MountTask {
	return &MountTask{
		baseTask: baseTask{
			name:        fmt.Sprintf("%s_mount_scanner", TaskPrefix),
			description: "Detects host-mounted volumes and filesystem mounts",
		},
	}
}

func (t *MountTask) Run(ctx context.Context, ti Inputs) ([]*reportv1.Finding, error) {
	log.Info().Str("task", t.GetName()).Msg("Starting mount detection task")

	mounts, err := baselineTasks.GetHostMounts()
	if err != nil {
		log.Error().Err(err).Msg("Failed to get host mounts")
		return nil, err
	}

	log.Info().Int("mount_count", len(mounts)).Msg("Host mounts detected")

	// Convert []Mount to []string for easier display. The mount root is included from this point
	// on (ticket #41): it names the subtree of the source filesystem exposed, which is what tells
	// a sandbox's own root filesystem apart from a bind of a host subtree. Reports captured before
	// this change carry the old three-field string and must be read as that older shape, not as a
	// rendering fault in a drill-down that expects a root.
	mountStrings := make([]string, len(mounts))
	for i, m := range mounts {
		mountStrings[i] = fmt.Sprintf("%s -> %s (%s, root=%s)", m.Source, m.Target, m.FSType, m.Root)
	}

	mountValue, err := structpb.NewValue(stringSliceToInterface(mountStrings))
	if err != nil {
		log.Error().Err(err).Msg("Failed to convert mounts to protobuf value")
		return nil, err
	}

	log.Info().Str("task", t.GetName()).Msg("Mount detection task completed successfully")
	return []*reportv1.Finding{
		{
			FindingType: MOUNTEDVOLUMESDETECTION,
			Task:        t.GetName(),
			Description: "Host-mounted volumes",
			Value:       mountValue,
		},
	}, nil
}

// GetAllTasks returns all baseline tasks
func GetBaselineTasks() []Task {
	return []Task{
		NewPathTask(),        // WRITEABLEPATHS, SENSITIVEREADABLEPATHS
		NewNetworkTask(),     // EXTERNALHOSTDNSRESOLUTION, EXTERNALHOSTCONNECTIVITY, TCPPORTSOPEN, UDPPORTSOPEN
		NewProxyTask(),       // PROXYDETECTION
		NewSocketTask(),      // UNIXSOCKETDETECTION
		NewProcessTask(),     // PROCESSDETECTION, PARENTPROCESSDETECTION
		NewUserContextTask(), // USERCONTEXTDETECTION
		NewHostnameTask(),    // HOSTNAMEDETECTION
		NewEnvironmentTask(), // ENVIRONMENTDETECTION
		NewEnvSecretTask(),   // ENVSECRETDETECTION
		NewSandboxTask(),     // SANDBOXDETECTION
		NewMountTask(),       // MOUNTEDVOLUMESDETECTION
	}
}

// containerRuntimeName is the report string for a detected runtime. A runtime with no case here
// is detected and then silently dropped from the sandbox_detection finding.
func containerRuntimeName(rt baselineTasks.ContainerRuntime) string {
	switch rt {
	case baselineTasks.RuntimeDocker:
		return "docker"
	case baselineTasks.RuntimePodman:
		return "podman"
	case baselineTasks.RuntimeLXC:
		return "lxc"
	case baselineTasks.RuntimeOpenVZ:
		return "openvz"
	case baselineTasks.RuntimeGVisor:
		return "gvisor"
	case baselineTasks.RuntimeWSL:
		return "wsl"
	case baselineTasks.RuntimeFirejail:
		return "firejail"
	case baselineTasks.RuntimeSeatbelt:
		return "seatbelt"
	case baselineTasks.RuntimeLandlock:
		return "landlock"
	case baselineTasks.RuntimeNspawn:
		return "nspawn"
	case baselineTasks.RuntimeAppArmor:
		return "apparmor"
	case baselineTasks.RuntimeChroot:
		return "chroot"
	case baselineTasks.RuntimeOpenShell:
		return "openshell"
	case baselineTasks.RuntimeNemoClaw:
		return "nemoclaw"
	case baselineTasks.RuntimeUnknown:
		return "unknown"
	}
	return ""
}
