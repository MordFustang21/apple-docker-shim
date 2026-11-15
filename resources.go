package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

type appleResource struct {
	ID            string
	Configuration struct {
		Name         string
		CreationDate time.Time
		Labels       map[string]string
	}
	Status struct {
		IPv4Gateway, IPv4Subnet string
	}
}

func registerResourceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /networks/create", createResource("network"))
	mux.HandleFunc("GET /networks", readResource("network", false))
	mux.HandleFunc("GET /networks/{id}", readResource("network", true))
	mux.HandleFunc("DELETE /networks/{id}", removeResource("network"))
	mux.HandleFunc("POST /volumes/create", createResource("volume"))
	mux.HandleFunc("GET /volumes", readResource("volume", false))
	mux.HandleFunc("GET /volumes/{id}", readResource("volume", true))
	mux.HandleFunc("DELETE /volumes/{id}", removeResource("volume"))
}

func createResource(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Name, Driver         string
			Labels               map[string]string
			Options, DriverOpts  map[string]string
			Internal, EnableIPv6 bool
		}
		if !decodeRequest(w, r, &input) {
			return
		}

		if (input.Driver != "" && ((kind == "volume" && input.Driver != "local") ||
			(kind == "network" && input.Driver != "bridge"))) ||
			len(input.Options) != 0 || len(input.DriverOpts) != 0 || input.Internal || input.EnableIPv6 {
			apiError(w, http.StatusBadRequest, errors.New("unsupported driver or resource options"))
			return
		}
		if input.Name == "" {
			if kind == "network" {
				apiError(w, http.StatusBadRequest, errors.New("network name is required"))
				return
			}
			input.Name = "shim-volume-" + randomID()
		}
		args := []string{kind, "create"}
		for key, value := range input.Labels {
			if strings.HasPrefix(key, shimLabel) || strings.Contains(key, "=") {
				apiError(w, http.StatusBadRequest, fmt.Errorf("invalid or reserved label %q", key))
				return
			}
			args = append(args, "--label="+key+"="+value)
		}
		if _, err := runtimeOutput(r.Context(), append(args, "--", input.Name)...); err != nil {
			runtimeError(w, err)
			return
		}
		if kind == "network" {
			writeJSON(w, http.StatusCreated, map[string]string{"Id": input.Name, "Warning": ""})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"Name": input.Name, "Driver": "local", "Scope": "local", "Labels": input.Labels})
	}
}

func readResource(kind string, single bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		args := []string{kind, "list", "--format", "json"}
		if single {
			args = []string{kind, "inspect", "--", r.PathValue("id")}
		}
		items, err := runtimeList[appleResource](r.Context(), args...)
		if err != nil {
			runtimeError(w, err)
			return
		}

		result := []map[string]any{}
		for _, item := range items {
			name := item.Configuration.Name
			if name == "" {
				name = item.ID
			}
			entry := map[string]any{"Name": name, "Scope": "local", "Labels": item.Configuration.Labels}
			if kind == "network" {
				entry["Id"] = item.ID
				entry["Driver"] = "bridge"
				entry["Created"] = item.Configuration.CreationDate
				entry["IPAM"] = map[string]any{"Driver": "default", "Config": []map[string]string{
					{"Subnet": item.Status.IPv4Subnet, "Gateway": item.Status.IPv4Gateway},
				}}
			} else {
				entry["Driver"] = "local"
			}
			result = append(result, entry)
		}
		switch {
		case single && len(result) == 0:
			apiError(w, http.StatusNotFound, fmt.Errorf("%s not found", kind))
		case single:
			writeJSON(w, http.StatusOK, result[0])
		case kind == "volume":
			writeJSON(w, http.StatusOK, map[string]any{"Volumes": result, "Warnings": []string{}})
		default:
			writeJSON(w, http.StatusOK, result)
		}
	}
}

func removeResource(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := runtimeOutput(r.Context(), kind, "rm", "--", r.PathValue("id")); err != nil {
			runtimeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func prepareMounts(ctx context.Context, input *createRequest, containerID string) ([]string, error) {
	var owned []string
	addVolume := func() (string, error) {
		name := "shim-volume-" + randomID()
		_, err := runtimeOutput(ctx, "volume", "create", "--label="+shimLabel+"owner="+containerID, "--", name)
		if err != nil {
			return "", err
		}
		owned = append(owned, name)
		return name, nil
	}

	for i, bind := range input.HostConfig.Binds {
		source, _, named := strings.Cut(bind, ":")
		if !named {
			name, err := addVolume()
			if err != nil {
				deleteVolumes(owned)
				return nil, err
			}
			input.HostConfig.Binds[i] = name + ":" + bind
			continue
		}
		if err := validateBind(source); err != nil {
			deleteVolumes(owned)
			return nil, err
		}
	}
	for i, mount := range input.HostConfig.Mounts {
		if mount.Type == "bind" {
			if err := validateBind(mount.Source); err != nil {
				deleteVolumes(owned)
				return nil, err
			}
		}
		if mount.Type == "volume" && mount.Source == "" {
			name, err := addVolume()
			if err != nil {
				deleteVolumes(owned)
				return nil, err
			}
			input.HostConfig.Mounts[i].Source = name
		}
	}
	return owned, nil
}

func deleteVolumes(names []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, name := range names {
		if _, err := runtimeOutput(ctx, "volume", "rm", "--", name); err != nil {
			slog.Warn("cannot remove anonymous volume", "volume", name, "error", err)
		}
	}
}

// sweepOrphanVolumes removes volumes made for shim containers that no longer exist.
func (api *runtimeAPI) sweepOrphanVolumes(ctx context.Context) {
	containers, err := runtimeList[appleContainer](ctx, "list", "--all", "--format", "json")
	if err != nil {
		slog.Warn("cannot check volume owners", "error", err)
		return
	}
	volumes, err := runtimeList[appleResource](ctx, "volume", "list", "--format", "json")
	if err != nil {
		slog.Warn("cannot list anonymous volumes", "error", err)
		return
	}

	existing := make(map[string]bool, len(containers))
	for _, item := range containers {
		existing[item.ID] = true
	}
	for _, volume := range volumes {
		owner := volume.Configuration.Labels[shimLabel+"owner"]
		if owner != "" && strings.HasPrefix(volume.ID, "shim-volume-") && !existing[owner] {
			if _, err := runtimeOutput(ctx, "volume", "rm", "--", volume.ID); err != nil {
				slog.Warn("cannot remove orphan volume", "volume", volume.ID, "error", err)
			}
		}
	}
}
