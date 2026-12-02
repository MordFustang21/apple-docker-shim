package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const shimLabel = "io.apple-docker-shim."

type portBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string
}

type createRequest struct {
	Image, User, WorkingDir string
	Cmd, Entrypoint, Env    []string
	Tty, OpenStdin          bool
	Labels                  map[string]string
	ExposedPorts            map[string]json.RawMessage
	HostConfig              struct {
		Binds                                   []string
		Tmpfs                                   map[string]string
		AutoRemove, PublishAllPorts, Privileged bool
		NetworkMode                             string
		PortBindings                            map[string][]portBinding
		Mounts                                  []struct {
			Type, Source, Target string
			ReadOnly             bool
		}
	}
	NetworkingConfig struct {
		EndpointsConfig map[string]struct{ Aliases []string }
	}
}

type appleContainer struct {
	ID            string
	Configuration struct {
		CreationDate time.Time
		Labels       map[string]string
		Image        struct {
			Reference  string
			Descriptor struct{ Digest string }
		}
		InitProcess struct {
			Terminal                     bool
			Executable, WorkingDirectory string
			Arguments, Environment       []string
		}
		PublishedPorts []struct {
			ContainerPort, HostPort, Count int
			HostAddress, Proto             string
		}
	}
	Status struct {
		State                    string
		ExitCode                 int
		StartedDate, StoppedDate time.Time
		Networks                 []struct{ Network, IPv4Address, IPv4Gateway, MacAddress string }
	}
}

func containerArgs(input createRequest, name, platform string) ([]string, error) {
	if input.Image == "" {
		return nil, errors.New("Image is required")
	}
	if input.HostConfig.Privileged {
		return nil, errors.New("privileged containers are unsupported")
	}

	args := []string{"create", "--name=" + name}
	for flag, value := range map[string]string{
		"user": input.User, "workdir": input.WorkingDir, "platform": platform,
	} {
		if value != "" {
			args = append(args, "--"+flag+"="+value)
		}
	}
	if input.Tty {
		args = append(args, "--tty")
	}
	if input.OpenStdin {
		args = append(args, "--interactive")
	}
	if input.HostConfig.AutoRemove {
		args = append(args, "--rm")
	}

	for _, env := range input.Env {
		if strings.Contains(env, "=") {
			args = append(args, "--env="+env)
		}
	}

	for key, value := range input.Labels {
		if strings.Contains(key, "=") {
			return nil, fmt.Errorf("invalid label key %q", key)
		}
		args = append(args, "--label="+key+"="+value)
	}

	for target, options := range input.HostConfig.Tmpfs {
		if !path.IsAbs(target) || strings.Contains(target, ":") {
			return nil, fmt.Errorf("tmpfs target must be an absolute path: %q", target)
		}
		spec := target
		if options != "" {
			spec += ":" + options
		}
		args = append(args, "--tmpfs="+spec)
	}

	for _, bind := range input.HostConfig.Binds {
		args = append(args, "--volume="+bind)
	}

	for _, mount := range input.HostConfig.Mounts {
		if mount.Type != "bind" && mount.Type != "volume" {
			return nil, fmt.Errorf("unsupported mount type %q", mount.Type)
		}
		if strings.ContainsAny(mount.Source+mount.Target, ",") || mount.Source == "" || mount.Target == "" {
			return nil, errors.New("mount requires a source and target without commas")
		}
		spec := "type=" + mount.Type + ",source=" + mount.Source + ",target=" + mount.Target
		if mount.ReadOnly {
			spec += ",readonly"
		}
		args = append(args, "--mount="+spec)
	}

	network := input.HostConfig.NetworkMode
	if network != "" && network != "bridge" && network != "default" && network != "none" {
		if _, exists := input.NetworkingConfig.EndpointsConfig[network]; !exists {
			args = append(args, "--network="+network)
		}
	}
	if network == "none" {
		args = append(args, "--network=none")
	}

	for name, endpoint := range input.NetworkingConfig.EndpointsConfig {
		spec := name
		for _, alias := range endpoint.Aliases {
			if strings.Contains(alias, ",") {
				return nil, errors.New("network alias cannot contain a comma")
			}
			spec += ",alias=" + alias
		}
		args = append(args, "--network="+spec)
	}

	for port, bindings := range input.HostConfig.PortBindings {
		number, proto, err := parsePort(port)
		if err != nil {
			return nil, err
		}

		for _, binding := range bindings {
			if binding.HostPort == "" || binding.HostPort == "0" {
				continue
			}
			host := binding.HostPort
			if binding.HostIP != "" {
				host = net.JoinHostPort(binding.HostIP, binding.HostPort)
			}
			args = append(args, fmt.Sprintf("--publish=%s:%d/%s", host, number, proto))
		}
	}

	var specs []forwardSpec
	_ = json.Unmarshal([]byte(input.Labels[shimLabel+"ports"]), &specs)
	for _, spec := range specs {
		args = append(args, fmt.Sprintf("--publish=127.0.0.1:%d:%d/tcp", spec.BackendPort, spec.Port))
	}

	cmd := input.Cmd
	if len(input.Entrypoint) != 0 {
		args = append(args, "--entrypoint="+input.Entrypoint[0])
		cmd = slices.Concat(input.Entrypoint[1:], cmd)
	}
	return append(append(args, "--", input.Image), cmd...), nil
}

