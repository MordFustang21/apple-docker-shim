package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

type appleImage struct {
	Configuration struct {
		CreationDate time.Time
		Name         string
		Descriptor   struct{ Digest string }
	}
	Variants []struct {
		Digest string
		Size   int64
		Config struct {
			Architecture, OS, Created string
			Config                    json.RawMessage
			RootFS                    struct {
				Type   string
				Layers []string `json:"diff_ids"`
			}
		}
	}
}

func (image appleImage) exposedPorts(platform string) (map[string]json.RawMessage, error) {
	if platform == "" {
		platform = "linux/arm64"
	}
	osName, arch, _ := strings.Cut(platform, "/")
	arch, _, _ = strings.Cut(arch, "/")
	for _, variant := range image.Variants {
		if variant.Config.OS != osName || variant.Config.Architecture != arch {
			continue
		}
		var config struct {
			ExposedPorts map[string]json.RawMessage
		}
		if len(variant.Config.Config) != 0 {
			if err := json.Unmarshal(variant.Config.Config, &config); err != nil {
				return nil, fmt.Errorf("decode image config: %w", err)
			}
		}
		if config.ExposedPorts == nil && variant.Digest != "" {
			root := os.Getenv("APPLE_CONTAINER_APP_ROOT")
			if root == "" {
				home, err := os.UserHomeDir()
				if err != nil {
					return nil, err
				}
				root = filepath.Join(home, "Library", "Application Support", "com.apple.container")
			}

			var manifest struct {
				Config struct{ Digest string }
			}
			if err := decodeImageBlob(root, variant.Digest, &manifest); err != nil {
				return nil, fmt.Errorf("read image manifest for exposed ports: %w", err)
			}
			if err := decodeImageBlob(root, manifest.Config.Digest, &struct {
				Config any
			}{Config: &config}); err != nil {
				return nil, fmt.Errorf("read image config for exposed ports: %w", err)
			}
		}
		return config.ExposedPorts, nil
	}
	return nil, fmt.Errorf("image has no config for platform %q", platform)
}

func decodeImageBlob(root, digest string, target any) error {
	value, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(value) != 64 {
		return fmt.Errorf("invalid image digest %q", digest)
	}
	if _, err := hex.DecodeString(value); err != nil {
		return fmt.Errorf("invalid image digest %q", digest)
	}

	file, err := os.Open(filepath.Join(root, "content", "blobs", "sha256", value))
	if err != nil {
		return err
	}
	defer file.Close()
	return json.NewDecoder(io.LimitReader(file, 16<<20)).Decode(target)
}

func imageReference(name, tag string) string {
	if tag != "" && !strings.Contains(name, "@") {
		if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
			name = name[:i]
		}
		name += ":" + tag
	}
	return name
}

func referenceMatches(pattern, name string) bool {
	short := strings.TrimPrefix(name, "docker.io/")
	for _, candidate := range []string{name, short, strings.TrimPrefix(short, "library/")} {
		match, _ := path.Match(pattern, candidate)
		if match || strings.HasPrefix(candidate, pattern+":") {
			return true
		}
	}
	return false
}

func listImages(w http.ResponseWriter, r *http.Request) {
	var filters map[string][]string
	if raw := r.URL.Query().Get("filters"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &filters); err != nil {
			apiError(w, http.StatusBadRequest, err)
			return
		}
	}

	images, err := runtimeList[appleImage](r.Context(), "image", "list", "--format", "json")
	if err != nil {
		runtimeError(w, err)
		return
	}

	result := []map[string]any{}
	byDigest := map[string]int{}
	for _, image := range images {
		name := image.Configuration.Name
		match := len(filters["reference"]) == 0
		for _, pattern := range filters["reference"] {
			match = match || referenceMatches(pattern, name)
		}
		if !match {
			continue
		}

		id := image.Configuration.Descriptor.Digest
		if index, ok := byDigest[id]; ok {
			result[index]["RepoTags"] = append(result[index]["RepoTags"].([]string), name)
			continue
		}

		var size int64
		for _, variant := range image.Variants {
			if variant.Config.Architecture == "arm64" {
				size = variant.Size
				break
			}
		}
		byDigest[id] = len(result)
		result = append(result, map[string]any{
			"Id": id, "RepoTags": []string{name}, "Size": size,
			"Created": image.Configuration.CreationDate.Unix(),
		})
	}
	writeJSON(w, http.StatusOK, result)
}

func inspectImageRoute(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutSuffix(r.PathValue("name"), "/json")
	if !ok || name == "" {
		logUnsupported(r)
		apiError(w, http.StatusNotImplemented, errors.New("API operation is not implemented"))
		return
	}

	images, err := runtimeList[appleImage](r.Context(), "image", "inspect", "--", name)
	if err != nil {
		runtimeError(w, err)
		return
	}
	if len(images) == 0 {
		apiError(w, http.StatusNotFound, fmt.Errorf("image %q not found", name))
		return
	}

	image := images[0]
	result := map[string]any{
		"Id":       image.Configuration.Descriptor.Digest,
		"RepoTags": []string{image.Configuration.Name},
		"Created":  image.Configuration.CreationDate,
	}
	for _, variant := range image.Variants {
		if variant.Config.Architecture == "unknown" {
			continue
		}
		result["Size"] = variant.Size
		result["Os"] = variant.Config.OS
		result["Architecture"] = variant.Config.Architecture
		result["Config"] = variant.Config.Config
		result["RootFS"] = variant.Config.RootFS
		if variant.Config.Architecture == "arm64" {
			break
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func pullImage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if query.Get("fromImage") == "" {
		apiError(w, http.StatusBadRequest, errors.New("fromImage is required"))
		return
	}

	name := imageReference(query.Get("fromImage"), query.Get("tag"))
	w.Header().Set("Content-Type", "application/json")
	progress := pullProgress{
		stream:   json.NewEncoder(w),
		response: http.NewResponseController(w),
	}
	if err := progress.emit("Pulling "+name, false); err != nil {
		return
	}

	cmd := runtimeCommand(r.Context(), "image", "pull", "--", name)
	// os/exec serializes writes when both outputs use the same writer.
	cmd.Stdout, cmd.Stderr = &progress, &progress
	err := cmd.Run()
	if progress.pending.Len() > 0 {
		_ = progress.emit(progress.pending.String(), true)
	}

	if err != nil {
		message := err.Error()
		if progress.last != "" {
			message = progress.last + ": " + message
		}
		_ = progress.stream.Encode(map[string]any{"error": message, "errorDetail": map[string]string{"message": message}})
		return
	}
	_ = progress.emit("Pulled "+name, false)
}

type pullProgress struct {
	stream   *json.Encoder
	response *http.ResponseController
	pending  bytes.Buffer
	last     string
}

func (p *pullProgress) emit(line string, update bool) error {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}

	p.last = line
	if err := p.stream.Encode(struct {
		Status string `json:"status"`
		Update bool   `json:"update,omitempty"`
	}{line, update}); err != nil {
		return err
	}
	return p.response.Flush()
}

func (p *pullProgress) Write(data []byte) (int, error) {
	size := len(data)
	for len(data) > 0 {
		end := bytes.IndexAny(data, "\r\n")
		if end < 0 {
			_, _ = p.pending.Write(data)
			break
		}

		_, _ = p.pending.Write(data[:end])
		if err := p.emit(p.pending.String(), true); err != nil {
			return size - len(data) + end, err
		}
		p.pending.Reset()
		data = data[end+1:]
	}
	return size, nil
}
