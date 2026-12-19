package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

type originalPolicy int

const (
	privateOriginal originalPolicy = iota
	sharedOriginal
	freshPrivateOriginal
	presignTTL   = 24 * time.Hour
	presignReuse = 12 * time.Hour
	shareTTL     = 5 * time.Minute
)

// originalKey identifies a reusable private address; mime is the type it
// promises, which signOriginal fills in.
type originalKey struct {
	rel, version, versionID, method, mime string
}

type presignedLink struct {
	url     string
	created time.Time
}

func (s *sourceSet) originalSource(key string) (*s3PhotoSource, string, error) {
	resolved, rel, err := s.resolve(key)
	if err != nil {
		return nil, "", err
	}
	if failed, ok := resolved.(brokenSource); ok {
		return nil, "", failed.err
	}
	src, ok := resolved.(*s3PhotoSource)
	if !ok {
		return nil, "", errSourceNotConfigured
	}
	return src, rel, nil
}

func (s *sourceSet) stillSource(key string, want *s3PhotoSource) bool {
	current, _, err := s.originalSource(key)
	return err == nil && current == want
}

func storageScope(c s3Config) string {
	values := []string{storageSourceID(c.ID), c.Endpoint, c.Bucket, c.Prefix}
	sum := sha256.Sum256([]byte(strings.Join(values, "\x00")))
	return hex.EncodeToString(sum[:])
}

// previousStorageScope is how releases before v1.0 named the same storage.
// Migration and rollback translate between the two; any other value makes
// the release that reads it end the share on its next visit.
func previousStorageScope(c s3Config) string {
	sum := sha256.Sum256([]byte(storageSourceID(c.ID) + ":" + c.Endpoint + ":" + c.Bucket + ":" + c.Prefix))
	return hex.EncodeToString(sum[:])
}

func imageExtension(kind string) string {
	switch kind {
	case "image/jpeg":
		return "jpg"
	case "image/png", "image/webp", "image/gif":
		return strings.TrimPrefix(kind, "image/")
	}
	return ""
}

func mimeForImageName(name string) string {
	extension := strings.ToLower(path.Ext(name))
	if extension == ".jpg" {
		extension = ".jpeg"
	}
	return imageMIME(strings.TrimPrefix(extension, "."))
}

func (s *s3PhotoSource) signOriginal(ctx context.Context, object originalKey, mime string, policy originalPolicy) (string, error) {
	if object.method != http.MethodGet && object.method != http.MethodHead {
		return "", errors.New("unsupported original method")
	}
	key, err := s.objectKey(object.rel)
	if err != nil {
		return "", err
	}
	presigner, err := s.publicClient(ctx)
	if err != nil {
		return "", err
	}
	ttl := shareTTL
	params := url.Values{"response-cache-control": {"no-store"}, "response-content-disposition": {"inline"}}
	if object.versionID != "" {
		params.Set("versionId", object.versionID)
	}
	// Until the real format is recorded the file name is only a guess, so
	// neither the browser nor this process keeps the address.
	guessed := imageExtension(mime) == ""
	if guessed {
		mime = mimeForImageName(object.rel)
	}
	if mime != "" {
		params.Set("response-content-type", mime)
	}
	object.mime = mime

	if policy == sharedOriginal || guessed {
		u, err := presigner.Presign(ctx, object.method, s.cfg.Bucket, key, ttl, params)
		if err != nil {
			return "", err
		}
		return u.String(), nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if link, ok := s.links[object]; policy == privateOriginal && ok && now.Sub(link.created) < presignReuse {
		return link.url, nil
	}
	params.Set("response-cache-control", fmt.Sprintf("private, max-age=%d, immutable", int(presignReuse/time.Second)))
	ttl = presignTTL
	u, err := presigner.Presign(ctx, object.method, s.cfg.Bucket, key, ttl, params)
	if err != nil {
		return "", err
	}
	if s.links == nil {
		s.links = make(map[originalKey]presignedLink)
	}
	if len(s.links) >= 4096 {
		for k, link := range s.links {
			if now.Sub(link.created) >= presignReuse {
				delete(s.links, k)
			}
		}
		for k := range s.links {
			if len(s.links) < 4096 {
				break
			}
			delete(s.links, k)
		}
	}
	s.links[object] = presignedLink{url: u.String(), created: now}
	return u.String(), nil
}

func (s *s3PhotoSource) matchesIndexedKey(p photo, rel string) bool {
	key, err := s.objectKey(rel)
	return err == nil && (p.StorageID == 0 || (p.StorageID == s.cfg.ID && p.ObjectKey == key))
}
