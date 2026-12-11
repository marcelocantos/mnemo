// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// mnemo is an MCP server that provides searchable memory across all
// Claude Code session transcripts. It indexes JSONL files from
// ~/.claude/projects/ and maintains a realtime FTS5 index in SQLite.
//
// mnemo runs as a single HTTP MCP daemon:
//
//	mnemo                       # run the HTTP MCP daemon (default localhost:19419)
//	mnemo --addr :8080          # custom listen address
//	mnemo register-mcp          # add mnemo to ~/.claude.json
//	mnemo unregister-mcp        # remove mnemo from ~/.claude.json
//	mnemo install-service       # (Windows) install mnemo as a Service
//	mnemo uninstall-service     # (Windows) remove the Service
//	mnemo diagnose              # health check: tools, paths, db, freshness, integration
//	mnemo print-endpoint        # print this host's mTLS public cert (for federated peer trust)
//	mnemo print-federated-addr  # print the URL peers paste into linked_instances
//	mnemo ping-peer <name>      # call mnemo_stats on a configured peer (smoke-test federation)
//	mnemo edge                  # transparent MCP edge proxy (🎯T97.3)
//	claude mcp add --scope user --transport http mnemo "http://localhost:19419/mcp?user=<name>"
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/marcelocantos/mnemo/internal/api"
	"github.com/marcelocantos/mnemo/internal/boot"
	"github.com/marcelocantos/mnemo/internal/compact"
	"github.com/marcelocantos/mnemo/internal/diag"
	"github.com/marcelocantos/mnemo/internal/edgeproxy"
	"github.com/marcelocantos/mnemo/internal/endpoint"
	"github.com/marcelocantos/mnemo/internal/federation"
	"github.com/marcelocantos/mnemo/internal/mcpconfig"
	"github.com/marcelocantos/mnemo/internal/plugin"
	"github.com/marcelocantos/mnemo/internal/registry"
	"github.com/marcelocantos/mnemo/internal/service"
	"github.com/marcelocantos/mnemo/internal/store"
	"github.com/marcelocantos/mnemo/internal/throttle"
	"github.com/marcelocantos/mnemo/internal/tools"
	"github.com/marcelocantos/mnemo/internal/upgrade"
)

//go:embed agents-guide.md
var agentsGuide string

//go:embed ui/dashboard.html
var dashboardHTML []byte

const (
	version                   = "0.120.0"
	defaultAddr               = "localhost:19419"
	defaultFederatedAddr      = ""
	conventionalFederatedAddr = ":19420"

	// drainIntakeGrace bounds the *courtesy* half of shutdown: letting
	// in-flight HTTP requests finish before the listener is torn down
	// (🎯T122). It is deliberately short because the MCP transport is
	// long-lived by design — a streamable-HTTP session holds an open
	// request that never completes on its own, so http.Server.Shutdown
	// waits for it forever. Anything still connected past this grace is
	// force-closed rather than allowed to hold the process hostage.
	drainIntakeGrace = 2 * time.Second

	// drainStoreBudget is the time reserved for the half of shutdown that
	// actually matters for durability: stopping workers, quiescing the
	// read pool, and truncating the WAL. It is a separate budget from
	// drainIntakeGrace precisely so a stuck client cannot consume it —
	// before 🎯T122 both shared one deadline, HTTP drain ate all of it,
	// and Store.Close (the only caller of the WAL checkpoint) never ran
	// once in practice.
	drainStoreBudget = 15 * time.Second

	// drainDeadline caps the whole sequence as a backstop. Overrunning it
	// hard-exits, which is safe under mnemo's crash-only durability (the
	// next start recovers any un-checkpointed WAL frames) — but it should
	// now be genuinely exceptional rather than the normal path.
	drainDeadline = drainIntakeGrace + drainStoreBudget
)

// intakeStopper is anything that can stop accepting new work
// gracefully, bounded by a context — http.Server and the MCP
// streamable-HTTP server both qualify.
type intakeStopper interface {
	Shutdown(context.Context) error
}

// intakeCloser is anything that can be torn down immediately.
type intakeCloser interface {
	Close() error
}

// drainIntake stops accepting new work, gives in-flight requests until
// grace to finish, then force-closes whatever is still attached
// (🎯T122).
//
// The BOUNDED grace is the load-bearing part. http.Server.Shutdown
// waits for active requests, and mnemo's MCP transport is long-lived by
// design: a streamable-HTTP session holds an open request that never
// completes on its own. So with any client attached — mcpbridge always
// is — Shutdown returns only when its context expires. Previously that
// context was the whole drain deadline, so intake consumed all of it
// and Store.Close (the only caller of the WAL checkpoint) never ran.
//
// The force-close afterwards is hygiene rather than the fix: Shutdown
// has already stopped the listener by then, so this just severs the
// connection still hanging off it instead of leaving it to the process
// exit.
//
// Shutdown returning an error here is therefore the EXPECTED case, not
// an alarm: it means the grace elapsed with a client still connected.
func drainIntake(grace time.Duration, graceful []intakeStopper, force []intakeCloser) {
	slog.Info("drain: stopping intake", "grace", grace)
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	for _, s := range graceful {
		if s == nil {
			continue
		}
		if err := s.Shutdown(ctx); err != nil {
			slog.Debug("drain: intake did not stop gracefully", "err", err)
		}
	}
	for _, c := range force {
		if c == nil {
			continue
		}
		if err := c.Close(); err != nil {
			slog.Debug("drain: intake close", "err", err)
		}
	}
}

// summariserWorkDir returns a dedicated, always-present working
// directory for the compactor/reviewer's claudia Task (default Grok) subprocesses
// (🎯T82). The summariser is stateless — it summarises the prompt text,
// so the cwd's contents are irrelevant — hence a neutral directory under
// the OS temp root. It is deliberately NOT a repo checkout (the old
// hardcoded ~/work/github.com/marcelocantos/mnemo broke on every machine
// without that path) and deliberately has no CLAUDE.md ancestors, so the
// summariser loads no project instructions. Returns "" only if even the
// temp dir can't be created, signalling the caller to disable
// summarisation rather than spawn into a missing cwd.
func summariserWorkDir() string {
	dir := filepath.Join(os.TempDir(), "mnemo-summariser")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		slog.Error("summariser workdir unavailable; compaction and review disabled",
			"dir", dir, "err", err)
		return ""
	}
	return dir
}

