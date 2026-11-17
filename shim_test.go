package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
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

func TestPullProgress(t *testing.T) {
	res := httptest.NewRecorder()
	progress := pullProgress{
		stream:   json.NewEncoder(res),
		response: http.NewResponseController(res),
	}
	for _, chunk := range []string{"Fetching ", "10%\rFetching 20%\r\n", "Unpacking\n"} {
		if _, err := progress.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}

	want := "{\"status\":\"Fetching 10%\",\"update\":true}\n{\"status\":\"Fetching 20%\",\"update\":true}\n{\"status\":\"Unpacking\",\"update\":true}\n"
	if res.Body.String() != want || !res.Flushed {
		t.Fatalf("progress = %q, flushed = %v", res.Body.String(), res.Flushed)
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
