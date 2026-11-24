package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	release = "0.0.1-dev"
	minAPI  = "1.43"
	maxAPI  = "1.44"
)

var versionPrefix = regexp.MustCompile(`^/v([0-9]+\.[0-9]+)(/.*)$`)

type versionInfo struct {
	Version       string
	ApiVersion    string
	MinAPIVersion string
	Os            string
	Arch          string
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (api *runtimeAPI) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /_ping", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", maxAPI)
		w.Header().Set("OSType", "linux")
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "2")
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("OK"))
		}
	})

	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, versionInfo{release, maxAPI, minAPI, "linux", "arm64"})
	})

	mux.HandleFunc("GET /info", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"OSType": "linux", "Architecture": "aarch64",
			"OperatingSystem": "macOS (apple/container)", "ServerVersion": release,
		})
	})

	api.registerRuntimeRoutes(mux)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		logUnsupported(r)
		writeJSON(w, http.StatusNotImplemented, map[string]string{"message": "API operation is not implemented"})
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if parts := versionPrefix.FindStringSubmatch(r.URL.Path); parts != nil {
			if parts[1] != minAPI && parts[1] != maxAPI {
				writeJSON(w, http.StatusBadRequest, map[string]string{"message": "supported API versions are " + minAPI + " through " + maxAPI})
				return
			}
			r.URL.RawPath = strings.TrimPrefix(r.URL.EscapedPath(), "/v"+parts[1])
			r.URL.Path = parts[2]
		}
		mux.ServeHTTP(w, r)
	})
}

func listenSocket(path string) (net.Listener, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("socket path already exists: %s", path)
		}
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			conn.Close()
			return nil, fmt.Errorf("daemon already listening at %s", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("check socket: %w", err)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	// The daemon binds its socket before starting to serve requests.
	mask := syscall.Umask(0077)
	listener, err := net.Listen("unix", path)
	syscall.Umask(mask)
	if err != nil {
		return nil, err
	}

	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, err
	}

	return listener, nil
}

func serve(ctx context.Context, socket string, cleanup bool) error {
	listener, err := listenSocket(socket)
	if err != nil {
		return err
	}
	defer listener.Close()

	logDir := socket + ".logs"
	if err := os.MkdirAll(logDir, 0700); err != nil {
		return fmt.Errorf("create log directory: %w", err)
	}

	api := &runtimeAPI{logDir: logDir, forwards: map[string][]*portForward{}, execs: map[string]*execSession{}, autoVolumes: map[string][]string{}, autoLogs: map[string]string{}}
	restore, cancel := context.WithTimeout(ctx, 5*time.Second)
	api.restoreRunning(restore)
	if cleanup {
		api.sweepOrphanVolumes(restore)
	}
	cancel()
	defer func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		if cleanup {
			sweep, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			api.sweepOrphanVolumes(sweep)
		}
		for id := range api.forwards {
			api.removeForwards(id)
		}
	}()
	server := &http.Server{
		Handler: api.handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	reapCtx, stopReaper := context.WithCancel(ctx)
	defer stopReaper()
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-reapCtx.Done():
				return
			case <-ticker.C:
				api.mu.Lock()
				api.reapRemoved(reapCtx)
				api.mu.Unlock()
			}
		}
	}()
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	slog.Info("daemon listening", "socket", socket)
	select {
	case err = <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		defer server.Close()
		return server.Shutdown(shutdown)
	}
}

func socketClient(socket string) (*http.Client, error) {
	if host := os.Getenv("DOCKER_HOST"); host != "" {
		endpoint, err := url.Parse(host)
		if err != nil || endpoint.Scheme != "unix" || endpoint.Host != "" ||
			!filepath.IsAbs(endpoint.Path) || endpoint.RawQuery != "" || endpoint.Fragment != "" {
			return nil, errors.New("DOCKER_HOST must be a Unix socket URL such as unix:///path/to/socket")
		}
		socket = endpoint.Path
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	return &http.Client{Transport: transport}, nil
}

func printVersion(socket string) error {
	client, err := socketClient(socket)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	client.Timeout = 5 * time.Second
	response, err := client.Get("http://shim/version")
	if err != nil {
		return fmt.Errorf("connect to daemon at %s: %w", socket, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("daemon returned %s", response.Status)
	}
	var version versionInfo
	if err := json.NewDecoder(response.Body).Decode(&version); err != nil {
		return err
	}
	fmt.Printf("Client: %s\nServer: %s\nAPI version: %s\n", release, version.Version, version.ApiVersion)
	return nil
}

const commandHelp = `Apple Docker Shim
Run Docker tools with Apple's container runtime.

Usage:
  apple-docker-shim COMMAND [OPTIONS] [ARGUMENTS]

Commands:
  serve     Start the Docker API server
  version   Show the client and server versions
  pull      Download a container image
  run       Create and start a container
  ps        List containers
  inspect   Show container details
  exec      Run a command in a container
  logs      Show container output
  stop      Stop a container
  rm        Remove a container

Examples:
  apple-docker-shim serve
  apple-docker-shim run -d -p 8080:80 nginx:alpine
  apple-docker-shim logs --follow CONTAINER

Connection:
  The server socket defaults to ~/.apple-docker.sock.
  Set DOCKER_HOST=unix:///path/to/socket for client commands.

Use "apple-docker-shim COMMAND --help" for command options.
`

func run(args []string) error {
	usage := "Usage: apple-docker-shim serve [--socket PATH] [--debug] [--cleanup]"
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		fmt.Print(commandHelp)
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	socket := filepath.Join(home, ".apple-docker.sock")
	switch args[0] {
	case "serve":
		flags := flag.NewFlagSet("serve", flag.ContinueOnError)
		flags.StringVar(&socket, "socket", socket, "Unix socket path")
		debug := flags.Bool("debug", false, "Enable debug logging")
		cleanup := flags.Bool("cleanup", false, "Sweep orphaned shim volumes at startup and shutdown")
		if err := flags.Parse(args[1:]); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if flags.NArg() != 0 || strings.TrimSpace(socket) == "" {
			return errors.New(usage)
		}
		if *debug {
			slog.SetLogLoggerLevel(slog.LevelDebug)
		}
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer cancel()
		return serve(ctx, socket, *cleanup)
	case "version":
		if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
			fmt.Println("Usage: apple-docker-shim version\n\nShow the client and server versions.")
			return nil
		}
		if len(args) != 1 {
			return errors.New("Usage: apple-docker-shim version")
		}
		return printVersion(socket)
	default:
		return runClient(socket, args)
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		var code containerExit
		if errors.As(err, &code) {
			if err != code {
				fmt.Fprintln(os.Stderr, err)
			}
			os.Exit(int(code))
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