func (input *createRequest) publishExposedPorts(imagePorts map[string]json.RawMessage) {
	if input.HostConfig.PortBindings == nil {
		input.HostConfig.PortBindings = map[string][]portBinding{}
	}

	for _, ports := range []map[string]json.RawMessage{imagePorts, input.ExposedPorts} {
		for port := range ports {
			if len(input.HostConfig.PortBindings[port]) == 0 {
				input.HostConfig.PortBindings[port] = []portBinding{{}}
			}
		}
	}
}

func parsePort(port string) (int, string, error) {
	number, proto, _ := strings.Cut(port, "/")
	if proto == "" {
		proto = "tcp"
	}
	value, err := strconv.ParseUint(number, 10, 16)
	if err != nil || value == 0 || (proto != "tcp" && proto != "udp") {
		return 0, "", fmt.Errorf("invalid port %q", port)
	}
	return int(value), proto, nil
}

func (api *runtimeAPI) createContainer(w http.ResponseWriter, r *http.Request) {
	var input createRequest
	if !decodeRequest(w, r, &input) {
		return
	}

	name := r.URL.Query().Get("name")
	if name == "" {
		name = "shim-" + randomID()
	}

	if input.Labels == nil {
		input.Labels = map[string]string{}
	}

	for key := range input.Labels {
		if strings.HasPrefix(key, shimLabel) {
			apiError(w, http.StatusBadRequest, fmt.Errorf("reserved label %q", key))
			return
		}
	}

	images, err := runtimeList[appleImage](r.Context(), "image", "inspect", "--", input.Image)
	if err != nil {
		runtimeError(w, err)
		return
	}
	if len(images) == 0 {
		apiError(w, http.StatusNotFound, fmt.Errorf("image %q not found", input.Image))
		return
	}

	if input.HostConfig.PublishAllPorts {
		ports, err := images[0].exposedPorts(r.URL.Query().Get("platform"))
		if err != nil {
			runtimeError(w, err)
			return
		}
		input.publishExposedPorts(ports)
	}

	api.mu.Lock()
	defer api.mu.Unlock()

	// The periodic reaper handles other IDs. Check now only when this
	// request could reuse a name with resources still tracked by the shim.
	if len(api.forwards[name]) != 0 || api.autoLogs[name] != "" || len(api.autoVolumes[name]) != 0 {
		api.reapRemoved(r.Context())
	}

	forwards, err := reservePorts(input.HostConfig.PortBindings)
	if err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}

	keep := false
	defer func() {
		if !keep {
			closeForwards(forwards)
		}
	}()

	if len(forwards) > 0 {
		specs := make([]forwardSpec, 0, len(forwards))
		for _, forward := range forwards {
			specs = append(specs, forward.spec)
		}
		data, _ := json.Marshal(specs)
		input.Labels[shimLabel+"ports"] = string(data)
	}

	owned, err := prepareMounts(r.Context(), &input, name)
	if err != nil {
		runtimeError(w, err)
		return
	}
	defer func() {
		if !keep {
			deleteVolumes(owned)
		}
	}()

	if len(owned) != 0 {
		input.Labels[shimLabel+"volumes"] = strings.Join(owned, ",")
	}
	if input.HostConfig.AutoRemove {
		input.Labels[shimLabel+"auto-remove"] = "true"
	}

	args, err := containerArgs(input, name, r.URL.Query().Get("platform"))
	if err != nil {
		apiError(w, http.StatusBadRequest, err)
		return
	}

	result, err := runtimeOutput(r.Context(), args...)
	if err != nil {
		runtimeError(w, err)
		return
	}

	id := strings.TrimSpace(string(result))
	if id == "" {
		id = name
	}

	if len(forwards) > 0 {
		api.forwards[id] = forwards
	}
	if len(owned) > 0 && input.HostConfig.AutoRemove {
		api.autoVolumes[id] = owned
	}

	keep = true
	writeJSON(w, http.StatusCreated, map[string]any{"Id": id, "Warnings": []string{}})
}