func main() {
	// Subcommands are dispatched before flag.Parse so their own flags
	// don't collide with the global ones (--addr, --version). The
	// default (no subcommand) path keeps the v0.21.0 behaviour: parse
	// global flags and serve HTTP.
	if len(os.Args) >= 2 {
		if os.Args[1] == store.OCRWorkerSubcommand {
			// Hidden: the daemon re-execs itself to run Apple Vision in a
			// child, so a framework abort kills only the child (🎯T118).
			// Not in the help output — an implementation detail, not a
			// user-facing command.
			if err := store.RunOCRWorker(os.Stdin, os.Stdout); err != nil {
				fmt.Fprintf(os.Stderr, "ocr-worker: %v\n", err)
				os.Exit(1)
			}
			return
		}
		if c, ok := otherCommands[os.Args[1]]; ok {
			c.run(os.Args[2:])
			return
		}
		// 🎯T187: CLI counterparts to the MCP tools, derived from
		// tools.Definitions() rather than listed here. Checked after the
		// hand-written cases so a name like `thread` keeps its existing
		// local implementation (see reservedToolCommands).
		if name := os.Args[1]; !strings.HasPrefix(name, "-") {
			if t, ok := toolCommands()[name]; ok {
				cmdTool(name, t, os.Args[2:])
				return
			}
		}
	}

	showVersion := flag.Bool("version", false, "print version and exit")
	helpAgent := flag.Bool("help-agent", false, "print agent guide and exit")
	helpConfig := flag.Bool("help-config", false, "print the configuration schema and exit")
	addr := flag.String("addr", defaultAddr, "HTTP listen address")
	federatedAddr := flag.String("federated-addr", defaultFederatedAddr,
		"mTLS federated listen address (default off; e.g. :19420 to enable)")
	homeFlag := flag.String("home", "",
		"daemon home directory (overrides $MNEMO_HOME; defaults to OS user home). "+
			"Routes ~/.mnemo and the default-user data tree to this root. (🎯T73)")
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintf(out, "mnemo %s — searchable memory across agent session transcripts.\n\n", version)
		fmt.Fprint(out, "Usage:\n  mnemo [flags]                 run the HTTP MCP daemon\n"+
			"  mnemo <command> [args]        run a command against the running daemon\n\nFlags:\n")
		flag.PrintDefaults()
		fmt.Fprint(out, "\nTool commands (counterparts of the MCP tools, served by the daemon):\n")
		fmt.Fprint(out, toolCommandSummary())
		fmt.Fprint(out, "\nOther commands:\n"+otherCommandSummary())
		fmt.Fprint(out, "\nRun `mnemo <command> -h` for a command's own flags.\n")
	}
	flag.Parse()
	addrExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "addr" {
			addrExplicit = true
		}
	})

	// --home wins over MNEMO_HOME; both end up exported as MNEMO_HOME so
	// every store.EffectiveHome() call sees the same value regardless of
	// which entry point it came in through.
	if *homeFlag != "" {
		if err := os.Setenv(store.MnemoHomeEnv, *homeFlag); err != nil {
			fmt.Fprintf(os.Stderr, "set %s: %v\n", store.MnemoHomeEnv, err)
			os.Exit(1)
		}
	}

	if *showVersion {
		fmt.Println("mnemo", version)
		return
	}
	if *helpConfig {
		path, err := store.ConfigPath()
		if err != nil {
			path = "~/.mnemo/config.json"
		}
		fmt.Print(store.ConfigSchemaDoc(path))
		return
	}
	if *helpAgent {
		flag.CommandLine.SetOutput(os.Stdout)
		flag.Usage()
		fmt.Fprintln(os.Stdout)
		fmt.Print(agentsGuide)
		return
	}

	// On Windows, if the SCM launched this process (no interactive
	// session), hand off to the service control dispatcher, which
	// calls runServe with a cancellable context driven by SCM events.
	if handled, err := runAsServiceIfUnderSCM(*addr, addrExplicit, *federatedAddr); handled {
		if err != nil {
			fmt.Fprintf(os.Stderr, "service run failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Install a signal-driven cancellable context so a foreground
	// SIGTERM/SIGINT (Ctrl+C, `brew services restart`, `supervisorctl stop`) drives
	// the graceful drain in runServe instead of hard-killing the daemon
	// mid-request (🎯T97.1). The Windows-Service path handled its own
	// SCM-driven cancellation above and never reaches here.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := runServe(ctx, *addr, !addrExplicit, *federatedAddr); err != nil {
		// Say why. This error was previously discarded, so the most
		// common startup failure — another instance already holding
		// the port — exited 1 with an empty log and looked like an
		// unrelated fault (🎯T160).
		fmt.Fprintf(os.Stderr, "mnemo: %v\n", err)
		os.Exit(1)
	}
}

// cmdPingPeer dials a configured federation peer and runs mnemo_stats
// against it, printing the peer's response (or a typed error) for
// manual verification (🎯T15.4). Reads ~/.mnemo/config.json for the
// LinkedInstances list and ~/.mnemo/endpoint/* for the local mTLS
// material; the peer name argument selects which entry to call.
func cmdPingPeer(args []string) {
	fs := flag.NewFlagSet("ping-peer", flag.ExitOnError)
	tool := fs.String("tool", "mnemo_stats", "tool name to invoke on the peer")
	_ = fs.Parse(args)

	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: mnemo ping-peer [--tool=NAME] <peer-name>")
		os.Exit(2)
	}
	peerName := fs.Arg(0)

	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ping-peer: %v\n", err)
		os.Exit(1)
	}
	if len(cfg.LinkedInstances) == 0 {
		fmt.Fprintln(os.Stderr, "ping-peer: no linked_instances configured in ~/.mnemo/config.json")
		os.Exit(1)
	}
	mnemoDir, err := endpoint.DefaultDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ping-peer: %v\n", err)
		os.Exit(1)
	}
	ep, err := endpoint.Load(mnemoDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ping-peer: load endpoint: %v\n", err)
		os.Exit(1)
	}
	client, err := federation.NewClient(ep, cfg.LinkedInstances)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ping-peer: %v\n", err)
		os.Exit(1)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := client.CallTool(ctx, peerName, *tool, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ping-peer: %v\n", err)
		os.Exit(1)
	}
	if res.IsError {
		fmt.Fprintf(os.Stderr, "ping-peer: peer returned error\n")
	}
	for _, c := range res.Content {
		if t, ok := c.(mcp.TextContent); ok {
			fmt.Println(t.Text)
		}
	}
}

// cmdPrintFederatedAddr emits the URL peers should put in their
// linked_instances entry to reach this host's federated MCP endpoint
// (🎯T15.3). Defaults to https://<hostname>:19420/mcp; --addr lets
// the user override the host:port portion (handy when the daemon
// listens on a non-default port or the public name differs).
func cmdPrintFederatedAddr(args []string) {
	fs := flag.NewFlagSet("print-federated-addr", flag.ExitOnError)
	addrFlag := fs.String("addr", conventionalFederatedAddr,
		"federated listen address — port portion is used as-is, host portion defaults to os.Hostname()")
	_ = fs.Parse(args)

	host, _, err := net.SplitHostPort(*addrFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "print-federated-addr: parse %q: %v\n", *addrFlag, err)
		os.Exit(1)
	}
	if host == "" {
		host, err = os.Hostname()
		if err != nil || host == "" {
			fmt.Fprintf(os.Stderr, "print-federated-addr: cannot determine hostname; pass --addr=host:port\n")
			os.Exit(1)
		}
	}
	_, port, _ := net.SplitHostPort(*addrFlag)
	fmt.Printf("https://%s:%s/mcp\n", host, port)
}

func cmdRegisterMCP(args []string) {
	fs := flag.NewFlagSet("register-mcp", flag.ExitOnError)
	urlFlag := fs.String("url", "", "MCP endpoint URL to register (default: localhost:19419/mcp?user=<current>)")
	userFlag := fs.String("user", "", "username to embed as ?user= in the default URL (default: current OS user)")
	configPath := fs.String("config", "", "Claude Code config path (default ~/.claude.json)")
	_ = fs.Parse(args)

	url := *urlFlag
	if url == "" {
		username := *userFlag
		if username == "" {
			u, err := store.CurrentUsername()
			if err != nil {
				fmt.Fprintf(os.Stderr, "register-mcp: %v\n", err)
				os.Exit(1)
			}
			username = u
		}
		url = mcpconfig.URLForUser(username)
	}

	path := *configPath
	if path == "" {
		p, err := mcpconfig.ConfigPath()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		path = p
	}
	changed, err := mcpconfig.Register(path, url)
	if err != nil {
		fmt.Fprintf(os.Stderr, "register-mcp: %v\n", err)
		os.Exit(1)
	}
	if changed {
		fmt.Printf("mnemo MCP registered in %s (url=%s)\n", path, url)
	} else {
		fmt.Printf("mnemo MCP already registered in %s\n", path)
	}
}

func cmdUnregisterMCP(args []string) {
	fs := flag.NewFlagSet("unregister-mcp", flag.ExitOnError)
	configPath := fs.String("config", "", "Claude Code config path (default ~/.claude.json)")
	_ = fs.Parse(args)
	path := *configPath
	if path == "" {
		p, err := mcpconfig.ConfigPath()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		path = p
	}
	changed, err := mcpconfig.Unregister(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "unregister-mcp: %v\n", err)
		os.Exit(1)
	}
	if changed {
		fmt.Printf("mnemo MCP removed from %s\n", path)
	} else {
		fmt.Printf("mnemo MCP was not registered in %s\n", path)
	}
}

// cmdPrintEndpoint emits the daemon's public mTLS certificate to
// stdout for paste-distribution to peer mnemo instances. If no cert
// exists yet, one is generated on the spot — matching the "first
// start" semantics of `mnemo serve`.
func cmdPrintEndpoint(args []string) {
	fs := flag.NewFlagSet("print-endpoint", flag.ExitOnError)
	dirFlag := fs.String("dir", "", "mnemo state directory (default ~/.mnemo)")
	_ = fs.Parse(args)

	dir := *dirFlag
	if dir == "" {
		d, err := endpoint.DefaultDir()
		if err != nil {
			fmt.Fprintf(os.Stderr, "print-endpoint: %v\n", err)
			os.Exit(1)
		}
		dir = d
	}
	ep, err := endpoint.Load(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "print-endpoint: %v\n", err)
		os.Exit(1)
	}
	if _, err := os.Stdout.Write(ep.CertPEM); err != nil {
		fmt.Fprintf(os.Stderr, "print-endpoint: %v\n", err)
		os.Exit(1)
	}
}

func cmdInstallService(args []string) {
	if err := installService(args); err != nil {
		fmt.Fprintf(os.Stderr, "install-service: %v\n", err)
		os.Exit(1)
	}
}

func cmdUninstallService(args []string) {
	if err := uninstallService(args); err != nil {
		fmt.Fprintf(os.Stderr, "uninstall-service: %v\n", err)
		os.Exit(1)
	}
}

