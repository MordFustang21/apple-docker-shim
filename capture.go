package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

func (api *runtimeAPI) capturePath(item appleContainer) string {
	key := sha256.Sum256([]byte(item.ID + "\x00" + item.Configuration.CreationDate.String()))
	return filepath.Join(api.logDir, fmt.Sprintf("%x", key))
}

func (api *runtimeAPI) claimCapture(r *http.Request) (appleContainer, string, func(), error) {
	api.mu.Lock()
	defer api.mu.Unlock()

	item, err := findContainer(r)
	if err != nil {
		return item, "", nil, err
	}

	dir := api.capturePath(item)
	if api.captureUsers == nil {
		api.captureUsers = make(map[string]int)
	}
	api.captureUsers[dir]++

	return item, dir, func() {
		api.mu.Lock()
		defer api.mu.Unlock()

		api.captureUsers[dir]--
		if api.captureUsers[dir] == 0 {
			delete(api.captureUsers, dir)
		}
	}, nil
}

func (api *runtimeAPI) startCaptured(r *http.Request, item appleContainer) (appleContainer, error) {
	dir := api.capturePath(item)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return item, err
	}

	stdout, err := os.OpenFile(filepath.Join(dir, "stdout"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return item, err
	}
	defer stdout.Close()

	stderr, err := os.OpenFile(filepath.Join(dir, "stderr"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return item, err
	}
	defer stderr.Close()

	exitPath := filepath.Join(dir, "exit")
	if err := os.Remove(exitPath); err != nil && !os.IsNotExist(err) {
		return item, err
	}

	// Open the exit file before start. An attach process can finish after
	// removal, so it must write through the open file without creating a path.
	exitFile, err := os.OpenFile(exitPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return item, err
	}

	// The attach process must outlive the HTTP request.
	cmd := runtimeCommand(context.Background(), "start", "--attach", "--", item.ID)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		exitFile.Close()
		_ = os.Remove(exitPath)
		return item, err
	}

	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		code := cmd.ProcessState.ExitCode()
		if code < 0 {
			code = 125
		}

		if _, writeErr := exitFile.WriteString(strconv.Itoa(code)); writeErr != nil {
			slog.Debug("cannot save exit status", "container", item.ID, "error", writeErr)
		}
		_ = exitFile.Close()

		if err != nil {
			slog.Debug("container attach ended", "container", item.ID, "error", err)
		}

		done <- err
	}()

	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case err := <-done:
			current, inspectErr := findContainer(r.WithContext(ctx))
			if inspectErr == nil && (!current.Status.StartedDate.Equal(item.Status.StartedDate) || current.Status.State == "running") {
				return current, nil
			}

			var exit *exec.ExitError
			if errors.As(err, &exit) && inspectErr == nil && current.state() == "exited" {
				return current, nil
			}

			if inspectErr != nil && item.Configuration.Labels[shimLabel+"auto-remove"] == "true" && runtimeStatus(inspectErr) == http.StatusNotFound {
				return item, nil
			}
			return item, err
		case <-ticker.C:
			current, err := findContainer(r.WithContext(ctx))
			if err == nil && (current.Status.State == "running" || !current.Status.StartedDate.Equal(item.Status.StartedDate)) {
				return current, nil
			}
		case <-ctx.Done():
			return item, ctx.Err()
		}
	}
}

func seekLogTail(file *os.File, lines int64) error {
	end, err := file.Seek(0, io.SeekEnd)
	if err != nil || lines == 0 || end == 0 {
		return err
	}

	var buffer [4096]byte
	for pos := end; pos > 0; {
		size := min(pos, int64(len(buffer)))
		pos -= size
		block := buffer[:size]
		if _, err := file.ReadAt(block, pos); err != nil {
			return err
		}

		if pos+size == end && block[len(block)-1] == '\n' {
			block = block[:len(block)-1]
		}

		for len(block) > 0 {
			index := bytes.LastIndexByte(block, '\n')
			if index < 0 {
				break
			}
			lines--
			if lines == 0 {
				_, err := file.Seek(pos+int64(index)+1, io.SeekStart)
				return err
			}
			block = block[:index]
		}
	}

	_, err = file.Seek(0, io.SeekStart)
	return err
}

