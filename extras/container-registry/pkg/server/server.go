/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/gke-labs/gemini-for-kubernetes-development/extras/container-registry/pkg/blobstore"
	"github.com/google/uuid"
)

type Server struct {
	blobs     *blobstore.BlobStore
	root      string
	uploads   map[string]string // uuid -> tempFilePath
	uploadsMu sync.Mutex
}

func NewServer(root string) (*Server, error) {
	bs, err := blobstore.NewBlobStore(filepath.Join(root, "blobs"))
	if err != nil {
		return nil, err
	}
	return &Server{
		blobs:   bs,
		root:    root,
		uploads: make(map[string]string),
	}, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/", s.handleV2)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.Path)
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) handleV2(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v2/")
	if path == "" {
		w.WriteHeader(http.StatusOK)
		return
	}

	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}

	// name is everything until "blobs" or "manifests", or before the
	// "tags/list" that ends the path
	var name string
	var resource string
	if repo, ok := strings.CutSuffix(path, "/tags/list"); ok {
		name, resource = repo, "tags/list"
	} else {
		for i, part := range parts {
			if part == "blobs" || part == "manifests" {
				name = strings.Join(parts[:i], "/")
				resource = strings.Join(parts[i:], "/")
				break
			}
		}
	}

	if name == "" {
		http.NotFound(w, r)
		return
	}

	// Reject repository names that could escape the storage root.
	if !filepath.IsLocal(name) {
		http.Error(w, "invalid repository name", http.StatusBadRequest)
		return
	}

	if strings.HasPrefix(resource, "blobs/uploads") {
		s.handleBlobUpload(name, w, r)
		return
	}

	if strings.HasPrefix(resource, "blobs/") {
		s.handleBlob(name, w, r)
		return
	}

	if strings.HasPrefix(resource, "manifests/") {
		s.handleManifest(name, w, r)
		return
	}

	if resource == "tags/list" {
		s.handleTags(name, w, r)
		return
	}

	http.NotFound(w, r)
}

