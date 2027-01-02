package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/itsmunim/kheya/internal/config"
	"github.com/itsmunim/kheya/internal/storage"
)

const (
	releaseManifestKey         = ".kheya/_manifest.json"
	maxReleaseManifestBytes    = 64 << 10
	maxReleaseLocationLength   = 1024
	defaultReleaseManifestTTL  = time.Second
	reservedSiteMetadataPrefix = "/.kheya"
	releaseManifestVersion     = 1
)

type releaseManifest struct {
	Version           int      `json:"version"`
	Location          string   `json:"location"`
	PreviousLocations []string `json:"previousLocations,omitempty"`
}

type releaseKey struct {
	siteID string
	bucket string
	prefix string
}

type releaseState struct {
	mu       sync.Mutex
	hasValue bool
	location string
	expires  time.Time
	inflight *releaseCall
}

type releaseCall struct {
	done     chan struct{}
	location string
	err      error
}

func (s *Server) releaseState(site *config.Site) *releaseState {
	key := releaseKey{siteID: site.ID, bucket: site.Bucket, prefix: site.Prefix}
	s.releasesMu.Lock()
	defer s.releasesMu.Unlock()
	if state := s.releases[key]; state != nil {
		return state
	}
	state := &releaseState{}
	s.releases[key] = state
	return state
}

func (s *Server) releaseRoot(ctx context.Context, site *config.Site) (string, error) {
	state := s.releaseState(site)
	for {
		now := time.Now()
		state.mu.Lock()
		if state.hasValue && now.Before(state.expires) {
			location := state.location
			state.mu.Unlock()
			return location, nil
		}
		if state.inflight == nil {
			call := &releaseCall{done: make(chan struct{})}
			state.inflight = call
			state.mu.Unlock()

			location, err := s.fetchReleaseRoot(ctx, site)

			state.mu.Lock()
			call.location = location
			call.err = err
			if err == nil {
				state.hasValue = true
				state.location = location
				state.expires = time.Now().Add(s.releaseTTL)
			} else if state.hasValue {
				s.logger.Warn(
					"release manifest refresh failed; using last known location",
					"site", site.ID,
					"location", state.location,
					"error", err.Error(),
				)
				call.location = state.location
				call.err = nil
				state.expires = time.Now().Add(s.releaseTTL)
			}
			state.inflight = nil
			close(call.done)
			state.mu.Unlock()
			return call.location, call.err
		}
		call := state.inflight
		state.mu.Unlock()

		select {
		case <-call.done:
			state.mu.Lock()
			location, err := call.location, call.err
			state.mu.Unlock()
			return location, err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func (s *Server) fetchReleaseRoot(ctx context.Context, site *config.Site) (string, error) {
	key := objectKey(site, releaseManifestKey)
	obj, err := s.callStore(ctx, site, key, storage.Options{}, false)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	defer obj.Body.Close()
	if obj.Status != http.StatusOK {
		return "", fmt.Errorf("release manifest: unexpected status %d", obj.Status)
	}
	data, err := io.ReadAll(io.LimitReader(obj.Body, maxReleaseManifestBytes+1))
	if err != nil {
		return "", fmt.Errorf("read release manifest: %w", err)
	}
	if len(data) > maxReleaseManifestBytes {
		return "", errors.New("release manifest is too large")
	}
	return parseReleaseManifest(data)
}

func parseReleaseManifest(data []byte) (string, error) {
	var manifest releaseManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return "", fmt.Errorf("parse release manifest: %w", err)
	}
	if manifest.Version != releaseManifestVersion {
		return "", fmt.Errorf("release manifest: unsupported version %d", manifest.Version)
	}
	if err := validateReleaseLocation(manifest.Location); err != nil {
		return "", fmt.Errorf("release manifest location: %w", err)
	}
	for _, previous := range manifest.PreviousLocations {
		if err := validateReleaseLocation(previous); err != nil {
			return "", fmt.Errorf("release manifest previousLocations: %w", err)
		}
	}
	return manifest.Location, nil
}

func validateReleaseLocation(location string) error {
	if location == "" {
		return errors.New("must not be empty")
	}
	if len(location) > maxReleaseLocationLength {
		return errors.New("is too long")
	}
	if strings.HasPrefix(location, "/") || strings.HasSuffix(location, "/") {
		return fmt.Errorf("invalid path %q", location)
	}
	if strings.ContainsAny(location, "\\\x00?#") {
		return fmt.Errorf("invalid path %q", location)
	}
	if strings.IndexFunc(location, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return fmt.Errorf("invalid path %q", location)
	}
	for _, part := range strings.Split(location, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("invalid path %q", location)
		}
	}
	if path.Clean(location) != location {
		return fmt.Errorf("invalid path %q", location)
	}
	return nil
}

func isReservedSitePath(clean string) bool {
	return clean == reservedSiteMetadataPrefix || strings.HasPrefix(clean, reservedSiteMetadataPrefix+"/")
}