// stringList is a repeatable flag.Value for multi --backend flags.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// cmdEdge runs the transparent MCP edge proxy (🎯T97.3). The edge owns
// the public listener and all client connections; backends serve on
// loopback HTTP or a Unix domain socket. Session affinity is by
// Mcp-Session-Id — standard MCP-over-HTTP, no custom protocol.
//
// When --route-file is set (or defaults to ~/.mnemo/edge-route.json and
// that file exists), the edge reloads primary index from the file so
// auto-apply can flip backends without restarting the edge (🎯T97.5).
func cmdEdge(args []string) {
	fs := flag.NewFlagSet("edge", flag.ExitOnError)
	listen := fs.String("listen", defaultAddr,
		"listen address (default loopback; use :19419 only for deliberate network exposure)")
	primary := fs.Int("primary", 0,
		"index of the backend that receives new initialize requests")
	routeFile := fs.String("route-file", "",
		"optional edge-route.json path (default: ~/.mnemo/edge-route.json when present)")
	var backends stringList
	fs.Var(&backends, "backend",
		"backend base URL (repeatable). http://host:port or unix:///path")
	_ = fs.Parse(args)
	listenExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "listen" {
			listenExplicit = true
		}
	})

	// Prefer explicit --backend flags; else load route file.
	routePath := *routeFile
	if routePath == "" {
		if home, err := store.EffectiveHome(); err == nil && upgrade.RouteConfigured(home) {
			routePath = upgrade.RoutePath(home)
		}
	}
	if len(backends) == 0 && routePath != "" {
		data, err := os.ReadFile(routePath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "edge: read route file: %v\n", err)
			os.Exit(1)
		}
		var rf upgrade.RouteFile
		if err := json.Unmarshal(data, &rf); err != nil {
			fmt.Fprintf(os.Stderr, "edge: parse route file: %v\n", err)
			os.Exit(1)
		}
		backends = rf.Backends
		*primary = rf.Primary
	}
	if len(backends) == 0 {
		fmt.Fprintln(os.Stderr, "usage: mnemo edge --backend URL [--backend URL ...] [--listen :19419] [--primary 0]")
		fmt.Fprintln(os.Stderr, "   or: mnemo edge --route-file ~/.mnemo/edge-route.json")
		fmt.Fprintln(os.Stderr, "edge: at least one --backend is required")
		os.Exit(2)
	}

	router, err := edgeproxy.NewRouter(backends, *primary)
	if err != nil {
		fmt.Fprintf(os.Stderr, "edge: %v\n", err)
		os.Exit(1)
	}
	proxy := edgeproxy.NewProxy(router)

	edgeListeners, err := openLocalListeners(*listen, !listenExplicit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "edge: listen: %v\n", err)
		os.Exit(1)
	}
	defer edgeListeners.close()
	for _, warn := range edgeListeners.warnings {
		slog.Warn("edge default loopback listener unavailable", "err", warn)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Poll route file for backend growth + primary flips + repin.
	if routePath != "" {
		go watchEdgeRoute(ctx, routePath, router, proxy)
	}

	edgeServers, errCh := edgeListeners.serveConfigured(proxy, func(srv *http.Server) {
		srv.ReadHeaderTimeout = 10 * time.Second
		// No Read/WriteTimeout — GET/SSE streams are long-lived.
	})
	slog.Info("edge listening",
		"listen", edgeListeners.displayAddr,
		"backends", len(backends),
		"primary", *primary,
		"route_file", routePath,
		"version", version,
	)

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, srv := range edgeServers {
			if err := srv.Shutdown(shutdownCtx); err != nil {
				fmt.Fprintf(os.Stderr, "edge: shutdown: %v\n", err)
				os.Exit(1)
			}
		}
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "edge: %v\n", err)
			os.Exit(1)
		}
	}
}

// watchEdgeRoute applies edge-route.json (grow backends + primary flip)
// and writes pin_counts so a draining backend can AffinityDrain until
// its pin count is zero (🎯T97.5). repin_all is crash-failover only.
func watchEdgeRoute(ctx context.Context, path string, router *edgeproxy.Router, proxy *edgeproxy.Proxy) {
	_ = proxy // clients grow lazily via Proxy.clientAt → syncClients
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var lastControl string // backends+primary+repin (not pin_counts)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			var rf upgrade.RouteFile
			if err := json.Unmarshal(data, &rf); err != nil {
				continue
			}
			controlKey := fmt.Sprintf("%v|%d|%v", rf.Backends, rf.Primary, rf.RepinAll)
			if controlKey != lastControl {
				prim, err := router.ApplyRoute(rf.Backends, rf.Primary)
				if err != nil {
					slog.Warn("edge: apply route file", "err", err)
					continue
				}
				if rf.RepinAll {
					// Crash-failover only — not happy-path upgrade drain.
					n := upgrade.FailoverRepin(router.RepinAllToPrimary)
					slog.Info("edge: failover repin to primary", "moved", n, "primary", prim)
					rf.RepinAll = false
				}
				slog.Info("edge: route applied", "backends", router.BackendCount(), "primary", prim)
				lastControl = controlKey
			}
			// Always refresh pin_counts for AffinityDrain observers.
			// Atomic write so concurrent ReadRoute never sees partial JSON.
			rf.PinCounts = router.PinCounts()
			rf.Backends = router.BackendURLs()
			rf.Primary = router.PrimaryIndex()
			if err := upgrade.WriteRouteFile(path, rf); err != nil {
				slog.Warn("edge: write pin_counts", "err", err)
			}
		}
	}
}

// localHTTPBaseURL picks a dialable loopback host for wildcard listen addresses.
func localHTTPBaseURL(addr string) string {
	addr = strings.TrimRight(addr, "/")
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		u, err := url.Parse(addr)
		if err != nil {
			return addr
		}
		u.Host = localHostPort(u.Host)
		return u.String()
	}
	return "http://" + localHostPort(addr)
}

func localHostPort(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		if strings.HasPrefix(addr, ":") {
			return "127.0.0.1" + addr
		}
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

type localListener struct {
	network string
	addr    string
	ln      net.Listener
}

type localListenerSet struct {
	listeners   []localListener
	baseURL     string
	displayAddr string
	warnings    []error
}

func openLocalListeners(addr string, implicitDefault bool) (*localListenerSet, error) {
	if implicitDefault {
		return openDefaultLoopbackListeners(listenPort(addr))
	}
	if isLocalhostAddr(addr) {
		return nil, fmt.Errorf("ambiguous listen address %q; use 127.0.0.1 or [::1]", addr)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, explainListenError(addr, err)
	}
	display := ln.Addr().String()
	return &localListenerSet{
		listeners: []localListener{{
			network: "tcp",
			addr:    display,
			ln:      ln,
		}},
		baseURL:     localHTTPBaseURL(display),
		displayAddr: display,
	}, nil
}

func openDefaultLoopbackListeners(port string) (*localListenerSet, error) {
	if port == "" {
		return nil, fmt.Errorf("default listen address %q has no port", defaultAddr)
	}
	targets := []struct {
		network string
		host    string
	}{
		{network: "tcp4", host: "127.0.0.1"},
		{network: "tcp6", host: "::1"},
	}
	set := &localListenerSet{}
	var errs []error
	for _, target := range targets {
		addr := net.JoinHostPort(target.host, port)
		ln, err := net.Listen(target.network, addr)
		if err != nil {
			wrapped := fmt.Errorf("%s %s: %w", target.network, addr, err)
			if !missingAddressFamily(err) {
				set.close()
				explained := explainListenError(addr, err)
				wrapped = fmt.Errorf("%s %s: %w", target.network, addr, explained)
				return nil, fmt.Errorf("listen on default loopback port %s: %w", port, wrapped)
			}
			set.warnings = append(set.warnings, wrapped)
			errs = append(errs, wrapped)
			continue
		}
		listenAddr := ln.Addr().String()
		set.listeners = append(set.listeners, localListener{
			network: target.network,
			addr:    listenAddr,
			ln:      ln,
		})
		if set.baseURL == "" {
			set.baseURL = localHTTPBaseURL(listenAddr)
		}
	}
	if len(set.listeners) == 0 {
		return nil, fmt.Errorf("listen on default loopback port %s: %w", port, errors.Join(errs...))
	}
	addrs := make([]string, 0, len(set.listeners))
	for _, l := range set.listeners {
		addrs = append(addrs, l.addr)
	}
	set.displayAddr = strings.Join(addrs, ", ")
	return set, nil
}

func (s *localListenerSet) serve(handler http.Handler) ([]*http.Server, <-chan error) {
	return s.serveConfigured(handler, nil)
}

func (s *localListenerSet) serveConfigured(handler http.Handler, configure func(*http.Server)) ([]*http.Server, <-chan error) {
	errCh := make(chan error, len(s.listeners))
	servers := make([]*http.Server, 0, len(s.listeners))
	for _, l := range s.listeners {
		srv := &http.Server{Addr: l.addr, Handler: handler}
		if configure != nil {
			configure(srv)
		}
		servers = append(servers, srv)
		go func(l localListener, srv *http.Server) {
			if err := srv.Serve(l.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("%s %s: %w", l.network, l.addr, err)
			}
		}(l, srv)
	}
	return servers, errCh
}

func (s *localListenerSet) close() {
	for _, l := range s.listeners {
		_ = l.ln.Close()
	}
}

func isLocalhostAddr(addr string) bool {
	host := addr
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		if u, err := url.Parse(addr); err == nil {
			host = u.Hostname()
		}
	} else if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	return strings.EqualFold(strings.Trim(host, "[]"), "localhost")
}

// registerFanoutTools installs the federation fan-out wrapper for
// every tool in federation.FanoutToolNames. The wrapper runs the
// local handler and the per-peer Fanout in parallel, merges the
// outputs into a federation.FanoutEnvelope, and returns it as MCP
// TextContent. Local errors short-circuit (peers can't compensate
// for a broken local store); peer errors classify into warnings on
// the envelope so a slow or offline peer never blocks the response.
func registerFanoutTools(s *server.MCPServer, h *tools.Handler, fed *federation.Client) {
	for _, tool := range tools.Definitions() {
		if _, ok := federation.FanoutToolNames[tool.Name]; !ok {
			continue
		}
		name := tool.Name
		local := h.LocalHandler(name)
		s.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			type localOut struct {
				res *mcp.CallToolResult
				err error
			}
			localCh := make(chan localOut, 1)
			go func() {
				res, err := local(ctx, req)
				localCh <- localOut{res: res, err: err}
			}()
			peerResults, peerWarnings := fed.Fanout(ctx, name, req.GetArguments())
			lo := <-localCh
			if lo.err != nil {
				return lo.res, lo.err
			}
			if lo.res != nil && lo.res.IsError {
				return lo.res, nil
			}

			localText := ""
			if lo.res != nil {
				for _, c := range lo.res.Content {
					if t, ok := c.(mcp.TextContent); ok {
						localText += t.Text
					}
				}
			}
			merged, err := federation.MergePeerResults(localText, peerResults, peerWarnings)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("%s: merge peer results: %v", name, err)), nil
			}
			return mcp.NewToolResultText(merged), nil
		})
	}
}

