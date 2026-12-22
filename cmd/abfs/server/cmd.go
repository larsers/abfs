// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	_ "net/http/pprof"
	"strconv"
	"time"

	"github.com/gorilla/mux"
	"github.com/spf13/pflag"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"

	aresgrpc "github.com/google/abfs/ares/grpc"
	arespb "github.com/google/abfs/ares/grpc/proto"
	"github.com/google/abfs/shared/cmd"
	"github.com/google/abfs/shared/cmd/clierr"
	"github.com/google/abfs/shared/cmd/root"
	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/reapi"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/authz"
	abfsgrpc "github.com/google/abfs/shared/remote/grpc"
	"github.com/google/abfs/shared/remote/grpc/authn"
	"github.com/google/abfs/shared/remote/grpc/server"
	"github.com/google/abfs/shared/remote/servers"
)

type serverCmd struct {
	*root.RootCmd
	*cmd.TelemetryProvider
	port             int
	httpHost         string
	httpPort         int
	noLinkValidation bool
	noHashValidation bool
	noLogging        bool
	maxConnectionAge time.Duration
	shutdownTimeout  time.Duration
	drainDelay       time.Duration
	probeInterval    time.Duration
	probeTimeout     time.Duration
	probeFailures    int
	aresEnabled      bool
	tlsCertFile      string
	tlsKeyFile       string
	authAudiences    []string
	agentTrustDomain string
	authOIDC         []string
	rolesFile        string
	aclEnabled       bool
	aclFile          string
	authEnabled      bool
	reapiEnabled     bool
	logSampleRate    float64

	authFlagsChecked bool
	loginServices    []authn.LoginService
	roles            *authz.RolesFile
}

func NewCmd(rootCmd *root.RootCmd) *serverCmd {
	return &serverCmd{RootCmd: rootCmd}
}

func (c *serverCmd) Spec() cmd.CmdSpec {
	return cmd.CmdSpec{
		Name:        "server",
		Usage:       "[-p <port>] [--http-port <port>] [--no-link-validation] [--no-hash-validation] [--ares-enabled] [--reapi-enabled] [--max-connection-age <duration>] [--drain-delay <duration>] [--shutdown-timeout <duration>] [--health-probe-interval <duration>] [--health-probe-timeout <duration>] [--health-probe-failures <n>] [--tls-cert-file <path>] [--tls-key-file <path>]",
		Aliases:     []string{},
		Desc:        `Start ABFS server for blobs, objects and map results.`,
		Subcommands: c.subcommands(),
	}
}

