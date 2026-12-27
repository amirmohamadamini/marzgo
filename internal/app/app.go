// Package app wires the node together: it reads the environment, loads panel
// TLS, prepares the managed Xray backend and serves the panel gRPC API. It is
// the only package that knows every layer; cmd/marzgo just calls Run.
package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"marzgo/internal/adapter/xray"
	"marzgo/internal/transport/panel"
)

func env(name, fallback string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return fallback
}

func envBool(name string, fallback bool) (bool, error) {
	switch strings.ToLower(env(name, strconv.FormatBool(fallback))) {
	case "y", "yes", "t", "true", "on", "1":
		return true, nil
	case "n", "no", "f", "false", "off", "0", "":
		return false, nil
	default:
		return false, fmt.Errorf("%s requires a boolean", name)
	}
}

func transport(check bool) ([]grpc.ServerOption, error) {
	insecure, err := envBool("INSECURE", false)
	if err != nil || insecure {
		return nil, err
	}
	trustedPath := env("SSL_CLIENT_CERT_FILE", "")
	if trustedPath == "" {
		return nil, errors.New("TLS requires SSL_CLIENT_CERT_FILE")
	}
	hosts, err := certificateHosts(env("SSL_CERT_HOSTS", ""))
	if err != nil {
		return nil, err
	}
	trusted, err := os.ReadFile(trustedPath)
	if err != nil {
		return nil, fmt.Errorf("load SSL_CLIENT_CERT_FILE: %w", explainUnreadable(err))
	}
	certFile, keyFile := env("SSL_CERT_FILE", "./ssl_cert.pem"), env("SSL_KEY_FILE", "./ssl_key.pem")
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if errors.Is(err, os.ErrNotExist) {
		pair, err = generateKeyPair(certFile, keyFile, hosts, check)
	}
	if err != nil {
		return nil, fmt.Errorf("load SSL_CERT_FILE and SSL_KEY_FILE: %w", explainUnreadable(err))
	}
	// The panel can refuse a certificate it does not know, so only the operator
	// may replace an existing one.
	if missing := missingHosts(pair.Leaf, hosts); len(missing) != 0 {
		slog.Warn("The existing node certificate lacks names from SSL_CERT_HOSTS and was kept. To replace it, move the file away, restart the node and accept the new certificate in the panel. See OPERATIONS.md, section Node certificate.",
			"file", certFile, "missing", strings.Join(missing, ","))
	}
	credentials, err := panel.NewTLSCredentials(pair, trusted)
	if err != nil {
		return nil, err
	}
	return []grpc.ServerOption{grpc.Creds(credentials)}, nil
}

