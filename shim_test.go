package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHandshake(t *testing.T) {
	api := &runtimeAPI{}
	handler := api.handler()
	tests := []struct {
		method, path string
		status       int
	}{
		{"GET", "/v1.43/_ping", 200},
		{"HEAD", "/v1.44/_ping", 200},
		{"GET", "/v1.42/_ping", 400},
		{"GET", "/version", 200},
		{"POST", "/missing", 501},
	}
	for _, test := range tests {
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, httptest.NewRequest(test.method, test.path, nil))
			if res.Code != test.status {
				t.Fatalf("status = %d, want %d", res.Code, test.status)
			}
			if test.method == http.MethodHead && (res.Body.Len() != 0 || res.Header().Get("API-Version") != maxAPI) {
				t.Fatalf("HEAD response has headers %v and body %q", res.Header(), res.Body)
			}
		})
	}
}

func TestContainerArgs(t *testing.T) {
	input := createRequest{Image: "alpine", Entrypoint: []string{"sh", "-c"}, Cmd: []string{"echo ok"}, Env: []string{"FOO=bar"}}
	input.HostConfig.AutoRemove = true
	input.HostConfig.PortBindings = map[string][]portBinding{"80/tcp": {{HostIP: "127.0.0.1", HostPort: "8080"}}}
	args, err := containerArgs(input, "example", "")
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"create", "--name=example", "--rm", "--env=FOO=bar", "--publish=127.0.0.1:8080:80/tcp", "--entrypoint=sh", "--", "alpine", "-c", "echo ok"}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
}

func TestStreamFrame(t *testing.T) {
	res := httptest.NewRecorder()
	writer := streamWriter{&outputStream{response: res}, 2}
	if _, err := writer.Write([]byte("test")); err != nil {
		t.Fatal(err)
	}
	var header [8]byte
	header[0] = 2
	binary.BigEndian.PutUint32(header[4:], 4)
	want := append(header[:], "test"...)
	if !bytes.Equal(res.Body.Bytes(), want) {
		t.Fatalf("frame = %v, want %v", res.Body.Bytes(), want)
	}
}

func TestAttachAndWaitBeforeStart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SHIM_TEST_STARTED", filepath.Join(dir, "started"))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	runtime := `#!/bin/sh
case "$1" in
inspect)
    if [ -f "$SHIM_TEST_STARTED" ]; then
        printf '%s\n' '[{"id":"example","status":{"state":"stopped","startedDate":"2026-01-01T00:00:00Z"}}]'
    else
        printf '%s\n' '[{"id":"example","status":{"state":"stopped"}}]'
    fi
    ;;
start)
    printf 'out\n'
    printf 'err\n' >&2
    : > "$SHIM_TEST_STARTED"
    exit 17
    ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "container"), []byte(runtime), 0700); err != nil {
		t.Fatal(err)
	}

	api := &runtimeAPI{logDir: dir}
	server := httptest.NewServer(api.handler())
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const route = "/v1.44/containers/example"
	post := func(suffix string, status int) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+route+suffix, nil)
		if err != nil {
			t.Fatal(err)
		}
		if status == http.StatusSwitchingProtocols {
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "tcp")
		}
		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = response.Body.Close() })
		if response.StatusCode != status {
			t.Fatalf("%s: got %s, want %d", suffix, response.Status, status)
		}
		return response
	}

	attach := post("/attach?stream=1&stdout=1&stderr=1", http.StatusSwitchingProtocols)
	if attach.Header.Get("Upgrade") != "tcp" {
		t.Fatalf("attach headers = %v", attach.Header)
	}

	wait := post("/wait?condition=next-exit", http.StatusOK)
	post("/start", http.StatusNoContent)

	var outputs [3]bytes.Buffer
	for {
		var header [8]byte
		if _, err := io.ReadFull(attach.Body, header[:]); err != nil {
			if err != io.EOF {
				t.Fatal(err)
			}
			break
		}
		if header[0] != 1 && header[0] != 2 {
			t.Fatalf("invalid stream channel %d", header[0])
		}
		size := binary.BigEndian.Uint32(header[4:])
		if _, err := io.CopyN(&outputs[header[0]], attach.Body, int64(size)); err != nil {
			t.Fatal(err)
		}
	}
	if outputs[1].String() != "out\n" || outputs[2].String() != "err\n" {
		t.Fatalf("stdout = %q, stderr = %q", &outputs[1], &outputs[2])
	}

	var result struct{ StatusCode int }
	if err := json.NewDecoder(wait.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result.StatusCode != 17 {
		t.Fatalf("exit status = %d, want 17", result.StatusCode)
	}
}

func TestSeekLogTail(t *testing.T) {
	for _, test := range []struct {
		input, want string
		lines       int64
	}{
		{"a\nb\n", "b\n", 1},
		{"a\nb", "b", 1},
		{"a\nb", "", 0},
		{"a\nb", "a\nb", 3},
	} {
		file, err := os.CreateTemp(t.TempDir(), "log")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString(test.input); err != nil {
			file.Close()
			t.Fatal(err)
		}
		if err := seekLogTail(file, test.lines); err != nil {
			file.Close()
			t.Fatal(err)
		}

		got, err := io.ReadAll(file)
		file.Close()
		if err != nil || string(got) != test.want {
			t.Fatalf("tail %d of %q = %q, %v; want %q", test.lines, test.input, got, err, test.want)
		}
	}
}

func TestDisplayPullProgress(t *testing.T) {
	input := "{\"status\":\"Pulling\",\"update\":true}\n{\"status\":\"Pulled\"}\n"
	for _, test := range []struct {
		terminal bool
		want     string
	}{
		{true, "\r\x1b[2KPulling\r\x1b[2KPulled\n"},
		{false, "Pulling\nPulled\n"},
	} {
		var output bytes.Buffer
		if err := displayPullProgress(strings.NewReader(input), &output, test.terminal); err != nil {
			t.Fatal(err)
		}
		if output.String() != test.want {
			t.Fatalf("terminal %t: got %q, want %q", test.terminal, output.String(), test.want)
		}
	}
}

func TestPublishExposedPorts(t *testing.T) {
	var image appleImage
	data := []byte(`{"variants":[{"config":{"architecture":"arm64","os":"linux","config":{"ExposedPorts":{"5432/tcp":{},"8080/tcp":{}}}}}]}`)
	if err := json.Unmarshal(data, &image); err != nil {
		t.Fatal(err)
	}
	ports, err := image.exposedPorts("")
	if err != nil {
		t.Fatal(err)
	}

	var input createRequest
	input.Image = "postgres"
	input.HostConfig.PortBindings = map[string][]portBinding{"8080/tcp": {{HostPort: "18080"}}}
	input.HostConfig.Tmpfs = map[string]string{"/var/lib/postgresql/data": ""}
	input.publishExposedPorts(ports)
	if bindings := input.HostConfig.PortBindings["5432/tcp"]; len(bindings) != 1 || bindings[0].HostPort != "" {
		t.Fatalf("dynamic binding = %+v", bindings)
	}
	args, err := containerArgs(input, "db", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, "--tmpfs=/var/lib/postgresql/data") || !slices.Contains(args, "--publish=18080:8080/tcp") {
		t.Fatalf("args = %q", args)
	}
}
