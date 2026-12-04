package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/nytuo/diapason-sidecar/internal/tagger"
)

const (
	maxTagBodyBytes = 24 << 20
	// Searching a large library for a file can take a while.
	taggerDeadline = 5 * time.Minute
)

// EnableTagger serves the tag writer under /api/v1/tagger/. It must be called
// before Handler.
func (s *Server) EnableTagger(t *tagger.Tagger, token string) {
	s.tagger = t
	s.taggerDigest = sha256.Sum256([]byte(token))
}

func (s *Server) taggerRoutes(mux *http.ServeMux) {
	if s.tagger == nil {
		mux.HandleFunc("/api/v1/tagger/", s.auth(func(w http.ResponseWriter, _ *http.Request) {
			writeErrCode(w, http.StatusNotImplemented, "tagger", "tagger_disabled",
				"The tag writer is turned off on this server (set DIAPASON_TAGGER_ENABLED=true).", "")
		}))
		return
	}
	mux.HandleFunc("GET /api/v1/tagger/health", s.taggerAuth(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.tagger.Health())
	}))
	mux.HandleFunc("POST /api/v1/tagger/read", s.taggerAuth(tagCall(s.tagger.Read)))
	mux.HandleFunc("POST /api/v1/tagger/write", s.taggerAuth(tagCall(s.tagger.Write)))
	mux.HandleFunc("POST /api/v1/tagger/restore", s.taggerAuth(tagCall(s.tagger.Restore)))
	mux.HandleFunc("POST /api/v1/tagger/replaygain", s.taggerAuth(tagCall(s.tagger.ReplayGain)))
}

// taggerAuth accepts only the tagger's own token: being allowed to upload does
// not allow changing existing files.
func (s *Server) taggerAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r, s.cfg.TrustedProxies)
		if s.taggerLimiter.blocked(ip) {
			w.Header().Set("Retry-After", "60")
			writeErr(w, http.StatusTooManyRequests, "too many failed attempts, slow down")
			return
		}
		got, ok := bearer(r.Header.Get("Authorization"))
		digest := sha256.Sum256([]byte(got))
		if !ok || subtle.ConstantTimeCompare(digest[:], s.taggerDigest[:]) != 1 {
			s.taggerLimiter.fail(ip)
			writeErr(w, http.StatusUnauthorized, "invalid or missing tagger token")
			return
		}
		s.taggerLimiter.reset(ip)
		next(w, r)
	}
}

func tagCall[Request any](call func(context.Context, Request) (map[string]any, error)) http.HandlerFunc {
	return withDeadline(taggerDeadline, func(w http.ResponseWriter, r *http.Request) {
		var request Request
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTagBodyBytes)).Decode(&request); err != nil {
			if tooLarge(err) {
				writeErrCode(w, http.StatusRequestEntityTooLarge, "tagger", "too_large", "Request too large", "")
				return
			}
			writeErrCode(w, http.StatusBadRequest, "tagger", "bad_request", "Bad request", err.Error())
			return
		}
		out, err := call(r.Context(), request)
		if err != nil {
			writeTagErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
}

func writeTagErr(w http.ResponseWriter, r *http.Request, err error) {
	var refusal *tagger.Error
	if errors.As(err, &refusal) {
		writeErrCode(w, refusal.Status, "tagger", refusal.Code, refusal.Message, "")
		return
	}
	log.Printf("tagger %s: %v", r.URL.Path, err)
	writeErrCode(w, http.StatusInternalServerError, "tagger", "internal", "The tagger failed; see the sidecar's log", "")
}