func (c *serverCmd) RegisterFlags(fl *pflag.FlagSet) {
	fl.BoolVarP(&c.noLinkValidation, "no-link-validation", "s", false, "Skip validating object links")
	fl.BoolVarP(&c.noHashValidation, "no-hash-validation", "c", false, "Skip validating checksum of objects")
	fl.BoolVarP(&c.noLogging, "no-logging", "L", false, "Skip logging of requests")
	fl.IntVarP(&c.port, "port", "p", 50051, "The server port")
	fl.StringVar(&c.httpHost, "http-host", "localhost", "The host or address the http (v1) server listens on. Its endpoints, such as /debug and /server/status, have no authentication; use an address other than localhost only on a trusted network")
	fl.IntVar(&c.httpPort, "http-port", 0, "The http (v1) server port")
	fl.DurationVar(&c.maxConnectionAge, "max-connection-age", 0, "A duration for the maximum amount of time a connection may exist before it will be closed by sending a GoAway. Supports units like '1h', '30m', '1s'. Default is 0 (no limit).")
	fl.DurationVar(&c.drainDelay, "drain-delay", 0, "How long to keep serving after a shutdown signal, while health checks already report NOT_SERVING, so that load balancers and health checkers stop sending new requests before the server stops accepting them. Size it from the health check interval times the unhealthy threshold. 0 means the drain starts at once.")
	fl.DurationVar(&c.shutdownTimeout, "shutdown-timeout", 25*time.Second, "How long to wait for pending RPCs on shutdown before closing their connections, so that a stalled or vanished client cannot keep the server from exiting. Keep it below the time your process manager waits before killing the server. 0 means no limit.")
	fl.DurationVar(&c.probeInterval, "health-probe-interval", 0, "How often to probe the storage backend while serving. When probes fail, health checks report NOT_SERVING for the overall status and the ABFS service, so that load balancers, Kubernetes readiness probes and other health checkers stop sending requests to this server. A backend outage shared by several servers marks all of them NOT_SERVING, and a load balancer with no healthy backend then fails every request unless it fails open. The GCP server's probe only reads, so it does not detect a lost write permission. A load balancer for ARES traffic should check the ARES service name, not the overall status. 0 means no probe.")
	fl.DurationVar(&c.probeTimeout, "health-probe-timeout", 5*time.Second, "How long one backend health probe may take before it counts as failed. Must be above 0 and not above --health-probe-interval.")
	fl.IntVar(&c.probeFailures, "health-probe-failures", 3, "Report NOT_SERVING when this many of the last 2N-1 backend health probes failed, and SERVING again after this many passed in a row.")
	// TODO: override hashpath or some other solution for local testing?
	fl.BoolVar(&c.aresEnabled, "ares-enabled", false, fmt.Sprintf("Polls the hashpath %q for the list of ARES servers to proxy to", aresgrpc.ConfigARESServersHashPath))
	fl.BoolVar(&c.reapiEnabled, "reapi-enabled", false, "Serve the cache services of the Remote Execution API on the same port, for clients such as Bazel")
	fl.StringVar(&c.tlsCertFile, "tls-cert-file", "", "Path to the TLS certificate file")
	fl.StringVar(&c.tlsKeyFile, "tls-key-file", "", "Path to the TLS key file")
	fl.StringSliceVar(&c.authAudiences, "auth-audience", nil, "The comma-separated audiences of the ID tokens to accept with --auth-enabled: the auth-audience of clients with auth-type gcpsa, and the OAuth client ID of the application default credentials of clients with auth-type gcpuser. '*' accepts a token made for any service")
	fl.StringVar(&c.agentTrustDomain, "auth-agent-trust-domain", "", "Also accept Google Cloud agents of this trust domain, for example agents.global.org-123456789012.system.id.goog, or agents.global.proj-<project number>.system.id.goog for a project without an organization. Used with --auth-enabled. Their tokens need an audience from --auth-audience")
	fl.StringArrayVar(&c.authOIDC, "auth-oidc", nil, "Also accept the users of an OpenID Connect login service of your company, used with --auth-enabled: issuer=<https URL>,client-id=<ID of the ABFS application>,domain=<email domain>. Repeat domain= for more domains, and the flag for more login services")
	fl.Func("roles-file", "The `path` of a YAML file that gives roles to users, used with --auth-enabled to limit what a user can do. The server reads a changed file within a minute", func(path string) error {
		// An unset variable in a start script must not turn the checks off.
		if path == "" {
			return errors.New("the path is empty")
		}
		c.rolesFile = path
		return nil
	})
	fl.BoolVar(&c.aclEnabled, "acl-enabled", false, "Enable reference authorization")
	fl.StringVar(&c.aclFile, "acl-file", "", "Path to a JSON file containing initial ACLs to set on the server")
	fl.BoolVar(&c.authEnabled, "auth-enabled", false, "Enable user authentication interceptors")
	fl.Float64Var(&c.logSampleRate, "log-sample-rate", 1.0, "Logging sampling rate for successfull calls (0 means no logging and 1 means all)")
}

func (c *serverCmd) subcommands() []cmd.ABFSCmd {
	return []cmd.ABFSCmd{
		&inMemoryCmd{serverCmd: c},
		&fileBasedCmd{serverCmd: c},
		&gcpCmd{serverCmd: c},
	}
}

func (c *serverCmd) Exec(ctx context.Context, fl *pflag.FlagSet) error {
	return clierr.NoSubcommandErr(fl)
}

func (c *serverCmd) checkHealthProbeFlags() error {
	if c.probeInterval < 0 {
		return fmt.Errorf("invalid --health-probe-interval %s: must not be negative", c.probeInterval)
	}
	if c.probeInterval == 0 {
		return nil
	}
	if c.probeTimeout <= 0 || c.probeTimeout > c.probeInterval {
		return fmt.Errorf("invalid --health-probe-timeout %s: must be above 0 and not above --health-probe-interval %s", c.probeTimeout, c.probeInterval)
	}
	if c.probeFailures < 1 {
		return fmt.Errorf("invalid --health-probe-failures %d: must be 1 or more", c.probeFailures)
	}
	return nil
}