func (api *runtimeAPI) capturedLogs(w http.ResponseWriter, r *http.Request, item appleContainer) bool {
	if api.logDir == "" || item.Configuration.InitProcess.Terminal {
		return false
	}

	dir := api.capturePath(item)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return false
	}

	stream := &outputStream{response: w}
	type logInput struct {
		file   *os.File
		writer streamWriter
	}

	var inputs []logInput
	for i, name := range []string{"stdout", "stderr"} {
		if !queryParamAsBool(r, name) {
			continue
		}

		file, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			runtimeError(w, err)
			return true
		}
		defer file.Close()

		if tail := r.URL.Query().Get("tail"); tail != "" && tail != "all" {
			lines, err := strconv.ParseUint(tail, 10, 32)
			if err != nil {
				apiError(w, http.StatusBadRequest, err)
				return true
			}
			if err := seekLogTail(file, int64(lines)); err != nil {
				runtimeError(w, err)
				return true
			}
		}

		inputs = append(inputs, logInput{file, streamWriter{stream, byte(i + 1)}})
	}

	w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
	if len(inputs) == 0 {
		return true
	}

	follow := queryParamAsBool(r, "follow") && item.Status.State == "running"
	waitForCapture := queryParamAsBool(r, "shim-wait")
	if waitForCapture {
		follow = true
	}

	if follow {
		_ = http.NewResponseController(w).Flush()
	}

	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {
		for _, input := range inputs {
			if _, err := io.Copy(input.writer, input.file); err != nil {
				return true
			}
		}

		if !follow {
			return true
		}

		select {
		case <-r.Context().Done():
			return true
		case <-ticker.C:
			if waitForCapture {
				info, err := os.Stat(filepath.Join(dir, "exit"))
				follow = err == nil && info.Size() == 0
			} else {
				current, err := findContainer(r)
				follow = err == nil && current.Status.State == "running"
			}
		}
	}
}

func (api *runtimeAPI) attachContainer(w http.ResponseWriter, r *http.Request) {
	if queryParamAsBool(r, "stdin") {
		apiError(w, http.StatusNotImplemented, errors.New("attach does not support stdin"))
		return
	}

	item, dir, release, err := api.claimCapture(r)
	if err != nil {
		runtimeError(w, err)
		return
	}
	defer release()

	if api.logDir == "" || item.Configuration.InitProcess.Terminal {
		apiError(w, http.StatusNotImplemented, errors.New("attach requires captured output without a TTY"))
		return
	}

	logs, live := queryParamAsBool(r, "logs"), queryParamAsBool(r, "stream")
	waitForStart := live && item.state() == "created"
	exitPath := filepath.Join(dir, "exit")

	type attachOutput struct {
		path    string
		file    *os.File
		channel byte
	}

	var outputs []attachOutput
	for i, name := range []string{"stdout", "stderr"} {
		if !queryParamAsBool(r, name) || (!live && !logs) {
			continue
		}

		path := filepath.Join(dir, name)
		var file *os.File
		if !waitForStart {
			file, err = os.Open(path)
			if err != nil {
				runtimeError(w, err)
				return
			}
			defer file.Close()

			if !logs {
				if _, err := file.Seek(0, io.SeekEnd); err != nil {
					runtimeError(w, err)
					return
				}
			}
		}

		outputs = append(outputs, attachOutput{path, file, byte(i + 1)})
	}

	conn, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		runtimeError(w, err)
		return
	}
	defer conn.Close()

	stopClose := context.AfterFunc(r.Context(), func() { _ = conn.Close() })
	defer stopClose()

	status := "200 OK\r\n"
	if r.Header.Get("Upgrade") != "" {
		status = "101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n"
	}

	if _, err := buffered.WriteString("HTTP/1.1 " + status + "Content-Type: application/vnd.docker.multiplexed-stream\r\n\r\n"); err != nil {
		return
	}

	if err := buffered.Flush(); err != nil || len(outputs) == 0 {
		return
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	startTimeout := time.NewTimer(45 * time.Second)
	defer startTimeout.Stop()

	for {
		// Check for exit before reading so the final pass includes all output.
		info, err := os.Stat(exitPath)
		if err == nil {
			waitForStart = false

			for i := range outputs {
				output := &outputs[i]
				if output.file == nil {
					output.file, err = os.Open(output.path)
					if err != nil {
						return
					}
					defer output.file.Close()
				}

				if _, err := io.Copy(multiplexedWriter{conn, output.channel}, output.file); err != nil {
					return
				}
			}

			if !live || info.Size() != 0 {
				return
			}
		} else if !waitForStart || !errors.Is(err, os.ErrNotExist) {
			return
		}

		select {
		case <-r.Context().Done():
			return
		case <-startTimeout.C:
			if waitForStart {
				return
			}
		case <-ticker.C:
		}
	}
}