// runServe opens the store, starts ingest and background workers, and
// serves the MCP protocol over HTTP until ctx is cancelled or the
// server fails. Used by both the foreground launcher and the Windows
// Service handler.
//
// If federatedAddr is non-empty, a second mTLS listener is started in
// parallel that exposes the read-only tool subset to peer mnemo
// instances (🎯T15.3). An empty federatedAddr disables federation
// entirely; the daemon makes no outbound peer calls and accepts no
// inbound mTLS connections.
func runServe(ctx context.Context, addr string, implicitDefault bool, federatedAddr string) error {
	// Losing singleton ownership must stop every worker, including store
	// pools which only stop on Close. Use the ordinary bounded drain.
	ctx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))
	setupCrashOutput()

	localListeners, err := openLocalListeners(addr, implicitDefault)
	if err != nil {
		return err
	}
	defer localListeners.close()
	for _, warn := range localListeners.warnings {
		slog.Warn("default loopback listener unavailable", "err", warn)
	}
	localBaseURL := localListeners.baseURL

	// Load ~/.mnemo/config.json once; it applies uniformly to every
	// per-user Store spun up by the Registry. Per-user home paths are
	// resolved lazily inside the Registry when the first request for
	// each user arrives.
	cfg, cfgErr := store.LoadConfig()
	if cfgErr != nil {
		slog.Warn("config load failed, using defaults", "err", cfgErr)
	}
	slog.Info("workspace roots configured", "roots", cfg.ResolvedWorkspaceRoots())
	if len(cfg.ClaudeHomes) > 0 {
		slog.Info("claude homes configured", "homes", cfg.ClaudeHomes)
	}
	if len(cfg.ExtraProjectDirs) > 0 {
		slog.Info("extra project dirs configured", "dirs", cfg.ExtraProjectDirs)
	}

	// The compactor and CLAUDE.md reviewer spawn claudia Tasks (default Grok) to
	// summarise transcript text; that subprocess only needs a valid
	// directory to chdir into — its contents are irrelevant to the
	// stateless summarisation. Use a dedicated dir under the OS temp
	// root: it always exists (created here), has no CLAUDE.md ancestors
	// so the summariser loads no project context, and never depends on a
	// developer checkout being present (🎯T82). Empty only when even the
	// temp dir can't be created — the registry then disables
	// summarisation rather than spawning into a missing cwd.
	summariserDir := summariserWorkDir()

	reg := registry.NewRegistry(ctx, cfg, summariserDir)
	defer reg.Close()

	// Keep the model rate card current (🎯T135). Opt-in: with the pricing
	// section absent from config.json this loop wakes, reads the config,
	// makes no request, and goes back to sleep.
	store.StartRateCardRefresher(ctx, func(msg string, args ...any) {
		slog.Info("pricing: "+msg, args...)
	})

	// 🎯T102.2: plugin registry reconciles against config on startup and
	// on every mnemo_config hot-reload. Home is the process effective
	// home for ~/.mnemo/plugins/<name> path convention.
	// eventHub is created early so plugin.reload can publish during
	// startup reconcile and hot-reload (🎯T102.9).
	eventHub := api.NewEventHub()
	if pluginHome, err := store.EffectiveHome(); err == nil {
		pm := plugin.NewManager(pluginHome, nil, slog.Default())
		pm.SetEventPublisher(func(typ string, data any) {
			eventHub.Publish(api.Event{Type: typ, Data: data})
		})
		reg.SetPluginManager(pm)
	} else {
		slog.Warn("plugin manager disabled (no home)", "err", err)
	}
	if n := len(cfg.Plugins); n > 0 {
		slog.Info("plugins configured", "count", n)
	}
	// 🎯T102.8: declarative signal sources → diag Fast checks.
	if home, err := store.EffectiveHome(); err == nil {
		reg.SetSignalEvaluator(plugin.NewSignalEvaluator(home, cfg.SignalSources))
	}
	if n := len(cfg.SignalSources); n > 0 {
		slog.Info("signal sources configured", "count", n)
	}

	// 🎯T97: upgrade detector, background lease, notices, auto-apply.
	// Lease is acquired before eager ForUser so startWorkers can gate
	// singleton background work on holder status.
	upgradeNotices := upgrade.NewNoticeTracker()
	activeSessions := upgrade.NewSessionSet()
	// listChanged is registered after mcpSrv is built (orchestrator is
	// wired earlier). Best-effort tools/list_changed on version change.
	var listChangedHolder upgrade.ListChangedHolder
	upgradeFX := &upgrade.SideEffects{
		Notices: upgradeNotices,
		ListChanged: func(from, to string) {
			listChangedHolder.Send(from, to)
		},
	}
	var lastMCPActivity atomicTime
	lastMCPActivity.Set(time.Now())

	homeForLease, homeErr := store.EffectiveHome()
	var pendingUpgradeFrom, pendingUpgradeTo string
	if homeErr == nil {
		// Load once: allowlisted sessions only; file is deleted (🎯T97.6).
		if p, ok, err := upgrade.LoadAndConsumePending(homeForLease, upgradeNotices); err != nil {
			slog.Warn("upgrade pending notice load failed", "err", err)
		} else if ok {
			pendingUpgradeFrom, pendingUpgradeTo = p.From, p.To
		}
	}

	var bgLease *upgrade.Lease
	if homeErr == nil {
		var lerr error
		bgLease, lerr = upgrade.NewLease(&upgrade.LeaseArgs{
			Path:     upgrade.DefaultLeasePath(homeForLease),
			HolderID: upgrade.DefaultHolderID(),
			OnLost: func() {
				slog.Error("background lease lost; draining daemon to stop singleton workers")
				cancelServe()
			},
		})
		if lerr != nil {
			slog.Warn("background lease unavailable", "err", lerr)
		} else {
			reg.SetLease(bgLease)
			defer func() {
				reg.Close()
				reg.ReleaseLease()
			}()
			if ok, aerr := bgLease.TryAcquire(); aerr != nil {
				slog.Warn("background lease acquire failed", "err", aerr)
			} else if ok {
				slog.Info("background lease acquired", "holder", upgrade.DefaultHolderID())
				go bgLease.RunHeartbeatLoop(ctx.Done(), 0)
			} else {
				slog.Info("background lease held by another process; serve-only mode")
			}
			// Retry acquire periodically so a handoff after peer drain works.
			go func() {
				t := time.NewTicker(time.Second)
				defer t.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-t.C:
						if ctx.Err() != nil {
							return
						}
						if bgLease.Held() {
							continue
						}
						ok, err := bgLease.TryAcquire()
						if err != nil || !ok {
							continue
						}
						slog.Info("background lease acquired (handoff)")
						go bgLease.RunHeartbeatLoop(ctx.Done(), 0)
						reg.EnsureBackgroundWorkers()
					}
				}
			}()
		}
	}

	upgradeDetector := upgrade.NewDetector(&upgrade.DetectorArgs{
		CurrentVersion: version,
		Fetch:          upgrade.GHReleaseFetcher(""),
		Disabled:       cfg.DisableUpgradeCheck,
		MinInterval:    6 * time.Hour,
	})
	reg.SetUpgradeDetector(upgradeDetector)
	go runUpgradeDetectorLoop(ctx, upgradeDetector)

	// Auto-apply (🎯T97.5). Homebrew-only. Sequence:
	//   apply → OnUpgrade (pending + in-process marks) →
	//   spawn (sibling loads pending) → flip primary (pins stay) →
	//   AffinityDrain (wait pin_counts[self]==0, then SIGTERM).
	// Never repin_all on this path — that invalidates mcp-go sessions.
	orchQuiescence, _ := cfg.AutoUpgrade.EffectiveQuiescence()
	var spawnedBackendURL string
	selfBackendURL := localBaseURL
	homebrewInstall := isHomebrewInstall()
	autoOrch := upgrade.NewOrchestrator(&upgrade.OrchestratorArgs{
		Enabled:    cfg.AutoUpgrade.Enabled,
		Env:        upgrade.ApplyEnv{Homebrew: homebrewInstall, GOOS: ""},
		Quiescence: orchQuiescence,
		Detector:   upgradeDetector,
		LastActivity: func() time.Time {
			return lastMCPActivity.Get()
		},
		Apply: func(ctx context.Context) error {
			return runBrewUpgrade(ctx)
		},
		SpawnBackend: func(ctx context.Context) error {
			if homeForLease == "" || !upgrade.RouteConfigured(homeForLease) {
				slog.Info("auto-upgrade: single-daemon mode (no edge-route); new binary ready")
				return nil
			}
			url, err := spawnLoopbackBackend(ctx)
			if err != nil {
				return err
			}
			spawnedBackendURL = url
			slog.Info("auto-upgrade: spawned backend", "url", url)
			return nil
		},
		FlipPrimary: func(ctx context.Context) error {
			if homeForLease == "" || !upgrade.RouteConfigured(homeForLease) {
				return nil
			}
			if spawnedBackendURL == "" {
				return fmt.Errorf("auto-upgrade: no spawned backend to flip to")
			}
			r, err := upgrade.AppendBackend(homeForLease, spawnedBackendURL)
			if err != nil {
				return err
			}
			slog.Info("auto-upgrade: edge primary flipped (affinity pins unchanged)",
				"primary", r.Primary, "url", spawnedBackendURL)
			return nil
		},
		DrainOld: func(ctx context.Context) error {
			// Keep singleton ownership until the old backend actually
			// stops its workers in runServe's drain. Pinned sessions can
			// keep this backend alive throughout the affinity wait.
			if homeForLease == "" || !upgrade.RouteConfigured(homeForLease) {
				return restartManagedDaemon(ctx)
			}
			// Affinity drain: keep serving pinned sessions until edge
			// reports pin_counts[self]==0, then graceful SIGTERM.
			selfIdx := -1
			if rf, err := upgrade.ReadRoute(homeForLease); err == nil {
				selfIdx = rf.IndexOfBackend(selfBackendURL)
			}
			if selfIdx < 0 {
				slog.Warn("auto-upgrade: self not in edge-route; signaling immediately",
					"self", selfBackendURL)
				return signalSelfSIGTERM()
			}
			maxWait := orchQuiescence
			if maxWait <= 0 {
				maxWait = upgrade.DefaultDrainMaxWait
			}
			if d := os.Getenv("MNEMO_DRAIN_MAX_WAIT"); d != "" {
				if parsed, err := time.ParseDuration(d); err == nil {
					maxWait = parsed
				}
			}
			slog.Info("auto-upgrade: affinity drain waiting for pins to clear",
				"self_idx", selfIdx, "max_wait", maxWait)
			return upgrade.AffinityDrain(ctx, &upgrade.AffinityDrainArgs{
				BackendIdx: selfIdx,
				Pins: func(idx int) int {
					rf, err := upgrade.ReadRoute(homeForLease)
					if err != nil {
						// Never treat I/O/parse failure as zero pins —
						// that would SIGTERM with live sessions.
						return upgrade.PinUnknown
					}
					return rf.PinCountAt(idx)
				},
				MaxWait:      maxWait,
				PollInterval: upgrade.DefaultDrainPoll,
				Reap: func(ctx context.Context) error {
					slog.Info("auto-upgrade: pins clear (or max wait); SIGTERM self")
					return signalSelfSIGTERM()
				},
			})
		},
		OnUpgrade: func(from, to string) {
			slog.Info("auto-upgrade: version change side effects", "from", from, "to", to)
			sessions := activeSessions.Snapshot()
			// Banners + best-effort tools/list_changed (🎯T97.6 / criterion 4).
			upgradeFX.OnVersionChange(sessions, from, to)
			if homeForLease == "" {
				return
			}
			if err := upgrade.WritePendingNotice(homeForLease, upgrade.PendingNotice{
				From:     from,
				To:       to,
				Sessions: sessions,
			}); err != nil {
				slog.Warn("auto-upgrade: write pending notice", "err", err)
			}
		},
	})
	if cfg.AutoUpgrade.Enabled {
		mode := "notify_only"
		if homebrewInstall {
			mode = "brew_upgrade+restart_via_" + service.Current().Kind.String()
			if homeForLease != "" && upgrade.RouteConfigured(homeForLease) {
				mode = "edge_affinity_drain"
			}
		}
		slog.Info("auto-upgrade: armed",
			"quiescence", orchQuiescence, "mode", mode, "phase", autoOrch.Phase())
	}
	go runAutoApplyLoop(ctx, autoOrch)

	// Determine the default username — used when a request arrives
	// without an explicit ?user=<name> query parameter. On a Windows
	// Service deployment (running as LocalSystem) there is no
	// sensible default, so every request MUST carry a user.
	//
	// Eager ForUser is deferred until *after* ListenAndServe so /health
	// (and the rest of the HTTP surface) is available during multi-minute
	// pre-migration backups and schema apply. See eagerOpenDefaultUser
	// below the listener start.
	defaultUser, defErr := store.DefaultUsername()
	if defErr != nil {
		slog.Info("no default user — requests must include ?user=<name>", "reason", defErr)
	} else {
		slog.Info("default user", "user", defaultUser)
	}

	// Self-diagnostics (🎯T83). A registry of health checks (summariser
	// workdir, claude on PATH, configured roots, the compaction breaker,
	// backfill-since-startup, db responsiveness) driven by a scheduler:
	// the full suite at startup, fast checks every few minutes, the full
	// suite hourly. A fail-severity transition fires an opt-out OS
	// notification that deep-links to the dashboard health page. The same
	// registry backs the /health endpoint and the mnemo_ops(op=doctor) tool.
	// Built before the store opens so /health can report boot phases
	// (startup.ready) during pre-migration backup.
	daemonStart := time.Now()
	diagReg := reg.BuildDiagRegistry(defaultUser, daemonStart)
	// /health content-negotiates HTML for browsers (notification clicks).
	notifyCfg := diag.DefaultNotifierConfig(localBaseURL + "/health")
	if cfg.DisableHealthNotifications {
		notifyCfg.Enabled = false
	}
	// The SSE hub (🎯T86) was created earlier so plugins can publish
	// plugin.reload during startup reconcile (🎯T102.9). Health alerts
	// always go through the hub → multi-purpose native shim (notifications,
	// optional menu-bar chrome). There is no parallel osascript path and
	// no "is the menubar up?" gate. The scheduler also streams every
	// report so the shim's dashboard and glyph stay live.
	notifier := diag.NewNotifier(notifyCfg)
	notifier.OnAlert(func(a diag.Alert) {
		eventHub.Publish(api.Event{Type: "alert", Data: a})
		// 🎯T102.7: fan-out decided alerts to plugin notify facets.
		// Async + short HTTP timeout inside NotifyAll so a hung plugin
		// never wedges the diag notifier / scheduler.
		if pm := reg.PluginManager(); pm != nil {
			payload := plugin.NotifyPayload{
				Title: a.Name,
				Body:  a.Detail,
				URL:   a.DashboardURL,
			}
			if a.Kind == "recovery" && payload.Body == "" {
				payload.Body = "recovered"
			}
			go func() {
				if err := pm.NotifyAll(context.Background(), payload); err != nil {
					slog.Debug("plugin notify facet", "err", err)
				}
			}()
		}
	})
	// 🎯T140: throttle engage/lift must push even though the steady health
	// row is warn-only (Fail threshold would silence Observe).
	reg.SetThrottleNotifier(notifier)
	diagScheduler := diag.NewScheduler(diagReg, notifier, 0, 0)
	// Re-evaluate the budget throttle on the full pass (🎯T136), so the
	// check that reports throttle state reads a value from this pass
	// rather than one an hour old. Full tier because it runs several
	// usage aggregations, and a budget does not move on a fast tick.
	diagScheduler.BeforeFull(func() { reg.EvaluateThrottle(defaultUser) })
	// Run a full pass the moment the store is serving, so /health does not
	// serve the startup pass's "opening store" results for up to an hour.
	diagScheduler.SetReady(boot.Ready)
	diagScheduler.OnReport(func(rep diag.Report) {
		// Retained: a shim connecting between scheduler ticks gets the current
		// health snapshot immediately rather than waiting for the next tick.
		eventHub.PublishRetained(api.Event{Type: "health", Data: rep})
	})
	// Retained UI chrome flags for the shim (menu bar on/off is chrome,
	// not process lifecycle).
	publishUIConfig := func(menuBar bool) {
		eventHub.PublishRetained(api.Event{Type: "ui", Data: map[string]any{
			"menu_bar_app": menuBar,
		}})
	}
	publishUIConfig(cfg.MenuBarApp)
	go diagScheduler.Run(ctx)

	// Resolver threaded into tools.Handler. If the inbound request
	// carried no ?user= parameter, fall back to the process default
	// (empty on a service deployment, which produces a useful error).
	resolve := func(username string) (store.Backend, error) {
		if username == "" {
			if defErr != nil {
				return nil, errors.New(
					"no user identity on request; add ?user=<name> to the MCP URL",
				)
			}
			username = defaultUser
		}
		return reg.ForUser(username)
	}

	// effectiveUser maps an empty username (a request that omitted
	// ?user=) to the default user, mirroring resolve's fallback. Returns
	// ("", false) only on the Windows-Service path where there is no
	// default identity (defErr != nil); callers then resolve to nil. The
	// per-tool vault/compactor resolvers below route through this so they
	// reach the default user's instance exactly like every Backend tool
	// (🎯T79) — without it they returned "not configured" whenever the
	// request omitted ?user=.
	effectiveUser := func(username string) (string, bool) {
		if username == "" {
			if defErr != nil {
				return "", false
			}
			return defaultUser, true
		}
		return username, true
	}

	// Build the MCP server, register every tool, and expose it as an
	// HTTP streamable endpoint. Stateful mode lets clients maintain an
	// Mcp-Session-Id across requests — the value we thread through to
	// mnemo_self for session binding. WithHTTPContextFunc captures the
	// ?user=<name> query parameter onto every request's ctx so tool
	// handlers can look up the right user's store.
	mcpSrv := server.NewMCPServer(
		"mnemo",
		version,
		server.WithToolCapabilities(true),
	)
	// Best-effort tools/list_changed after upgrade (🎯T97.6). listChanged
	// is void-safe when no clients are connected.
	listChangedHolder.Set(func(from, to string) {
		upgrade.BroadcastListChanged(mcpSrv, from, to)
		slog.Info("auto-upgrade: tools/list_changed notified", "from", from, "to", to)
	})
	// Sibling process that loaded upgrade-pending: notify any clients that
	// attach to this new backend (best-effort).
	if pendingUpgradeFrom != "" {
		listChangedHolder.Send(pendingUpgradeFrom, pendingUpgradeTo)
	}
	handler := tools.NewHandler(resolve)

	// Wire the per-user vault syncer resolver so mnemo_vault's sync and
	// status ops work. Returns nil when vault is not configured for the
	// requested user; the tool handlers gracefully report this.
	handler.SetVaultResolver(func(username string) tools.VaultSyncer {
		u, ok := effectiveUser(username)
		if !ok {
			return nil
		}
		v := reg.VaultFor(u)
		if v == nil {
			return nil // avoid (*vault.Exporter)(nil) wrapped in interface
		}
		return v
	})

	// Wire the per-user compactor health reporter so
	// mnemo_ops op=compactor (🎯T67) can surface live watcher state.
	// Returns nil when the user's workers haven't started yet; the
	// tool gracefully reports "not available" in that case.
	handler.SetCompactorResolver(func(username string) tools.CompactorHealthReporter {
		u, ok := effectiveUser(username)
		if !ok {
			return nil
		}
		w := reg.CompactWatcherFor(u)
		if w == nil {
			return nil
		}
		return compactorAdapter{w: w}
	})

	// Wire the mnemo_config tool to the live Registry. Get returns a
	// snapshot of the current Config; Put persists the new config to
	// disk via store.WriteConfig (which re-runs the same validation as
	// LoadConfig) and asks the Registry to adopt it across every
	// already-initialised per-user Store.
	// Multi-purpose native shim supervisor (🎯T85.5): always keep Mnemo.app
	// running when installed (notifications + SSE consumer). menu_bar_app is
	// chrome-only and is published as a retained "ui" event for the shim.
	shimSup := newShimSupervisor()
	cfgCtl := configController{
		reg: reg, autoOrch: autoOrch,
		onMenuBar: publishUIConfig,
	}
	handler.SetConfigController(cfgCtl)
	// Configuration is file-only (🎯T156): the user's editor is the only
	// writer, and this is what makes an edit take effect. Without it,
	// removing mnemo_config would have quietly downgraded every
	// hot-reloadable key to "restart required".
	go watchConfigFile(ctx, cfgCtl)

	// Wire the self-diagnostics registry into mnemo_ops op=doctor (🎯T83) — the
	// same registry that backs the /health endpoint and the scheduler.
	handler.SetDiagRunner(diagReg)

	// 🎯T140: mnemo_ops op=budget / agent_trees (MCP home for spend after
	// mnemo_budget was removed). Humans use dashboard + `mnemo budget`.
	handler.SetBudgetWiring(cfg.Budget, func() (level, detail, remediation string) {
		st := reg.Governor().State()
		detail, remediation = reg.Governor().Describe()
		return st.Level.String(), detail, remediation
	})

	// 🎯T97.6: one-time upgrade notice on tool results (allowlisted sessions).
	handler.SetUpgradeNotices(upgradeNotices)

	// Build a federation client if linked_instances are configured —
	// this owns one persistent http.Client per peer and is shared
	// across every fan-out tool registration. Failure to construct
	// (e.g. a bad peer cert that slipped past startup validation)
	// disables fan-out but does not block the local listener.
	var fedClient *federation.Client
	if len(cfg.LinkedInstances) > 0 {
		mnemoDir, err := endpoint.DefaultDir()
		if err == nil {
			ep, err := endpoint.Load(mnemoDir)
			if err == nil {
				fedClient, err = federation.NewClient(ep, cfg.LinkedInstances)
				if err != nil {
					slog.Warn("federation client disabled", "err", err)
					fedClient = nil
				} else {
					slog.Info("federation peers configured", "peers", fedClient.PeerNames())
				}
			} else {
				slog.Warn("federation client disabled", "err", err)
			}
		}
	}

	if fedClient != nil && len(fedClient.PeerNames()) > 0 {
		// Skip the fan-out tools when registering defaults so we can
		// install our wrapper instead.
		handler.RegisterToolsExcept(mcpSrv, federation.FanoutToolNames)
		registerFanoutTools(mcpSrv, handler, fedClient)
	} else {
		handler.RegisterTools(mcpSrv)
	}

	// 🎯T102.10: bridge plugin MCP tools onto the local MCP server.
	// AddTool/DeleteTools support hot-reload without recreating the server.
	if pm := reg.PluginManager(); pm != nil {
		bridge := plugin.NewMCPServerBridge(
			func(tool mcp.Tool, h func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)) {
				mcpSrv.AddTool(tool, h)
			},
			func(names ...string) { mcpSrv.DeleteTools(names...) },
		)
		pm.SetToolBridge(bridge)
		pm.SetOnToolsChanged(func() {
			// Best-effort tools/list_changed for connected clients.
			mcpSrv.SendNotificationToAllClients("notifications/tools/list_changed", map[string]any{})
		})
		// Sync any plugins already reconciled at startup.
		// Reconcile already ran; force a no-op reconcile to push tools.
		pm.Reconcile(ctx, cfg.Plugins)
	}

	// httpSrv implements http.Handler so we can mount it inside our
	// own mux alongside the dashboard and REST API routes.
	httpSrv := server.NewStreamableHTTPServer(mcpSrv,
		server.WithStateful(true),
		server.WithHTTPContextFunc(tools.UsernameContextFunc),
		// Keep the GET (SSE) stream warm so NAT / OS keepalive doesn't
		// collapse it during idle stretches. Without this, an idle
		// Claude Code session sees "MCP error -32000: Connection closed"
		// on the first tool call after a few minutes of silence.
		server.WithHeartbeatInterval(30*time.Second),
	)

	// Wire up a single mux that serves:
	//   /mcp          → MCP streamable-HTTP endpoint (for Claude Code)
	//   /api/*        → JSON REST API (for the dashboard)
	//   /plugins/*    → reverse-proxy to ready plugin instances (🎯T102.5)
	//   /             → Web dashboard UI
	mux := http.NewServeMux()
	// Track MCP traffic for auto-apply quiescence (🎯T97.5) and remember
	// live session IDs so OnUpgrade can allowlist spanning sessions only.
	mcpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMCPActivity.Set(time.Now())
		if sid := r.Header.Get(edgeproxy.SessionIDHeader); sid != "" {
			activeSessions.Add(sid)
		}
		httpSrv.ServeHTTP(w, r)
	})
	mux.Handle("/mcp", mcpHandler)
	mux.Handle("/mcp/", mcpHandler) // catch sub-paths used by the MCP transport
	apiHandler := api.New(func(user string) (api.Backend, error) { return resolve(user) })
	apiHandler.SetDiagRunner(diagReg) // 🎯T83: serve GET /health from the diag registry
	// GET /health reads the scheduler's merged snapshot instead of running
	// every check per request; the registry above serves ?fresh=1.
	apiHandler.SetHealthSource(diagScheduler)
	apiHandler.SetEventHub(eventHub) // 🎯T86: serve GET /api/events (SSE) from the hub
	// 🎯T140: budget/throttle/agent-trees for dashboard, CLI, menubar.
	apiHandler.SetBudgetProvider(func() (*api.BudgetSnapshot, error) {
		mem, err := resolve("")
		if err != nil {
			return nil, err
		}
		b, err := mem.BudgetStatusNow(cfg.Budget, time.Now())
		if err != nil {
			return nil, err
		}
		st := reg.Governor().State()
		detail, rem := reg.Governor().Describe()
		snap := &api.BudgetSnapshot{
			Budget: b,
			Throttle: api.ThrottleSnapshot{
				Level:       st.Level.String(),
				Throttling:  st.Level != throttle.Full,
				Reason:      st.Reason,
				Lifts:       st.Lifts,
				Detail:      detail,
				Remediation: rem,
			},
		}
		if !st.Since.IsZero() {
			snap.Throttle.Since = st.Since.UTC().Format(time.RFC3339)
		}
		trees, terr := mem.AgentTrees(store.AgentTreeParams{Days: 7, Limit: 10})
		if terr == nil {
			snap.Trees = trees
		}
		return snap, nil
	})
	// 🎯T102.9: data-driven plugin UI list for the menu-bar popup.
	if pm := reg.PluginManager(); pm != nil {
		apiHandler.SetPluginUILister(pm)
	}
	// 🎯T187: CLI counterparts reach the tools through the daemon. The
	// bridge shares tools.Handler.Call with the /mcp mount, so a CLI
	// command cannot drift from the tool an agent calls.
	apiHandler.SetToolCaller(func(ctx context.Context, user, name string, args map[string]any) (string, bool, error) {
		return handler.Call(ctx, tools.CallContext{Username: user}, name, args)
	})
	apiHandler.RegisterRoutes(mux)

	// 🎯T102.5: reverse-proxy /plugins/<name>/* to ready instances (same
	// origin as the dashboard; WS/SSE pass through). Unknown/disabled
	// names 404. Manager may be nil when EffectiveHome failed at startup.
	mux.Handle("/plugins/", plugin.ProxyHandler(reg.PluginManager()))

	// 🎯T92: opt-in pprof on the local listener. Diagnosing the CPU burn
	// that motivated T91/T92 was slow because the release binary is stripped
	// and has no profiling surface — every investigation fell back to
	// `sample`/lldb across the cgo boundary. Gated behind MNEMO_PPROF=1
	// (off by default — pprof exposes runtime internals and a debug surface)
	// so the next "why is mnemo hot?" is a 30-second `go tool pprof`, not a
	// multi-hour delve session. Local listener only; never on the federated
	// mTLS port.
	if os.Getenv("MNEMO_PPROF") == "1" {
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		slog.Info("pprof enabled (MNEMO_PPROF=1)", "url", localBaseURL+"/debug/pprof/")
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(dashboardHTML)
	})

	slog.Info("mnemo serve starting", "version", version, "addr", localListeners.displayAddr)

	// Run the local HTTP server in a goroutine so we can react to ctx
	// cancellation (triggered by the Windows Service handler on SCM
	// Stop, or never triggered in the foreground case).
	//
	// Listen BEFORE eager store open: pre-migration backup can take
	// minutes on a multi-GB mnemo.db. /health must answer throughout
	// and report the boot phase (startup.ready).
	httpServers, errCh := localListeners.serve(mux)
	boot.Set(boot.PhaseListening, "HTTP listener up on "+localListeners.displayAddr+"; opening default-user store")

	// Always supervise the multi-purpose shim when Mnemo.app is present.
	// Menu-bar visibility is chrome toggled via the retained "ui" event,
	// not process lifecycle. Best-effort, macOS-only; no-op without the app.
	go shimSup.run(ctx)

	// Optionally start the federated mTLS server in parallel
	// (🎯T15.3). A startup failure here is non-fatal — we log and
	// continue serving local clients, so a missing endpoint cert or a
	// busy federated port doesn't take down the daemon.
	var fedSrv *http.Server
	if federatedAddr != "" {
		mnemoDir, err := endpoint.DefaultDir()
		if err != nil {
			slog.Warn("federated listener disabled", "err", err)
		} else {
			fedSrv, err = federation.Start(ctx, mnemoDir, federatedAddr, version,
				tools.NewHandler(resolve))
			if err != nil {
				slog.Warn("federated listener disabled", "err", err)
			}
		}
	}

	// Eager-start the default user's per-user workers (compactor,
	// reviewer, CI poller, backup worker, etc.) at daemon boot (🎯T62).
	// Runs after ListenAndServe so health stays available during
	// store.New → applySchema → pre-migration VACUUM+compress.
	// Multi-user lazy startup still works: ForUser(otherUser) on demand.
	// Open in a goroutine so an immediate Listen failure is not masked
	// by a multi-minute backup.
	openErrCh := make(chan error, 1)
	if defErr == nil {
		go func() {
			openErrCh <- eagerOpenDefaultUser(reg, defaultUser)
		}()
	} else {
		// Windows Service / no default identity: ready means "listener
		// up; stores open on first ?user= request".
		boot.Set(boot.PhaseReady, "listening; no default user (open stores on demand)")
		openErrCh <- nil
	}

	// Wait until the default-user store is open (or open is skipped),
	// or until the HTTP server fails / ctx cancels. Once open succeeds,
	// keep serving until Listen fails or ctx cancels.
	for {
		select {
		case err := <-errCh:
			slog.Error("HTTP MCP server failed", "err", err)
			return err
		case err := <-openErrCh:
			if err != nil {
				slog.Error("eager startup failed for default user", "user", defaultUser, "err", err)
				for _, srv := range httpServers {
					_ = srv.Close()
				}
				if fedSrv != nil {
					_ = fedSrv.Close()
				}
				return err
			}
			// Store ready — ignore further openErrCh (nil channel pattern:
			// reassign so subsequent loop iterations only wait on err/ctx).
			openErrCh = nil
			continue
		case <-ctx.Done():
			// drain below
		}

		slog.Info("mnemo serve draining", "deadline", drainDeadline)
		// Ordered graceful drain (🎯T97.1), bounded by drainDeadline:
		//   1. stop intake      — refuse new MCP/HTTP/federated requests,
		//                          let in-flight ones finish
		//   2. stop workers      — cancel per-user worker contexts
		//   3. quiesce read pool — close each readDB
		//   4. checkpoint writer — PRAGMA wal_checkpoint(TRUNCATE)
		//   5. release lease     — only after workers have stopped
		// Steps 2–4 are driven by reg.Close(), which is idempotent, so the
		// deferred reg.Close() above is a harmless second call. If the whole
		// sequence overruns drainDeadline we hard-exit — safe under crash-only
		// durability (residual WAL frames replay on the next start).
		drainCtx, cancelDrain := context.WithTimeout(context.Background(), drainDeadline)
		defer cancelDrain()
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			// 1. Stop intake. Bounded by its OWN short grace (🎯T122) so a
			// client that never disconnects cannot starve the durability
			// steps below. Shutdown waits for in-flight requests, and the
			// MCP transport keeps one open indefinitely by design, so this
			// phase timing out is the expected case whenever a client is
			// attached — not an error worth alarming about.
			graceful := []intakeStopper{httpSrv}
			force := make([]intakeCloser, 0, len(httpServers)+1)
			for _, srv := range httpServers {
				graceful = append(graceful, srv)
				force = append(force, srv)
			}
			if fedSrv != nil {
				graceful = append(graceful, fedSrv)
				force = append(force, fedSrv)
			}
			drainIntake(drainIntakeGrace, graceful, force)
			// Stop workers, quiesce read pools, checkpoint each writer.
			slog.Info("drain: stopping workers + checkpointing stores")
			reg.Close()
			// Only now may a peer start singleton background work.
			slog.Info("drain: releasing background lease")
			reg.ReleaseLease()
		}()
		select {
		case <-drained:
			slog.Info("mnemo serve drained cleanly")
			return nil
		case <-drainCtx.Done():
			slog.Warn("drain exceeded deadline; forcing exit (crash-only recovery on next start)",
				"deadline", drainDeadline)
			os.Exit(0)
			return nil // unreachable; os.Exit does not return
		}
	}
}

