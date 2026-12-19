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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestTagsList(t *testing.T) {
	s, err := NewServer(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		return rr
	}

	manifest := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(manifest)))
	for _, ref := range []string{
		"test-repo/manifests/v2",
		"test-repo/manifests/latest",
		"test-repo/manifests/v1",
		// A repository nested under test-repo: its tags are not test-repo's.
		"test-repo/nested/manifests/v9",
		// Pushed by digest only: a digest, not a tag.
		"untagged/manifests/" + digest,
	} {
		if rr := do(http.MethodPut, "/v2/"+ref, manifest); rr.Code != http.StatusCreated {
			t.Fatalf("PUT %s: status = %d, want %d", ref, rr.Code, http.StatusCreated)
		}
	}

	for _, tc := range []struct {
		target   string
		wantName string
		wantTags []string
		wantLink string
	}{
		{target: "/v2/test-repo/tags/list", wantName: "test-repo", wantTags: []string{"latest", "v1", "v2"}},
		{target: "/v2/test-repo/nested/tags/list", wantName: "test-repo/nested", wantTags: []string{"v9"}},
		{target: "/v2/untagged/tags/list", wantName: "untagged", wantTags: []string{}},
		// Paginated: n tags at most, after last, a Link to the rest.
		{target: "/v2/test-repo/tags/list?n=2", wantName: "test-repo", wantTags: []string{"latest", "v1"},
			wantLink: `</v2/test-repo/tags/list?last=v1&n=2>; rel="next"`},
		{target: "/v2/test-repo/tags/list?n=2&last=v1", wantName: "test-repo", wantTags: []string{"v2"}},
		{target: "/v2/test-repo/tags/list?n=3", wantName: "test-repo", wantTags: []string{"latest", "v1", "v2"}},
		{target: "/v2/test-repo/tags/list?last=latest", wantName: "test-repo", wantTags: []string{"v1", "v2"}},
		{target: "/v2/test-repo/tags/list?last=v2", wantName: "test-repo", wantTags: []string{}},
		{target: "/v2/test-repo/tags/list?n=0", wantName: "test-repo", wantTags: []string{}},
	} {
		rr := do(http.MethodGet, tc.target, "")
		if rr.Code != http.StatusOK {
			t.Errorf("GET %s: status = %d, want %d (body: %q)", tc.target, rr.Code, http.StatusOK, rr.Body.String())
			continue
		}
		if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("GET %s: Content-Type = %q, want application/json", tc.target, ct)
		}
		var got struct {
			Name string    `json:"name"`
			Tags *[]string `json:"tags"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Errorf("GET %s: decoding %q: %v", tc.target, rr.Body.String(), err)
			continue
		}
		if got.Name != tc.wantName {
			t.Errorf("GET %s: name = %q, want %q", tc.target, got.Name, tc.wantName)
		}
		if got.Tags == nil {
			t.Errorf("GET %s: tags = null, want %q", tc.target, tc.wantTags)
		} else if !slices.Equal(*got.Tags, tc.wantTags) {
			t.Errorf("GET %s: tags = %q, want %q", tc.target, *got.Tags, tc.wantTags)
		}
		if link := rr.Header().Get("Link"); link != tc.wantLink {
			t.Errorf("GET %s: Link = %q, want %q", tc.target, link, tc.wantLink)
		}
	}

	for _, tc := range []struct {
		method string
		target string
		want   int
	}{
		{method: http.MethodGet, target: "/v2/no-such-repo/tags/list", want: http.StatusNotFound},
		{method: http.MethodGet, target: "/v2/test-repo/tags/list?n=-1", want: http.StatusBadRequest},
		{method: http.MethodGet, target: "/v2/test-repo/tags/list?n=two", want: http.StatusBadRequest},
		{method: http.MethodGet, target: "/v2/..%2Fescaped/tags/list", want: http.StatusBadRequest},
		{method: http.MethodHead, target: "/v2/test-repo/tags/list", want: http.StatusOK},
		// No tag holds a "/": this is a tag list, which can't be written.
		{method: http.MethodPut, target: "/v2/test-repo/manifests/tags/list", want: http.StatusMethodNotAllowed},
		{method: http.MethodDelete, target: "/v2/test-repo/tags/list", want: http.StatusMethodNotAllowed},
	} {
		if rr := do(tc.method, tc.target, ""); rr.Code != tc.want {
			t.Errorf("%s %s: status = %d, want %d", tc.method, tc.target, rr.Code, tc.want)
		}
	}
}
