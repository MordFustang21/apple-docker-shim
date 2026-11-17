package main

import (
	"bytes"
	"context"
	"crypto/sha256"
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
		if !queryBool(r, name) {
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

	follow := queryBool(r, "follow") && item.Status.State == "running"
	waitForCapture := queryBool(r, "shim-wait")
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

func (api *runtimeAPI) waitContainer(w http.ResponseWriter, r *http.Request) {
	item, err := findContainer(r)
	if err != nil {
		runtimeError(w, err)
		return
	}

	if api.logDir == "" || item.Configuration.InitProcess.Terminal {
		apiError(w, http.StatusNotImplemented, errors.New("wait requires captured container output"))
		return
	}
	dir := api.capturePath(item)
	if _, err := os.Stat(dir); err != nil {
		apiError(w, http.StatusConflict, errors.New("container has no captured exit status"))
		return
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		data, err := os.ReadFile(filepath.Join(dir, "exit"))
		if err == nil && len(data) != 0 {
			code, err := strconv.Atoi(string(data))
			if err != nil {
				runtimeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, struct{ StatusCode int }{code})
			return
		}
		if err != nil {
			runtimeError(w, err)
			return
		}

		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}