// eagerOpenDefaultUser opens the default user's store and starts its
// workers (🎯T62). Called after the HTTP listener is up so /health can
// report boot.Phase* while store.New runs pre-migration backup / schema
// apply. Sets boot.PhaseReady on success or boot.Fail on error.
func eagerOpenDefaultUser(reg *registry.Registry, defaultUser string) error {
	boot.Set(boot.PhaseOpeningStore, "eager-open default user "+defaultUser)
	if _, err := reg.ForUser(defaultUser); err != nil {
		boot.Fail(err)
		return err
	}
	boot.Set(boot.PhaseReady, "default-user store ready")
	slog.Info("default-user store ready", "user", defaultUser)
	return nil
}

// atomicTime is a mutex-guarded time.Time for MCP activity tracking.
type atomicTime struct {
	mu sync.Mutex
	t  time.Time
}

func (a *atomicTime) Set(t time.Time) {
	a.mu.Lock()
	a.t = t
	a.mu.Unlock()
}

func (a *atomicTime) Get() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.t
}

func runUpgradeDetectorLoop(ctx context.Context, d *upgrade.Detector) {
	// Immediate check at startup, then every hour (detector still
	// enforces its own MinInterval for the gh call).
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	do := func() {
		cr := d.Check(ctx)
		if cr.Err != nil {
			slog.Debug("upgrade check", "err", cr.Err)
			return
		}
		if cr.UpgradeAvailable {
			slog.Info("upgrade available", "detail", cr.Detail)
		}
	}
	do()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			do()
		}
	}
}