func (item appleContainer) ports() map[string][]portBinding {
	ports := map[string][]portBinding{}
	forwards := item.forwardSpecs()
	for _, spec := range item.Configuration.PublishedPorts {
		for i := range max(spec.Count, 1) {
			internal := false
			for _, forward := range forwards {
				internal = internal || (spec.HostAddress == "127.0.0.1" && spec.HostPort+i == forward.BackendPort)
			}
			if internal {
				continue
			}
			port := fmt.Sprintf("%d/%s", spec.ContainerPort+i, spec.Proto)
			host := spec.HostAddress
			if host == "" {
				host = "0.0.0.0"
			}
			ports[port] = append(ports[port], portBinding{host, strconv.Itoa(spec.HostPort + i)})
		}
	}

	for _, spec := range forwards {
		host, port, err := net.SplitHostPort(spec.Address)
		if err == nil {
			key := strconv.Itoa(spec.Port) + "/tcp"
			ports[key] = append(ports[key], portBinding{host, port})
		}
	}
	return ports
}

func (item appleContainer) state() string {
	if item.Status.State == "stopped" {
		if item.Status.StartedDate.IsZero() && item.Status.StoppedDate.IsZero() {
			return "created"
		}
		return "exited"
	}
	return item.Status.State
}

func (item appleContainer) labels() map[string]string {
	labels := map[string]string{}
	for key, value := range item.Configuration.Labels {
		if !strings.HasPrefix(key, shimLabel) {
			labels[key] = value
		}
	}
	return labels
}

func findContainer(r *http.Request) (appleContainer, error) {
	id := r.PathValue("id")
	items, err := runtimeList[appleContainer](r.Context(), "inspect", "--", id)
	if err != nil {
		return appleContainer{}, err
	}
	if len(items) == 0 {
		return appleContainer{}, fmt.Errorf("container %q not found", id)
	}
	return items[0], nil
}

func inspectContainer(w http.ResponseWriter, r *http.Request) {
	item, err := findContainer(r)
	if err != nil {
		runtimeError(w, err)
		return
	}

	config := item.Configuration
	process := config.InitProcess
	networks := map[string]any{}
	for _, network := range item.Status.Networks {
		ip, _, _ := strings.Cut(network.IPv4Address, "/")
		networks[network.Network] = map[string]string{
			"NetworkID": network.Network, "IPAddress": ip,
			"Gateway": network.IPv4Gateway, "MacAddress": network.MacAddress,
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"Id": item.ID, "Name": "/" + item.ID, "Created": config.CreationDate,
		"Path": process.Executable, "Args": process.Arguments, "Image": config.Image.Descriptor.Digest,
		"State": map[string]any{
			"Running": item.Status.State == "running", "Status": item.state(),
			"ExitCode": item.Status.ExitCode, "StartedAt": item.Status.StartedDate, "FinishedAt": item.Status.StoppedDate,
		},
		"Config": map[string]any{
			"Image": config.Image.Reference, "Tty": process.Terminal, "Env": process.Environment,
			"WorkingDir": process.WorkingDirectory, "Labels": item.labels(),
		},
		"HostConfig":      map[string]any{"AutoRemove": config.Labels[shimLabel+"auto-remove"] == "true"},
		"NetworkSettings": map[string]any{"Ports": item.ports(), "Networks": networks},
	})
}