func (c *serverCmd) Serve(ctx context.Context, abfsServer remote.RemoteCloser) error {
	if err := c.checkAuthFlags(); err != nil {
		return err
	}
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", c.port))
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}
	if err := c.checkHealthProbeFlags(); err != nil {
		_ = lis.Close()
		return err
	}

	if err := c.openRoles(); err != nil {
		return err
	}

	var aresProxy *aresgrpc.RandomConnMgr
	var proxyMap map[string]abfsgrpc.ConnectionManager

	if c.aresEnabled {
		aresProxy = aresgrpc.NewRandomConnMgr(ctx, abfsServer)
		proxyMap = map[string]abfsgrpc.ConnectionManager{
			arespb.ARES_ServiceDesc.ServiceName: aresProxy,
		}
	}

	composedServer := abfsServer
	// Allow bootstrapping of ACLs.
	if c.aclFile != "" {
		if err := servers.LoadAndSetACLs(ctx, composedServer, c.aclFile); err != nil {
			return fmt.Errorf("failed to load and set ACLs: %w", err)
		}
	}

	if c.aclEnabled {
		store := remote.NewRemoteStore(remote.NewCompressingCloser(remote.NopCloser{RemoteProvider: composedServer}))
		aclEvaluator := remote.NewACLEvaluator(store)
		composedServer = servers.NewACLServer(composedServer, aclEvaluator)
	}
	if !c.noLogging {
		composedServer = servers.NewLoggingServer(composedServer, log.Default(), 3, c.logSampleRate)
	}
	// Tests serve without a TelemetryProvider; the metrics then use the global
	// meter provider.
	var mp metric.MeterProvider
	if c.TelemetryProvider != nil {
		mp = c.MeterProvider
	}
	composedServer, err = servers.NewMetricsServer(composedServer, servers.MeterProviderOpt(mp))
	if err != nil {
		return fmt.Errorf("failed to create the metrics server: %w", err)
	}
	hs := health.NewServer()
	var extraOpts []grpc.ServerOption
	var methodRoles map[string]authz.Roles
	if c.reapiEnabled {
		methodRoles = reapi.MethodRoles
		extraOpts = append(extraOpts, grpc.MaxRecvMsgSize(reapi.MaxRequestSize))
	}
	if c.TelemetryProvider != nil && c.ServerHandler != nil {
		extraOpts = append(extraOpts, grpc.StatsHandler(c.ServerHandler))
	}
	s, err := server.NewGRPCServer(&server.GRPCServerOpts{
		Server:                   composedServer,
		AuthAudiences:            c.authAudiences,
		AuthAgentTrustDomain:     c.agentTrustDomain,
		AuthLoginServices:        c.loginServices,
		Roles:                    c.roles,
		MethodRoles:              methodRoles,
		ProxyPrefixToConnManager: proxyMap,
		MaxConnectionAge:         c.maxConnectionAge,
		CertFile:                 c.tlsCertFile,
		KeyFile:                  c.tlsKeyFile,
		AuthEnabled:              c.authEnabled,
		Health:                   hs,
		ExtraServerOpts:          extraOpts,
	})
	if err != nil {
		return fmt.Errorf("failed to create grpc server: %w", err)
	}
	if c.reapiEnabled {
		// The composed server applies the same ACLs and logging as for ABFS clients.
		index, _ := abfsServer.(reapi.SHA256Index)
		chunks, _ := abfsServer.(reapi.ChunkIndex)
		reapi.New(composedServer, index, chunks).Register(s)
		log.Printf("Serving the Remote Execution API cache")
	}

	if c.probeInterval > 0 {
		var probes map[string]func(context.Context) error
		if p, ok := abfsServer.(interface {
			HealthProbes() map[string]func(context.Context) error
		}); ok {
			probes = p.HealthProbes()
		}
		// Stops with the shutdown signal, when serveGRPC reports NOT_SERVING.
		probeCtx, cancelProbe := context.WithCancel(ctx)
		defer cancelProbe()
		go func() {
			if err := server.RunHealthProbe(probeCtx, &server.HealthProbeOpts{
				Health:   hs,
				Probes:   probes,
				Interval: c.probeInterval,
				Timeout:  c.probeTimeout,
				Failures: c.probeFailures,
			}); err != nil {
				log.Printf("WARNING: backend health probe not started: %v", err)
			}
		}()
	}

	go func() {
		// This goroutine will be terminated when the main process exits.
		httpLis, err := net.Listen("tcp", net.JoinHostPort(c.httpHost, strconv.Itoa(c.httpPort)))
		if err != nil {
			log.Fatalf("Could not bind to %s port %d: %v", c.httpHost, c.httpPort, err)
		}
		log.Printf("Starting a web-server on http://%s/", httpLis.Addr())
		router := mux.NewRouter()
		router.PathPrefix("/debug").Handler(http.DefaultServeMux)
		router.Path("/mark/{hash}/{key}/{value}").HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			vars := mux.Vars(r)
			hash := entities.NewHash(vars["hash"])
			key := vars["key"]
			value := vars["value"]

			count, err := abfsServer.Mark(r.Context(), hash, key, value)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = fmt.Fprintln(w, count)
		})
		if r, ok := abfsServer.(interface{ RegisterHTTPRoutes(*mux.Router) }); ok {
			r.RegisterHTTPRoutes(router)
		}
		if err := http.Serve(httpLis, router); err != nil {
			log.Fatalf("Error when starting or running http server: %v", err)
		}
	}()

	serveErr := serveGRPC(ctx, s, hs, lis, c.drainDelay, c.shutdownTimeout)
	if aresProxy != nil {
		if err := aresProxy.Close(); err != nil {
			log.Printf("WARNING: error stopping ares proxy: %v", err)
		}
	}
	return serveErr
}