func runAutoApplyLoop(ctx context.Context, o *upgrade.Orchestrator) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := o.Tick(ctx); err != nil {
				slog.Warn("auto-upgrade tick", "err", err)
			}
		}
	}
}

func isHomebrewInstall() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	return homebrewInstallAt(exe)
}

// pinStampName is the file daemon-pin writes at the root of its copy of
// a keg: "<keg path> <sha256> <identifier>".
const pinStampName = ".pinned-from"

// homebrewInstallAt reports whether exe is Homebrew's mnemo, or a
// daemon-pin copy of Homebrew's keg (which `brew upgrade` still updates:
// the copy is refreshed on the next start). Without the second case a
// pinned daemon would never auto-upgrade.
func homebrewInstallAt(exe string) bool {
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if strings.Contains(exe, "/Cellar/mnemo/") || strings.Contains(exe, "/homebrew/") {
		return true
	}
	stamp, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "..", pinStampName))
	if err != nil {
		return false
	}
	keg, _, _ := strings.Cut(strings.TrimSpace(string(stamp)), " ")
	return strings.Contains(keg, "/Cellar/mnemo/")
}

func runBrewUpgrade(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "brew", "upgrade", "mnemo")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("brew upgrade mnemo: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// restartPlan is how auto-upgrade moves the daemon onto the new binary.
type restartPlan int

const (
	// planBrewServicesRestart: Homebrew's launchd job owns the daemon.
	planBrewServicesRestart restartPlan = iota
	// planExit: a supervisor that restarts on exit owns it (supervisord
	// autorestart, a KeepAlive LaunchAgent). Under daemon-pin the
	// restart also refreshes the pinned copy from the new keg.
	planExit
	// planLeaveRunning: nothing known would restart it, and
	// `brew services restart` would start a second daemon beside this
	// one. Keep serving the old image and say so.
	planLeaveRunning
)

// restartPlanFor picks the restart. `brew services restart` runs only
// when Homebrew's job is the one running this process: anywhere else it
// loads that job beside the real one, and two daemons share one
// database (🎯T164, 🎯T236). Off macOS there is no XPC_SERVICE_NAME to
// recognise Homebrew's job by, so None keeps the brew services restart
// it always had there.
func restartPlanFor(s service.Supervisor, goos string) restartPlan {
	switch s.Kind {
	case service.BrewServices:
		return planBrewServicesRestart
	case service.Supervisord, service.Launchd:
		return planExit
	}
	if goos != "darwin" {
		return planBrewServicesRestart
	}
	return planLeaveRunning
}

func restartManagedDaemon(ctx context.Context) error {
	s := service.Current()
	switch restartPlanFor(s, runtime.GOOS) {
	case planExit:
		slog.Info("auto-upgrade: exiting so the supervisor restarts onto the new binary",
			"supervisor", s.Kind.String(), "label", s.Label)
		return signalSelfSIGTERM()
	case planLeaveRunning:
		slog.Warn("auto-upgrade: new binary installed, but no known supervisor runs this daemon; " +
			"still serving the old one until it is restarted")
		return nil
	}
	slog.Info("auto-upgrade: brew services restart mnemo")
	return runBrewServicesRestart(ctx)
}

func runBrewServicesRestart(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "brew", "services", "restart", "mnemo")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("brew services restart mnemo: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func signalSelfSIGTERM() error {
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		return err
	}
	return p.Signal(syscall.SIGTERM)
}

