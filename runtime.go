package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
)

func (api *runtimeAPI) registerRuntimeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /images/json", listImages)
	mux.HandleFunc("GET /images/{name...}", inspectImageRoute)
	mux.HandleFunc("POST /images/create", pullImage)

	mux.HandleFunc("POST /containers/create", api.createContainer)
	mux.HandleFunc("GET /containers/json", listContainers)
	mux.HandleFunc("GET /containers/{id}/json", inspectContainer)
	mux.HandleFunc("POST /containers/{id}/start", api.containerAction("start"))
	mux.HandleFunc("POST /containers/{id}/stop", api.containerAction("stop"))
	mux.HandleFunc("DELETE /containers/{id}", api.containerAction("rm"))
	mux.HandleFunc("GET /containers/{id}/logs", api.containerLogs)
	mux.HandleFunc("POST /containers/{id}/attach", api.attachContainer)
	mux.HandleFunc("POST /containers/{id}/wait", api.waitContainer)

	registerResourceRoutes(mux)
	api.registerExecRoutes(mux)
}

func runtimeCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "container", args...)
}

func runtimeOutput(ctx context.Context, args ...string) ([]byte, error) {
	output, err := runtimeCommand(ctx, args...).Output()
	if err == nil {
		return output, nil
	}

	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return nil, fmt.Errorf("%s: %w", strings.TrimSpace(string(exit.Stderr)), err)
	}
	return nil, err
}

func runtimeList[T any](ctx context.Context, args ...string) ([]T, error) {
	output, err := runtimeOutput(ctx, args...)
	if err != nil {
		return nil, err
	}

	items := []T{}
	if err := json.Unmarshal(output, &items); err != nil {
		return nil, fmt.Errorf("decode container output: %w", err)
	}
	return items, nil
}

func apiError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"message": err.Error()})
}

func runtimeError(w http.ResponseWriter, err error) {
	apiError(w, runtimeStatus(err), err)
}

func runtimeStatus(err error) int {
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "notfound"), strings.Contains(message, "not found"), strings.Contains(message, "does not exist"):
		return http.StatusNotFound
	case strings.Contains(message, "alreadyexists"), strings.Contains(message, "already exists"), strings.Contains(message, "in use"):
		return http.StatusConflict
	case strings.Contains(message, "invalidargument"), strings.Contains(message, "invalid argument"):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func decodeRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(target); err != nil {
		apiError(w, http.StatusBadRequest, err)
		return false
	}
	return true
}