func listContainers(w http.ResponseWriter, r *http.Request) {
	args := []string{"list", "--format", "json"}
	if queryParamAsBool(r, "all") {
		args = append(args, "--all")
	}

	var filters map[string][]string
	if raw := r.URL.Query().Get("filters"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &filters); err != nil {
			apiError(w, http.StatusBadRequest, err)
			return
		}
	}

	items, err := runtimeList[appleContainer](r.Context(), args...)
	if err != nil {
		runtimeError(w, err)
		return
	}

	result := []map[string]any{}
	for _, item := range items {
		labels := item.labels()
		match := true
		for _, filter := range filters["label"] {
			key, value, exact := strings.Cut(filter, "=")
			actual, exists := labels[key]
			match = match && exists && (!exact || actual == value)
		}

		if !match {
			continue
		}

		ports := []map[string]any{}
		for key, bindings := range item.ports() {
			number, proto, err := parsePort(key)
			if err != nil {
				continue
			}
			for _, binding := range bindings {
				public, _ := strconv.Atoi(binding.HostPort)
				ports = append(ports, map[string]any{"IP": binding.HostIP, "PrivatePort": number, "PublicPort": public, "Type": proto})
			}
		}

		process := item.Configuration.InitProcess
		result = append(result, map[string]any{
			"Id": item.ID, "Names": []string{"/" + item.ID}, "Image": item.Configuration.Image.Reference,
			"ImageID": item.Configuration.Image.Descriptor.Digest, "State": item.state(), "Status": item.state(),
			"Created": item.Configuration.CreationDate.Unix(), "Labels": labels, "Ports": ports,
			"Command": strings.Join(append([]string{process.Executable}, process.Arguments...), " "),
		})
	}

	writeJSON(w, http.StatusOK, result)
}

// queryParamAsBool retrieves a query parameter and parses it as a boolean.
func queryParamAsBool(r *http.Request, key string) bool {
	value, _ := strconv.ParseBool(r.URL.Query().Get(key))
	return value
}

func (api *runtimeAPI) containerAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()

		item, err := findContainer(r)
		if err != nil {
			runtimeError(w, err)
			return
		}

		if action == "start" {
			if item.Status.State == "running" {
				w.WriteHeader(http.StatusNotModified)
				return
			}

			if err := api.startContainer(r, item); err != nil {
				runtimeError(w, err)
				return
			}

			w.WriteHeader(http.StatusNoContent)
			return
		}

		args := []string{action}
		var removeResources bool

		switch action {
		case "stop":
			if item.Status.State != "running" {
				w.WriteHeader(http.StatusNotModified)
				return
			}

			if timeout := r.URL.Query().Get("t"); timeout != "" {
				seconds, err := strconv.ParseUint(timeout, 10, 32)
				if err != nil {
					apiError(w, http.StatusBadRequest, err)
					return
				}

				args = append(args, "--time="+strconv.FormatUint(seconds, 10))
			}

			removeResources = item.Configuration.Labels[shimLabel+"auto-remove"] == "true"
		case "rm":
			if queryParamAsBool(r, "force") {
				args = append(args, "--force")
			}

			removeResources = true
		}

		if _, err := runtimeOutput(r.Context(), append(args, "--", item.ID)...); err != nil {
			runtimeError(w, err)
			return
		}

		if removeResources {
			api.removeForwards(item.ID)

			if api.logDir != "" {
				if err := os.RemoveAll(api.capturePath(item)); err != nil {
					slog.Warn("cannot remove captured logs", "container", item.ID, "error", err)
				}
			}

			delete(api.autoVolumes, item.ID)
			delete(api.autoLogs, item.ID)

			if volumes := item.Configuration.Labels[shimLabel+"volumes"]; volumes != "" {
				deleteVolumes(strings.Split(volumes, ","))
			}
		} else {
			setForwardTargets(api.forwards[item.ID], appleContainer{})
		}

		w.WriteHeader(http.StatusNoContent)
	}
}

func (api *runtimeAPI) startContainer(r *http.Request, item appleContainer) error {
	if err := api.restoreForwards(item); err != nil {
		return err
	}

	forwards := api.forwards[item.ID]
	for _, forward := range forwards {
		forward.releaseBackend()
	}

	capture := api.logDir != "" && !item.Configuration.InitProcess.Terminal
	current := item
	var err error

	if capture {
		current, err = api.startCaptured(r, item)
	} else {
		_, err = runtimeOutput(r.Context(), "start", "--", item.ID)
		if err == nil && len(forwards) != 0 {
			current, err = findContainer(r)
		}
	}

	if err != nil {
		return err
	}

	setForwardTargets(forwards, current)
	if capture && item.Configuration.Labels[shimLabel+"auto-remove"] == "true" {
		api.autoLogs[item.ID] = api.capturePath(item)
	}

	return nil
}

func validateBind(source string) error {
	if !filepath.IsAbs(source) {
		return nil
	}

	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("single-file bind mount %q is unsupported; use archive copy", source)
	}
	return nil
}

func logUnsupported(r *http.Request) {
	slog.Info("unsupported API route", "method", r.Method, "path", r.URL.Path)
}