// backendSelfURL is the loopback base URL peers/edge use for this
// process when it listens on addr (e.g. ":19421" → "http://127.0.0.1:19421").
func backendSelfURL(addr string) string {
	return localHTTPBaseURL(addr)
}

// spawnLoopbackBackend starts a sibling mnemo daemon on a free loopback
// port for edge-mediated handoff (🎯T97.5). Returns the base URL.
func spawnLoopbackBackend(ctx context.Context) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	cmd := exec.CommandContext(ctx, exe, "--addr", addr)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("spawn backend: %w", err)
	}
	// Detach: do not wait; the new process is supervised by the OS /
	// brew. Record PID for diagnostics.
	slog.Info("spawned backend process", "pid", cmd.Process.Pid, "addr", addr)
	go func() { _ = cmd.Wait() }()
	// Brief readiness wait: poll TCP until accept or timeout.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return "http://" + addr, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return "http://" + addr, nil // return anyway; edge will 502 until ready
}

// compactorAdapter satisfies tools.CompactorHealthReporter by
// projecting a *compact.Watcher's HealthSnapshot into the tools
// package's CompactorHealth type. Lives in main so the tools and
// compact packages stay free of each other (compact has no business
// importing tools and vice versa).
type compactorAdapter struct {
	w *compact.Watcher
}