// serveGRPC serves s on lis until ctx is canceled or s fails. It then reports
// NOT_SERVING on hs, keeps serving for drainDelay and stops s gracefully,
// closing the remaining connections after timeout.
func serveGRPC(ctx context.Context, s *grpc.Server, hs *health.Server, lis net.Listener, drainDelay, timeout time.Duration) error {
	stopCtx := ctx
	g, ctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		<-ctx.Done()
		if hs != nil {
			// Health checkers see the shutdown before the listener closes.
			hs.Shutdown()
		}
		// Only a requested stop waits; when Serve failed there is nothing to drain.
		if drainDelay > 0 && stopCtx.Err() != nil {
			log.Printf("Reporting NOT_SERVING and serving for %s before shutting down...", drainDelay)
			time.Sleep(drainDelay)
		}
		log.Printf("Shutting down gRPC server gracefully so pending RPCs can finish...")
		// GracefulStop waits for every handler to return, also for clients
		// that stopped reading or vanished. Stop cancels their contexts, so the
		// timeout bounds the shutdown for handlers that honour them. Waiting
		// for GracefulStop keeps the backend Close after every handler.
		if timeout > 0 {
			timer := time.AfterFunc(timeout, func() {
				log.Printf("Pending RPCs did not finish within %s, closing their connections", timeout)
				s.Stop()
			})
			defer timer.Stop()
		}
		s.GracefulStop()
		return nil
	})

	g.Go(func() error {
		log.Printf("server listening at %v serving", lis.Addr())
		if err := s.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			return fmt.Errorf("failed to serve: %w", err)
		}
		return nil
	})

	return g.Wait()
}

// checkAuthFlags runs before the server listens, so that a mistake shows up at once. The GCP server
// calls it earlier, before it connects to its databases.
func (c *serverCmd) checkAuthFlags() error {
	if c.authFlagsChecked {
		// The warnings are in the log already.
		return nil
	}
	err := c.validateAuthFlags()
	c.authFlagsChecked = err == nil
	return err
}

func (c *serverCmd) validateAuthFlags() error {
	switch {
	case c.rolesFile != "" && !c.authEnabled:
		return clierr.CLIErr("--roles-file needs --auth-enabled, because without it the server does not know its callers")
	case c.agentTrustDomain != "" && !c.authEnabled:
		return clierr.CLIErr("--auth-agent-trust-domain needs --auth-enabled, because without it the server accepts everyone")
	case len(c.authOIDC) > 0 && !c.authEnabled:
		return clierr.CLIErr("--auth-oidc needs --auth-enabled, because without it the server accepts everyone")
	case c.rolesFile != "" && c.noHashValidation:
		return clierr.CLIErr("--roles-file can't be combined with --no-hash-validation, because a caller could then store an object under the hash of another one")
	case c.rolesFile == "" && c.aclEnabled:
		log.Printf("WARNING: --acl-enabled checks only refs and cache entries, and takes users for the same one if their emails are equal up to the \"@\". Use --roles-file to check every call and the full email")
	}
	if !c.authEnabled {
		if len(c.authAudiences) > 0 {
			log.Printf("WARNING: --auth-audience has no effect without --auth-enabled, the server accepts calls without a token")
		}
		return nil
	}
	if err := authn.CheckAudiences(c.authAudiences); err != nil {
		return clierr.CLIErr(`--auth-enabled needs a valid --auth-audience: %v.
In an abfs command, put it after "server", because before it the flag is the one for clients. For example:
  abfs server --auth-enabled --auth-audience https://abfs.example.com file-based`, err)
	}
	if c.agentTrustDomain != "" {
		if err := authn.CheckAgentTrustDomain(c.agentTrustDomain); err != nil {
			return clierr.CLIErr("--auth-agent-trust-domain: %v", err)
		}
	}
	services, err := authn.ParseLoginServices(c.authOIDC)
	if err != nil {
		return clierr.CLIErr("--auth-oidc: %v", err)
	}
	c.loginServices = services
	return nil
}

func (c *serverCmd) openRoles() error {
	if c.rolesFile == "" || c.roles != nil {
		return nil
	}
	roles, err := authz.OpenRolesFile(c.rolesFile)
	if err != nil {
		return fmt.Errorf("failed to load --roles-file %s: %w", c.rolesFile, err)
	}
	c.roles = roles
	return nil
}
