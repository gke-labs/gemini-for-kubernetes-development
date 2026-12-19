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
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestV2Base(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "registry-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	s, err := NewServer(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest("GET", "/v2/", nil)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v", status, http.StatusOK)
	}

	if version := rr.Header().Get("Docker-Distribution-API-Version"); version != "registry/2.0" {
		t.Errorf("handler returned wrong version: got %v want %v", version, "registry/2.0")
	}
}

func TestBlobUpload(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "registry-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	s, err := NewServer(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	name := "test-repo"

	// 1. Initiate upload
	req, _ := http.NewRequest("POST", "/v2/"+name+"/blobs/uploads/", nil)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusAccepted {
		t.Fatalf("Expected 202, got %v", status)
	}
	location := rr.Header().Get("Location")
	if location == "" {
		t.Fatal("Expected Location header")
	}

	// 2. Upload data
	data := []byte("hello world")
	req, _ = http.NewRequest("PATCH", location, bytes.NewReader(data))
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusAccepted {
		t.Fatalf("Expected 202, got %v", status)
	}

	// 3. Finish upload
	digest := "sha256:b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"
	req, _ = http.NewRequest("PUT", location+"?digest="+digest, nil)
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusCreated {
		t.Fatalf("Expected 201, got %v", status)
	}

	// 4. Verify blob
	req, _ = http.NewRequest("GET", "/v2/"+name+"/blobs/"+digest, nil)
	rr = httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusOK {
		t.Fatalf("Expected 200, got %v", status)
	}
	if !bytes.Equal(rr.Body.Bytes(), data) {
		t.Errorf("Expected %s, got %s", data, rr.Body.Bytes())
	}
}

// TestBlobUploadModes pushes the same blob each way the OCI distribution
// spec allows an upload to be closed: the PUT may carry the last chunk, or
// the whole blob (a monolithic upload, as containerd, BuildKit and ORAS
// push).
func TestBlobUploadModes(t *testing.T) {
	data := []byte("hello world")
	digest := "sha256:b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"

	tests := []struct {
		name    string
		patches [][]byte
		put     []byte
	}{
		{name: "chunked, empty PUT", patches: [][]byte{data[:5], data[5:]}},
		{name: "monolithic PUT", put: data},
		{name: "last chunk in PUT", patches: [][]byte{data[:5]}, put: data[5:]},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewServer(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}

			rr := serve(s, http.MethodPost, "/v2/test-repo/blobs/uploads/", nil)
			if rr.Code != http.StatusAccepted {
				t.Fatalf("POST: status = %d, want %d", rr.Code, http.StatusAccepted)
			}
			location := rr.Header().Get("Location")

			for i, chunk := range tc.patches {
				rr = serve(s, http.MethodPatch, location, chunk)
				if rr.Code != http.StatusAccepted {
					t.Fatalf("PATCH %d: status = %d, want %d", i, rr.Code, http.StatusAccepted)
				}
			}

			rr = serve(s, http.MethodPut, location+"?digest="+digest, tc.put)
			if rr.Code != http.StatusCreated {
				t.Fatalf("PUT: status = %d, want %d (body: %q)", rr.Code, http.StatusCreated, rr.Body.String())
			}
			if got := rr.Header().Get("Docker-Content-Digest"); got != digest {
				t.Errorf("PUT: Docker-Content-Digest = %q, want %q", got, digest)
			}

			rr = serve(s, http.MethodGet, "/v2/test-repo/blobs/"+digest, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("GET: status = %d, want %d", rr.Code, http.StatusOK)
			}
			if !bytes.Equal(rr.Body.Bytes(), data) {
				t.Errorf("GET: body = %q, want %q", rr.Body.Bytes(), data)
			}
		})
	}
}

func TestBlobUploadDigestMismatch(t *testing.T) {
	s, err := NewServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The digest of "hello world", for a body that is not.
	digest := "sha256:b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"

	rr := serve(s, http.MethodPost, "/v2/test-repo/blobs/uploads/", nil)
	location := rr.Header().Get("Location")

	rr = serve(s, http.MethodPut, location+"?digest="+digest, []byte("goodbye world"))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("PUT: status = %d, want %d", rr.Code, http.StatusBadRequest)
	}

	rr = serve(s, http.MethodHead, "/v2/test-repo/blobs/"+digest, nil)
	if rr.Code != http.StatusNotFound {
		t.Errorf("HEAD: status = %d, want %d", rr.Code, http.StatusNotFound)
	}

	// The upload is over: a retry has to start a new one.
	rr = serve(s, http.MethodPut, location+"?digest="+digest, []byte("hello world"))
	if rr.Code != http.StatusNotFound {
		t.Errorf("PUT again: status = %d, want %d", rr.Code, http.StatusNotFound)
	}
}

// serve sends one request to s and returns what it answered.
func serve(s *Server, method, target string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr
}

func TestPathTraversalRejected(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "registry-traversal-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	s, err := NewServer(tmpDir)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		method string
		path   string
		body   []byte
	}{
		{
			name:   "manifest PUT traversal in reference",
			method: http.MethodPut,
			path:   "/v2/x/manifests/..%2F..%2Fescaped-manifest",
			body:   []byte(`{"schemaVersion":2}`),
		},
		{
			name:   "manifest GET traversal in reference",
			method: http.MethodGet,
			path:   "/v2/x/manifests/..%2F..%2Fescaped-manifest",
		},
		{
			name:   "blob GET traversal in digest",
			method: http.MethodGet,
			path:   "/v2/x/blobs/..%2F..%2Fescaped-blob",
		},
		{
			name:   "traversal in repo name",
			method: http.MethodGet,
			path:   "/v2/..%2Fescaped-repo/manifests/latest",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Errorf("%s %s: status = %d, want %d (body: %q)", tc.method, tc.path, rr.Code, http.StatusBadRequest, rr.Body.String())
			}
		})
	}
}
