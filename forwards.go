package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type runtimeAPI struct {
	logDir       string
	autoLogs     map[string]string
	captureUsers map[string]int
	mu           sync.Mutex
	forwards     map[string][]*portForward
	execs        map[string]*execSession
	autoVolumes  map[string][]string
}

func randomID() string {
	var data [16]byte
	_, _ = rand.Read(data[:])
	return hex.EncodeToString(data[:])
}

type forwardSpec struct {
	Address     string
	Port        int
	BackendPort int
}

type portForward struct {
	spec               forwardSpec
	listener           net.Listener
	backendReservation net.Listener
	target             atomic.Pointer[string]
	ctx                context.Context
	cancel             context.CancelFunc
}

func listenForward(spec forwardSpec) (*portForward, error) {
	listener, err := net.Listen("tcp", spec.Address)
	if err != nil {
		return nil, err
	}

	spec.Address = listener.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	forward := &portForward{spec: spec, listener: listener, ctx: ctx, cancel: cancel}
	go forward.serve()
	return forward, nil
}

func (f *portForward) serve() {
	for {
		source, err := f.listener.Accept()
		if err != nil {
			return
		}
		go f.copyConnection(source)
	}
}

func (f *portForward) copyConnection(source net.Conn) {
	defer source.Close()
	target := f.target.Load()
	if target == nil {
		return
	}

	peer, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(f.ctx, "tcp", *target)
	if err != nil {
		return
	}
	defer peer.Close()

	stop := context.AfterFunc(f.ctx, func() {
		_ = source.Close()
		_ = peer.Close()
	})
	defer stop()

	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(peer, source)
		_ = peer.(*net.TCPConn).CloseWrite()
		close(done)
	}()
	_, _ = io.Copy(source, peer)
	_ = source.(*net.TCPConn).CloseWrite()
	<-done
}

func reservePorts(bindings map[string][]portBinding) ([]*portForward, error) {
	var forwards []*portForward
	for port, entries := range bindings {
		number, proto, err := parsePort(port)
		if err != nil {
			closeForwards(forwards)
			return nil, err
		}
		for _, entry := range entries {
			if entry.HostPort != "" && entry.HostPort != "0" {
				value, err := strconv.ParseUint(entry.HostPort, 10, 16)
				if err != nil || value == 0 {
					closeForwards(forwards)
					return nil, fmt.Errorf("invalid host port %q", entry.HostPort)
				}
				continue
			}
			if proto != "tcp" {
				closeForwards(forwards)
				return nil, errors.New("dynamic port forwarding requires TCP")
			}
			host := entry.HostIP
			if host == "" {
				host = "127.0.0.1"
			}
			if net.ParseIP(host) == nil {
				closeForwards(forwards)
				return nil, fmt.Errorf("invalid host IP %q", host)
			}

			forward, err := listenForward(forwardSpec{Address: net.JoinHostPort(host, "0"), Port: number})
			if err != nil {
				closeForwards(forwards)
				return nil, err
			}
			backend, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				closeForwards(append(forwards, forward))
				return nil, err
			}
			forward.spec.BackendPort = backend.Addr().(*net.TCPAddr).Port
			forward.backendReservation = backend
			forwards = append(forwards, forward)
		}
	}
	return forwards, nil
}

func (item appleContainer) forwardSpecs() []forwardSpec {
	var specs []forwardSpec
	_ = json.Unmarshal([]byte(item.Configuration.Labels[shimLabel+"ports"]), &specs)
	return specs
}

func setForwardTargets(forwards []*portForward, item appleContainer) {
	for _, forward := range forwards {
		forward.target.Store(nil)
		if item.Status.State == "running" {
			address := net.JoinHostPort("127.0.0.1", strconv.Itoa(forward.spec.BackendPort))
			forward.target.Store(&address)
		}
	}
}

func (f *portForward) releaseBackend() {
	if f.backendReservation != nil {
		_ = f.backendReservation.Close()
		f.backendReservation = nil
	}
}

func closeForwards(forwards []*portForward) {
	for _, forward := range forwards {
		forward.releaseBackend()
		forward.cancel()
		_ = forward.listener.Close()
	}
}

func (api *runtimeAPI) removeForwards(id string) {
	closeForwards(api.forwards[id])
	delete(api.forwards, id)
}

func (api *runtimeAPI) restoreForwards(item appleContainer) error {
	if len(api.forwards[item.ID]) > 0 {
		return nil
	}

	var forwards []*portForward
	for _, spec := range item.forwardSpecs() {
		forward, err := listenForward(spec)
		if err != nil {
			closeForwards(forwards)
			return fmt.Errorf("restore published port for %s: %w", item.ID, err)
		}
		forwards = append(forwards, forward)
	}
	if len(forwards) != 0 {
		api.forwards[item.ID] = forwards
		setForwardTargets(forwards, item)
	}
	return nil
}

func (api *runtimeAPI) restoreRunning(ctx context.Context) {
	items, err := runtimeList[appleContainer](ctx, "list", "--all", "--format", "json")
	if err != nil {
		slog.Debug("cannot restore published ports", "error", err)
		return
	}
	for _, item := range items {
		if err := api.restoreForwards(item); err != nil {
			slog.Warn("cannot restore published ports", "error", err)
		}
	}
}

func (api *runtimeAPI) reapRemoved(ctx context.Context) {
	if len(api.forwards) == 0 && len(api.autoVolumes) == 0 && len(api.autoLogs) == 0 {
		return
	}

	output, err := runtimeOutput(ctx, "list", "--all", "--quiet")
	if err != nil {
		return
	}

	ids := bytes.Fields(output)
	existing := make(map[string]bool, len(ids))
	for _, id := range ids {
		existing[string(id)] = true
	}

	for id := range api.forwards {
		if !existing[id] {
			api.removeForwards(id)
		}
	}

	for id, dir := range api.autoLogs {
		if !existing[id] && api.captureUsers[dir] == 0 {
			if err := os.RemoveAll(dir); err != nil {
				slog.Warn("cannot remove captured logs", "container", id, "error", err)
				continue
			}
			delete(api.autoLogs, id)
		}
	}

	for id, volumes := range api.autoVolumes {
		if !existing[id] {
			deleteVolumes(volumes)
			delete(api.autoVolumes, id)
		}
	}
}