// Run validates the environment, prepares the managed Xray backend and, unless
// check is set, serves the panel until ctx is canceled. version is the Marzgo
// release reported in logs.
func Run(ctx context.Context, check bool, version string) error {
	started := time.Now()
	debug, err := envBool("DEBUG", false)
	if err != nil {
		return err
	}
	if debug {
		slog.SetLogLoggerLevel(slog.LevelDebug)
	}
	for _, name := range []string{"XRAY_ENABLED", "HYSTERIA_ENABLED", "SING_BOX_ENABLED"} {
		want := name == "XRAY_ENABLED"
		enabled, err := envBool(name, want)
		if err != nil {
			return err
		}
		if enabled != want {
			return fmt.Errorf("this Go node requires %s=%t", name, want)
		}
	}
	port, err := strconv.ParseUint(env("SERVICE_PORT", "53042"), 10, 16)
	if err != nil || port == 0 {
		return errors.New("SERVICE_PORT requires a port between 1 and 65535")
	}
	address := net.JoinHostPort(env("SERVICE_ADDRESS", "0.0.0.0"), strconv.FormatUint(port, 10))
	if _, err := net.ResolveTCPAddr("tcp", address); err != nil {
		return fmt.Errorf("resolve SERVICE_ADDRESS: %w", err)
	}
	opts, err := transport(check)
	if err != nil {
		return err
	}
	binary := env("XRAY_EXECUTABLE_PATH", "/usr/bin/xray")
	path := env("XRAY_CONFIG_PATH", "/etc/xray/config.json")
	if err := os.Setenv("XRAY_LOCATION_ASSET", env("XRAY_ASSETS_PATH", "/usr/share/xray")); err != nil {
		return err
	}
	versionCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	out, err := exec.CommandContext(versionCtx, binary, "version").CombinedOutput()
	cancel()
	if err != nil {
		return fmt.Errorf("read Xray version: %w", err)
	}
	xrayVersion := regexp.MustCompile(`^Xray (\d+\.\d+\.\d+)`).FindSubmatch(out)
	if xrayVersion == nil {
		return errors.New("unrecognized Xray version output")
	}
	if os.Getenv("XRAY_API_ADDRESS") != "" {
		slog.Warn("XRAY_API_ADDRESS is obsolete; using a private Unix socket")
	}
	socketDir, err := os.MkdirTemp("", "marzgo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(socketDir)
	// Without TLS the panel port has no authentication, and proxy users share
	// this host's network. A loopback bind does not help: a custom finalRules
	// entry can allow loopback destinations again.
	var blockedPort uint16
	if len(opts) == 0 {
		blockedPort = uint16(port)
	}
	backend, err := xray.PrepareManaged(ctx, binary, path, filepath.Join(socketDir, "api.sock"), env("AUTH_GENERATION_ALGORITHM", "xxh128"), string(xrayVersion[1]), env("XRAY_VLESS_REALITY_FLOW", "xtls-rprx-vision"), blockedPort)
	if err != nil {
		return err
	}
	defer backend.Close()
	inventory := backend.Inventory()
	autoRestart, err := envBool("XRAY_RESTART_ON_FAILURE", false)
	if err != nil {
		return err
	}
	seconds, err := strconv.ParseInt(env("XRAY_RESTART_ON_FAILURE_INTERVAL", "0"), 10, 64)
	if err != nil || seconds < 0 || seconds > math.MaxInt64/int64(time.Second) {
		return errors.New("XRAY_RESTART_ON_FAILURE_INTERVAL requires a nonnegative integer interval in seconds")
	}
	if check {
		slog.Info("node preflight passed", "marzgo", version, "xray", inventory.GetVersion(), "inbounds", len(inventory.Inbounds))
		return nil
	}
	if err := backend.Start(ctx); err != nil {
		return err
	}
	srv, err := panel.New(backend)
	if err != nil {
		return err
	}
	defer srv.Close()
	healthService := health.NewServer()
	srv.WatchBackend(autoRestart, time.Duration(seconds)*time.Second, func(running bool) {
		status := healthpb.HealthCheckResponse_NOT_SERVING
		if running {
			status = healthpb.HealthCheckResponse_SERVING
		}
		healthService.SetServingStatus("", status)
	})
	srv.WatchCertificates(time.Minute)
	// The TLS monitor probes every ten seconds with a two-second timeout. Keep
	// the port closed long enough for it to observe the previous node's exit.
	if len(opts) > 0 {
		select {
		case <-time.After(time.Until(started.Add(13 * time.Second))):
		case <-ctx.Done():
			return nil
		}
	}
	rpc := srv.GRPCServer(opts...)
	healthpb.RegisterHealthServer(rpc, healthService)
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	if len(opts) == 0 && !listener.Addr().(*net.TCPAddr).IP.IsLoopback() {
		slog.Warn("Unauthenticated plaintext panel listener is bound outside loopback", "address", listener.Addr())
	}
	served := make(chan error, 1)
	go func() { served <- rpc.Serve(srv.Listener(listener)) }()
	slog.Info("node service running", "marzgo", version, "address", listener.Addr(), "xray", inventory.GetVersion())
	select {
	case <-ctx.Done():
	case err = <-served:
	}
	healthService.Shutdown()
	// A panel SyncUsers stream can stay open for the whole connection. Allow
	// in-flight replies one second, then cancel handlers before reaping Xray.
	force := time.AfterFunc(time.Second, func() {
		srv.Close()
		rpc.Stop()
	})
	rpc.GracefulStop()
	force.Stop()
	return err
}
