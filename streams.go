package main

import (
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

type outputStream struct {
	mu       sync.Mutex
	response http.ResponseWriter
	raw      bool
	started  bool
}

type streamWriter struct {
	stream  *outputStream
	channel byte
}

func (w streamWriter) Write(data []byte) (int, error) {
	s := w.stream
	s.mu.Lock()
	defer s.mu.Unlock()

	s.started = true
	write := s.response.Write
	if !s.raw {
		write = multiplexedWriter{s.response, w.channel}.Write
	}

	n, err := write(data)
	if err == nil {
		err = http.NewResponseController(s.response).Flush()
	}
	return n, err
}

type multiplexedWriter struct {
	output  io.Writer
	channel byte
}

func (w multiplexedWriter) Write(data []byte) (int, error) {
	var header [8]byte
	header[0] = w.channel
	binary.BigEndian.PutUint32(header[4:], uint32(len(data)))

	if _, err := w.output.Write(header[:]); err != nil {
		return 0, err
	}
	return w.output.Write(data)
}

func streamCommand(w http.ResponseWriter, cmd *exec.Cmd, raw, stdout, stderr bool) error {
	s := &outputStream{response: w, raw: raw}
	w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if stdout {
		cmd.Stdout = streamWriter{s, 1}
	}
	if stderr {
		cmd.Stderr = streamWriter{s, 2}
	}

	err := cmd.Run()
	if err != nil && cmd.ProcessState == nil {
		runtimeError(w, err)
	}
	return err
}

const logTTYHeader = "X-Apple-Docker-Shim-Tty"

func (api *runtimeAPI) containerLogs(w http.ResponseWriter, r *http.Request) {
	item, err := findContainer(r)
	if err != nil {
		runtimeError(w, err)
		return
	}

	w.Header().Set(logTTYHeader, strconv.FormatBool(item.Configuration.InitProcess.Terminal))

	if api.capturedLogs(w, r, item) {
		return
	}

	args := []string{"logs"}
	if queryParamAsBool(r, "follow") && item.Status.State == "running" {
		args = append(args, "--follow")
	}
	if tail := r.URL.Query().Get("tail"); tail != "" && tail != "all" {
		count, err := strconv.ParseUint(tail, 10, 32)
		if err != nil {
			apiError(w, http.StatusBadRequest, err)
			return
		}
		args = append(args, "-n", strconv.FormatUint(count, 10))
	}

	// Apple reports combined container logs on stdout.
	show := queryParamAsBool(r, "stdout") || (item.Configuration.InitProcess.Terminal && queryParamAsBool(r, "stderr"))
	if !show {
		return
	}

	stream := &outputStream{response: w, raw: item.Configuration.InitProcess.Terminal}
	w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
	cmd := runtimeCommand(r.Context(), append(args, "--", item.ID)...)
	cmd.Stdout = streamWriter{stream, 1}
	var diagnostics strings.Builder
	cmd.Stderr = &diagnostics

	if err := cmd.Run(); err != nil && !stream.started {
		if diagnostics.Len() > 0 {
			err = errors.New(strings.TrimSpace(diagnostics.String()))
		}
		runtimeError(w, err)
	}
}

type execSession struct {
	container           string
	created             time.Time
	cmd                 []string
	env                 []string
	user, workDir       string
	tty, stdout, stderr bool
	started, running    bool
	code                int
}

func (api *runtimeAPI) registerExecRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /containers/{id}/exec", api.createExec)
	mux.HandleFunc("POST /exec/{id}/start", api.startExec)
	mux.HandleFunc("GET /exec/{id}/json", api.inspectExec)
	mux.HandleFunc("PUT /containers/{id}/archive", copyArchive)
}

func (api *runtimeAPI) createExec(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Cmd, Env                                                 []string
		User, WorkingDir                                         string
		Tty, AttachStdout, AttachStderr, AttachStdin, Privileged bool
	}
	if !decodeRequest(w, r, &input) {
		return
	}

	if len(input.Cmd) == 0 || input.Privileged || input.AttachStdin {
		apiError(w, http.StatusBadRequest, errors.New("exec requires a command and does not support stdin or privileged mode"))
		return
	}

	item, err := findContainer(r)
	if err != nil {
		runtimeError(w, err)
		return
	}
	id := randomID()
	api.mu.Lock()
	for key, session := range api.execs {
		if !session.running && time.Since(session.created) > time.Hour {
			delete(api.execs, key)
		}
	}
	api.execs[id] = &execSession{
		container: item.ID, cmd: input.Cmd, created: time.Now(),
		env: input.Env, user: input.User, workDir: input.WorkingDir,
		tty: input.Tty, stdout: input.AttachStdout, stderr: input.AttachStderr,
	}
	api.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]string{"Id": id})
}

func (api *runtimeAPI) startExec(w http.ResponseWriter, r *http.Request) {
	var input struct{ Detach, Tty bool }
	if !decodeRequest(w, r, &input) {
		return
	}

	if input.Detach {
		apiError(w, http.StatusBadRequest, errors.New("detached exec is unsupported"))
		return
	}

	api.mu.Lock()
	session, ok := api.execs[r.PathValue("id")]
	if !ok {
		api.mu.Unlock()
		apiError(w, http.StatusNotFound, errors.New("exec session not found"))
		return
	}
	if session.started {
		api.mu.Unlock()
		apiError(w, http.StatusConflict, errors.New("exec session already started"))
		return
	}
	session.started, session.running = true, true
	api.mu.Unlock()

	args := []string{"exec"}
	for _, env := range session.env {
		if strings.Contains(env, "=") {
			args = append(args, "--env="+env)
		}
	}
	if session.user != "" {
		args = append(args, "--user="+session.user)
	}
	if session.workDir != "" {
		args = append(args, "--workdir="+session.workDir)
	}
	if session.tty {
		args = append(args, "--tty")
	}
	args = append(append(args, "--", session.container), session.cmd...)
	cmd := runtimeCommand(r.Context(), args...)
	err := streamCommand(w, cmd, session.tty, session.stdout, session.stderr)

	api.mu.Lock()
	session.running = false
	if err != nil {
		session.code = 1
		if cmd.ProcessState != nil {
			session.code = cmd.ProcessState.ExitCode()
		}
	}
	api.mu.Unlock()
}

func (api *runtimeAPI) inspectExec(w http.ResponseWriter, r *http.Request) {
	api.mu.Lock()
	defer api.mu.Unlock()

	session, ok := api.execs[r.PathValue("id")]
	if !ok {
		apiError(w, http.StatusNotFound, errors.New("exec session not found"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ID": r.PathValue("id"), "ContainerID": session.container,
		"Running": session.running, "ExitCode": session.code,
	})
}

func copyArchive(w http.ResponseWriter, r *http.Request) {
	destination := r.URL.Query().Get("path")
	if !path.IsAbs(destination) {
		apiError(w, http.StatusBadRequest, errors.New("archive path must be absolute"))
		return
	}

	item, err := findContainer(r)
	if err != nil {
		runtimeError(w, err)
		return
	}

	// Extract inside the guest. Archive entries never become host paths.
	cmd := runtimeCommand(r.Context(), "exec", "--interactive", "--", item.ID, "tar", "-xf", "-", "-C", destination)
	cmd.Stdin = http.MaxBytesReader(w, r.Body, 256<<20)
	output, err := cmd.CombinedOutput()
	if err != nil {
		apiError(w, http.StatusBadRequest, errors.New("extract archive: "+err.Error()+" "+strings.TrimSpace(string(output))))
		return
	}
	w.WriteHeader(http.StatusOK)
}