// handleTags lists the repository's tags in lexical order, as the OCI
// distribution spec describes: at most ?n= of them, those after ?last=, and
// a Link header to the next page when n left some out.
func (s *Server) handleTags(name string, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	query := r.URL.Query()
	n := -1
	if v := query.Get("n"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 0 {
			http.Error(w, "invalid n: want a non-negative integer", http.StatusBadRequest)
			return
		}
	}
	last := query.Get("last")

	manifestDir := filepath.Join(s.root, "manifests", name)
	entries, err := os.ReadDir(manifestDir)
	if err != nil {
		if os.IsNotExist(err) {
			http.NotFound(w, r)
		} else {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	// os.ReadDir sorts by name, so the tags come out in lexical order.
	tags := []string{}
	for _, entry := range entries {
		// Basic heuristic: if it doesn't look like a digest, it's a tag
		if entry.IsDir() || strings.HasPrefix(entry.Name(), "sha256:") {
			continue
		}
		if entry.Name() > last {
			tags = append(tags, entry.Name())
		}
	}

	if n >= 0 && len(tags) > n {
		tags = tags[:n]
		if n > 0 {
			next := url.Values{"n": {strconv.Itoa(n)}, "last": {tags[n-1]}}
			w.Header().Set("Link", fmt.Sprintf("</v2/%s/tags/list?%s>; rel=\"next\"", name, next.Encode()))
		}
	}

	resp := struct {
		Name string   `json:"name"`
		Tags []string `json:"tags"`
	}{
		Name: name,
		Tags: tags,
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("failed to write tag list: %v", err)
	}
}

func (s *Server) handleBlobUpload(name string, w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v2/"+name+"/blobs/uploads/"), "/")

	switch r.Method {
	case http.MethodPost:
		// Start upload
		id := uuid.New().String()
		tmpFile, err := os.CreateTemp("", "reg-upload-*")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		tmpFile.Close()

		s.uploadsMu.Lock()
		s.uploads[id] = tmpFile.Name()
		s.uploadsMu.Unlock()

		w.Header().Set("Location", "/v2/"+name+"/blobs/uploads/"+id)
		w.Header().Set("Range", "0-0")
		w.WriteHeader(http.StatusAccepted)

	case http.MethodPatch:
		// Upload chunk
		if len(parts) < 1 {
			http.NotFound(w, r)
			return
		}
		id := parts[0]
		s.uploadsMu.Lock()
		tmpPath, ok := s.uploads[id]
		s.uploadsMu.Unlock()

		if !ok {
			http.NotFound(w, r)
			return
		}

		f, err := os.OpenFile(tmpPath, os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer f.Close()

		if _, err := io.Copy(f, r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		fi, _ := f.Stat()
		w.Header().Set("Location", "/v2/"+name+"/blobs/uploads/"+id)
		w.Header().Set("Range", fmt.Sprintf("0-%d", fi.Size()-1))
		w.WriteHeader(http.StatusAccepted)

	case http.MethodPut:
		// Finish upload
		if len(parts) < 1 {
			http.NotFound(w, r)
			return
		}
		id := parts[0]
		digest := r.URL.Query().Get("digest")
		if digest == "" {
			http.Error(w, "missing digest", http.StatusBadRequest)
			return
		}

		s.uploadsMu.Lock()
		tmpPath, ok := s.uploads[id]
		delete(s.uploads, id)
		s.uploadsMu.Unlock()

		if !ok {
			http.NotFound(w, r)
			return
		}

		f, err := os.Open(tmpPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer f.Close()
		defer os.Remove(tmpPath)

		actualDigest, _, err := s.blobs.Put(f)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if actualDigest != digest {
			http.Error(w, fmt.Sprintf("digest mismatch: expected %s, got %s", digest, actualDigest), http.StatusBadRequest)
			return
		}

		w.Header().Set("Location", "/v2/"+name+"/blobs/"+digest)
		w.Header().Set("Docker-Content-Digest", digest)
		w.WriteHeader(http.StatusCreated)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleBlob(name string, w http.ResponseWriter, r *http.Request) {
	digest := strings.TrimPrefix(r.URL.Path, "/v2/"+name+"/blobs/")

	if !filepath.IsLocal(digest) {
		http.Error(w, "invalid digest", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		exists, err := s.blobs.Exists(digest)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !exists {
			http.NotFound(w, r)
			return
		}

		fi, err := s.blobs.Stat(digest)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Length", fmt.Sprintf("%d", fi.Size()))
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Content-Type", "application/octet-stream")

		if r.Method == http.MethodGet {
			f, err := s.blobs.Get(digest)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			defer f.Close()
			if _, err := io.Copy(w, f); err != nil {
				log.Printf("failed to copy blob to response: %v", err)
			}
		} else {
			w.WriteHeader(http.StatusOK)
		}

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleManifest(name string, w http.ResponseWriter, r *http.Request) {
	reference := strings.TrimPrefix(r.URL.Path, "/v2/"+name+"/manifests/")

	if !filepath.IsLocal(name) || !filepath.IsLocal(reference) {
		http.Error(w, "invalid name or reference", http.StatusBadRequest)
		return
	}

	manifestPath := filepath.Join(s.root, "manifests", name, reference)

	switch r.Method {
	case http.MethodPut:
		if err := os.MkdirAll(filepath.Dir(manifestPath), 0755); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if err := os.WriteFile(manifestPath, data, 0644); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// Calculate digest
		hash := sha256.New()
		hash.Write(data)
		digest := "sha256:" + hex.EncodeToString(hash.Sum(nil))

		// Also store by digest
		digestPath := filepath.Join(s.root, "manifests", name, digest)
		if err := os.WriteFile(digestPath, data, 0644); err != nil {
			log.Printf("Failed to store manifest by digest: %v", err)
		}

		w.Header().Set("Docker-Content-Digest", digest)
		w.WriteHeader(http.StatusCreated)

	case http.MethodGet, http.MethodHead:
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			if os.IsNotExist(err) {
				http.NotFound(w, r)
			} else {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}

		// Try to detect content type from manifest data
		var manifest struct {
			MediaType string `json:"mediaType"`
		}
		json.Unmarshal(data, &manifest)
		if manifest.MediaType != "" {
			w.Header().Set("Content-Type", manifest.MediaType)
		} else {
			// fallback
			w.Header().Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
		}

		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))

		if r.Method == http.MethodGet {
			w.Write(data)
		} else {
			w.WriteHeader(http.StatusOK)
		}

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}
