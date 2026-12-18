// Copyright 2026 The Gemini For Kubernetes Development Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package domain

import (
	"regexp"
	"strings"
	"testing"
)

var dnsLabelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func TestRepoRefSlug(t *testing.T) {
	a := (RepoRef{Owner: "foo", Name: "bar-baz"}).Slug()
	b := (RepoRef{Owner: "foo-bar", Name: "baz"}).Slug()
	if a == b {
		t.Fatalf("expected distinct slugs for foo/bar-baz and foo-bar/baz, both = %q", a)
	}

	c := (RepoRef{Host: "ghe.example.com", Owner: "foo", Name: "bar-baz"}).Slug()
	if a == c {
		t.Fatalf("expected distinct slugs for different hosts, both = %q", a)
	}

	long := (RepoRef{Owner: strings.Repeat("org", 20), Name: strings.Repeat("repo", 20)}).Slug()
	symbols := (RepoRef{Owner: "___", Name: "..."}).Slug()

	for _, slug := range []string{a, b, c, long, symbols} {
		if len(slug) == 0 || len(slug) > 63 {
			t.Fatalf("slug %q length %d out of range [1, 63]", slug, len(slug))
		}
		if !dnsLabelRe.MatchString(slug) {
			t.Fatalf("slug %q is not DNS-label-safe", slug)
		}
	}
}
