package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sync"
	"time"
)

// Stick creator (itdocs): the connector leaves the medium of a restore
// stick here, encrypted with a key derived from a short claim code; the
// Windows stick creator fetches it once with that code (public endpoint,
// rate-limited). The id is a hash of the code, the server never sees the
// code itself.

const (
	PathStickClaim  = "/api/agent/stick-claim"
	stickClaimMax   = 32 << 20 // the medium carries the remote maintenance agent (some MB)
	stickClaimTries = 10       // per address and 10 minutes
)

var claimID = regexp.MustCompile(`^[0-9a-f]{64}$`)

type claimLimiter struct {
	mu   sync.Mutex
	seen map[string][]time.Time
}

func (l *claimLimiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string][]time.Time{}
	}
	keep := l.seen[ip][:0]
	for _, t := range l.seen[ip] {
		if now.Sub(t) < 10*time.Minute {
			keep = append(keep, t)
		}
	}
	if len(keep) >= stickClaimTries {
		l.seen[ip] = keep
		return false
	}
	l.seen[ip] = append(keep, now)
	if len(l.seen) > 10000 {
		l.seen = map[string][]time.Time{}
	}
	return true
}

var claims claimLimiter

func (s *Store) putStickClaim(ctx context.Context, id string, blob []byte, expires time.Time) error {
	_, _ = s.db.Exec(ctx, `DELETE FROM stick_claims WHERE expires_at < now()`)
	_, err := s.db.Exec(ctx, `INSERT INTO stick_claims (id, blob, expires_at) VALUES ($1, $2, $3)
		ON CONFLICT (id) DO UPDATE SET blob=EXCLUDED.blob, expires_at=EXCLUDED.expires_at`, id, blob, expires)
	return err
}

// takeStickClaim hands a claim out once.
func (s *Store) takeStickClaim(ctx context.Context, id string) ([]byte, error) {
	var blob []byte
	err := s.db.QueryRow(ctx, `DELETE FROM stick_claims WHERE id=$1 AND expires_at > now() RETURNING blob`, id).Scan(&blob)
	return blob, err
}

func (s *Server) registerAPIStickClaims(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/stick-claims", s.api(PermAgents, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var req struct {
			ID      string    `json:"id"`
			Blob    string    `json:"blob"` // base64
			Expires time.Time `json:"expires_at"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 2*stickClaimMax)).Decode(&req); err != nil {
			return nil, apiErr(http.StatusBadRequest, "invalid JSON body: %v", err)
		}
		blob, err := base64.StdEncoding.DecodeString(req.Blob)
		switch {
		case !claimID.MatchString(req.ID):
			return nil, apiErr(http.StatusBadRequest, "id must be 64 hex characters")
		case err != nil || len(blob) == 0 || len(blob) > stickClaimMax:
			return nil, apiErr(http.StatusBadRequest, "blob must be base64, up to 32 MB")
		case req.Expires.Before(time.Now()) || req.Expires.After(time.Now().Add(24*time.Hour)):
			return nil, apiErr(http.StatusBadRequest, "expires_at must be within 24 hours")
		}
		if err := s.store.putStickClaim(r.Context(), req.ID, blob, req.Expires); err != nil {
			return nil, err
		}
		return map[string]any{}, nil
	}))
	mux.HandleFunc("POST "+PathStickClaim, s.handleStickClaim)
}

// handleStickClaim is public: the stick creator has no account.
func (s *Server) handleStickClaim(w http.ResponseWriter, r *http.Request) {
	if !claims.allow(remoteIP(r), time.Now()) {
		writeAPIError(w, http.StatusTooManyRequests, "too many attempts, wait 10 minutes")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&req); err != nil || !claimID.MatchString(req.ID) {
		writeAPIError(w, http.StatusBadRequest, "invalid request")
		return
	}
	blob, err := s.store.takeStickClaim(r.Context(), req.ID)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			s.log.Info("stick claim refused", "from", remoteIP(r))
		}
		writeAPIError(w, http.StatusNotFound, "unknown or expired code")
		return
	}
	s.log.Info("stick claim handed out", "from", remoteIP(r))
	writeJSON(w, http.StatusOK, map[string]string{"blob": base64.StdEncoding.EncodeToString(blob)})
}
