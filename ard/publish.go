package ard

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

func NewManifestHandler(manifest Manifest) (http.Handler, error) {
	return NewManifestHandlerWithContext(context.Background(), manifest, ContextProcessor{})
}

func NewManifestHandlerWithContext(ctx context.Context, manifest Manifest, processor ContextProcessor) (http.Handler, error) {
	for _, entry := range manifest.Entries {
		if _, err := processor.Validate(ctx, entry); err != nil {
			return nil, err
		}
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	etag := fmt.Sprintf(`"%x"`, sha256.Sum256(data))
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			writer.Header().Set("Allow", "GET, HEAD")
			http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("ETag", etag)
		writer.Header().Set("Cache-Control", "public, max-age=300")
		if matchesIfNoneMatch(request.Header.Values("If-None-Match"), etag) {
			writer.WriteHeader(http.StatusNotModified)
			return
		}
		if request.Method == http.MethodGet {
			_, _ = writer.Write(data)
		}
	}), nil
}

// matchesIfNoneMatch implements RFC 9110 weak comparison for If-None-Match,
// supporting wildcard "*", weak tags (W/"..."), multiple headers, and comma lists.
func matchesIfNoneMatch(headerValues []string, etag string) bool {
	target := strings.TrimPrefix(etag, "W/")
	for _, raw := range headerValues {
		rest := strings.TrimSpace(raw)
		for rest != "" {
			if rest == "*" {
				return true
			}
			var token string
			if strings.HasPrefix(rest, "W/\"") || strings.HasPrefix(rest, "\"") {
				start := 0
				if strings.HasPrefix(rest, "W/") {
					start = 2
				}
				end := strings.IndexByte(rest[start+1:], '"')
				if end < 0 {
					break
				}
				end = start + 1 + end + 1
				token = rest[:end]
				rest = strings.TrimSpace(rest[end:])
				if strings.HasPrefix(rest, ",") {
					rest = strings.TrimSpace(rest[1:])
				} else if rest != "" {
					break
				}
			} else {
				var found bool
				token, rest, found = strings.Cut(rest, ",")
				token = strings.TrimSpace(token)
				if found {
					rest = strings.TrimSpace(rest)
				} else {
					rest = ""
				}
			}
			if token == "*" || strings.TrimPrefix(token, "W/") == target {
				return true
			}
		}
	}
	return false
}