func (api *runtimeAPI) waitContainer(w http.ResponseWriter, r *http.Request) {
	condition := r.URL.Query().Get("condition")
	switch condition {
	case "", "not-running", "next-exit", "removed":
	default:
		apiError(w, http.StatusBadRequest, errors.New("invalid wait condition"))
		return
	}

	item, dir, release, err := api.claimCapture(r)
	if err != nil {
		runtimeError(w, err)
		return
	}
	defer release()

	type waitError struct{ Message string }
	type waitResult struct {
		StatusCode int
		Error      *waitError `json:",omitempty"`
	}

	state := item.state()
	if (condition == "" || condition == "not-running") && state == "created" {
		writeJSON(w, http.StatusOK, waitResult{})
		return
	}

	if api.logDir == "" || item.Configuration.InitProcess.Terminal {
		apiError(w, http.StatusNotImplemented, errors.New("wait requires captured container output"))
		return
	}

	exitPath := filepath.Join(dir, "exit")
	previous, err := os.Stat(exitPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		runtimeError(w, err)
		return
	}

	if previous == nil && (state == "running" || state == "exited" && condition != "next-exit") {
		apiError(w, http.StatusConflict, errors.New("container has no captured exit status"))
		return
	}

	if state != "exited" || condition != "next-exit" {
		previous = nil
	}

	// Docker waits for the headers before it sends the start request.
	w.Header().Set("Content-Type", "application/json")
	if err := http.NewResponseController(w).Flush(); err != nil {
		return
	}

	code, err := waitCapture(r, exitPath, previous, condition == "removed")
	if r.Context().Err() != nil {
		return
	}

	result := waitResult{StatusCode: code}
	if err != nil {
		result.Error = &waitError{Message: err.Error()}
	}

	_ = json.NewEncoder(w).Encode(result)
}

func waitCapture(r *http.Request, exitPath string, previous os.FileInfo, removed bool) (int, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	var file *os.File
	var code int
	var exited bool

	for {
		if !exited {
			if file == nil {
				var err error
				file, err = openCaptureExit(exitPath, previous)
				if err != nil {
					return 0, err
				}
				if file != nil {
					defer file.Close()
				}
			}

			if file != nil {
				var data [16]byte
				n, err := file.ReadAt(data[:], 0)
				if err != nil && !errors.Is(err, io.EOF) {
					return 0, err
				}

				if n > 0 {
					code, err = strconv.Atoi(string(data[:n]))
					if err != nil || !removed {
						return code, err
					}
					exited = true
				}
			}
		}

		if removed && exited {
			if _, err := findContainer(r); err != nil {
				if runtimeStatus(err) == http.StatusNotFound {
					return code, nil
				}
				return 0, err
			}
		}

		select {
		case <-r.Context().Done():
			return 0, r.Context().Err()
		case <-ticker.C:
		}
	}
}

func openCaptureExit(path string, previous os.FileInfo) (*os.File, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || previous == nil {
		return file, err
	}

	info, err := file.Stat()
	if err != nil || os.SameFile(previous, info) {
		file.Close()
		return nil, err
	}
	return file, nil
}
