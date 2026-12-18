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

// Package prompts renders agent turn prompts and escapes/fences untrusted
// forge text to mitigate prompt injection.
package prompts

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"
)

// isEscapedRune reports whether r is an ASCII/Unicode control character,
// Unicode format character (including bidi overrides and zero-width marks),
// or Unicode line/paragraph separator.
func isEscapedRune(r rune) bool {
	return unicode.IsControl(r) ||
		unicode.Is(unicode.Cf, r) ||
		r == '\u2028' ||
		r == '\u2029'
}

func escape(s string, allowNewlineTab bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if allowNewlineTab && (r == '\n' || r == '\t') {
			b.WriteRune(r)
			continue
		}
		if isEscapedRune(r) {
			fmt.Fprintf(&b, "<U+%04X>", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Field sanitizes a single-line untrusted forge field (such as a title, label,
// or username) by escaping all ASCII and Unicode control/format characters as
// <U+XXXX>.
func Field(s string) string {
	return escape(s, false)
}

// Block sanitizes a multi-line untrusted forge text block (normalizing CRLF to
// LF, then escaping all ASCII and Unicode control/format characters except '\n'
// and '\t' as <U+XXXX>) and wraps it in delimiters carrying a random 16-hex
// suffix.
func Block(label, s string) string {
	safeLabel := Field(label)
	safeBody := escape(strings.ReplaceAll(s, "\r\n", "\n"), true)

	var tag string
	var raw [8]byte
	for {
		if _, err := rand.Read(raw[:]); err != nil {
			panic(fmt.Sprintf("prompts: crypto/rand failed: %v", err))
		}
		tag = "UNTRUSTED_DATA_" + hex.EncodeToString(raw[:])
		if !strings.Contains(safeBody, tag) && !strings.Contains(safeLabel, tag) {
			break
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "<<<%s label=%q>>>\n", tag, safeLabel)
	if safeBody != "" {
		b.WriteString(safeBody)
		if !strings.HasSuffix(safeBody, "\n") {
			b.WriteByte('\n')
		}
	}
	fmt.Fprintf(&b, "<<</%s label=%q>>>", tag, safeLabel)
	return b.String()
}
