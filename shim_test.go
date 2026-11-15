package main

import (
	"bytes"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"slices"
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