func (a compactorAdapter) Health() tools.CompactorHealth {
	hs := a.w.Health()
	return tools.CompactorHealth{
		LastScanAt:            hs.LastScanAt,
		LastScanCount:         hs.LastScanCount,
		Backlog:               hs.Backlog,
		Quarantined:           hs.Quarantined,
		LastTickAt:            hs.LastTickAt,
		LastTickOutcome:       hs.LastTickOutcome,
		InFlightSession:       hs.InFlightSession,
		Counts:                hs.Counts,
		ScanInterval:          hs.ScanInterval,
		TickTimeout:           hs.TickTimeout,
		AddendaBudgetTokens:   hs.AddendaBudgetTokens,
		MaxCompactionsPerScan: hs.MaxCompactionsPerScan,
		MaxTokenRatio:         hs.MaxTokenRatio,
		FailureRatioHealthy:   hs.FailureRatioHealthy,
		FailureRatioMinSample: hs.FailureRatioMinSample,
	}
}

// configController adapts a *registry.Registry to tools.ConfigController.
// Defined in main rather than in registry to keep registry from
// importing the tools package (a cycle we already avoid for
// dependency hygiene).
type configController struct {
	reg       *registry.Registry
	autoOrch  *upgrade.Orchestrator
	onMenuBar func(bool) // live-publish menu_bar_app chrome flag to the shim
}

func (c configController) Get() store.Config {
	return c.reg.CurrentConfig()
}

// adopt applies a configuration the daemon has just read from disk.
//
// It used to be Put, and used to write the file first: mnemo_config
// op=write made the daemon a second writer of config.json. Configuration
// is file-only now (🎯T156) — the user's editor is the only writer and
// the watcher calls this — so the write step is gone and this is purely
// the in-process adoption half.
func (c configController) adopt(newCfg store.Config) registry.ReloadReport {
	old := c.reg.CurrentConfig()
	rep := c.reg.Reload(newCfg)
	// menu_bar_app is chrome-only: tell the always-running shim whether to
	// show the status item. Process lifecycle is independent (🎯T85.5).
	if old.MenuBarApp != newCfg.MenuBarApp {
		rep.Changed = append(rep.Changed, "menu_bar_app")
		if c.onMenuBar != nil {
			c.onMenuBar(newCfg.MenuBarApp)
		}
		rep.Adopted = append(rep.Adopted, "menu_bar_app")
	}
	// Adopt auto_upgrade live (enabled + quiescence). Apply still only
	// runs on Homebrew non-Windows installs (orchestrator NotifyOnly).
	if c.autoOrch != nil {
		auChanged := old.AutoUpgrade.Enabled != newCfg.AutoUpgrade.Enabled ||
			old.AutoUpgrade.Quiescence != newCfg.AutoUpgrade.Quiescence
		if auChanged {
			rep.Changed = append(rep.Changed, "auto_upgrade")
			c.autoOrch.SetEnabled(newCfg.AutoUpgrade.Enabled)
			if q, err := newCfg.AutoUpgrade.EffectiveQuiescence(); err == nil {
				c.autoOrch.SetQuiescence(q)
			}
			rep.Adopted = append(rep.Adopted, "auto_upgrade")
		}
	}
	return rep
}

// configWatchInterval is how often the daemon looks for a config edit.
// Polling mtime rather than using fsnotify: this is one file, editors
// replace it by rename as often as they write in place (which fsnotify
// reports inconsistently across platforms), and a two-second latency on
// a hand edit is imperceptible.
const configWatchInterval = 2 * time.Second

// watchConfigFile adopts ~/.mnemo/config.json when it changes on disk.
//
// Reads are best-effort by design: a half-written file parses as invalid
// JSON, which is logged and ignored, and the next write is picked up
// normally. A parse error must never take the daemon down or clear live
// settings — the user is mid-edit, not asking for defaults.
func watchConfigFile(ctx context.Context, ctl configController) {
	path, err := store.ConfigPath()
	if err != nil {
		slog.Warn("config watch disabled: cannot resolve config path", "err", err)
		return
	}
	watchConfigPath(ctx, path, store.LoadConfig, ctl.adopt)
}

// watchConfigPath is watchConfigFile with its dependencies passed in, so
// a test can drive it against a temp file without a Registry.
func watchConfigPath(
	ctx context.Context,
	path string,
	load func() (store.Config, error),
	adopt func(store.Config) registry.ReloadReport,
) {
	var lastMod time.Time
	var lastSize int64
	if fi, err := os.Stat(path); err == nil {
		lastMod, lastSize = fi.ModTime(), fi.Size()
	}
	ticker := time.NewTicker(configWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		fi, err := os.Stat(path)
		if err != nil {
			continue // deleted or unreadable: keep the live config
		}
		if fi.ModTime().Equal(lastMod) && fi.Size() == lastSize {
			continue
		}
		lastMod, lastSize = fi.ModTime(), fi.Size()
		newCfg, err := load()
		if err != nil {
			slog.Warn("config file changed but does not parse; keeping the running configuration",
				"path", path, "err", err)
			continue
		}
		rep := adopt(newCfg)
		// Logged unconditionally, including when nothing semantic
		// changed. "Did mnemo see my edit?" has to be answerable from
		// the log, and it was not: an edit to a key Reload does not
		// report — terminal.backend, which is read per open — produced
		// total silence, which is indistinguishable from a watcher that
		// is not running.
		switch {
		case len(rep.Changed) == 0:
			slog.Info("config file changed; no live-adopted keys differ", "path", path)
		case len(rep.RequiresRestart) > 0:
			slog.Info("config reloaded from disk", "changed", rep.Changed,
				"adopted", rep.Adopted, "requires_restart", rep.RequiresRestart)
		default:
			slog.Info("config reloaded from disk", "changed", rep.Changed, "adopted", rep.Adopted)
		}
		for _, w := range rep.Warnings {
			slog.Warn("config reload warning", "detail", w)
		}
	}
}
