package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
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
	stream := json.NewEncoder(w)
	_ = stream.Encode(map[string]string{"status": "Pulling " + name})
	_ = http.NewResponseController(w).Flush()

	if _, err := runtimeOutput(r.Context(), "image", "pull", "--", name); err != nil {
		_ = stream.Encode(map[string]any{"error": err.Error(), "errorDetail": map[string]string{"message": err.Error()}})
		return
	}
	_ = stream.Encode(map[string]string{"status": "Pulled " + name})
}
