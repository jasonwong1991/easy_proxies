package monitor

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	aiTokensPath       = "/api/ai/tokens"
	aiTokenLimit       = 100
	aiTokenFileLimit   = 128 << 10
	aiRequestBodyLimit = 1 << 20
)

type aiPrincipal struct {
	ID     string
	Scopes []string
}

func (p aiPrincipal) HasScope(scope string) bool {
	for _, granted := range p.Scopes {
		if granted == scope {
			return true
		}
	}
	return false
}

type aiPrincipalContextKey struct{}

func aiPrincipalFromContext(ctx context.Context) aiPrincipal {
	principal, _ := ctx.Value(aiPrincipalContextKey{}).(aiPrincipal)
	return principal
}

type aiTokenMetadata struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Scopes       []string  `json:"scopes"`
	CreatedAt    time.Time `json:"created_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	NeverExpires bool      `json:"never_expires"`
}

// Keep persisted digests separate from API metadata.
type aiStoredToken struct {
	aiTokenMetadata
	Digest string `json:"digest"`
}

type aiTokenFile struct {
	Tokens []aiStoredToken `json:"tokens"`
}

// Snapshot cfgMu before aiMu to preserve the settings/reload lock order.
func (s *Server) aiAuthConfig() (password, path string) {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	password = s.cfg.Password
	if s.cfgSrc != nil && strings.TrimSpace(s.cfgSrc.FilePath()) != "" {
		path = s.cfgSrc.FilePath() + ".ai-tokens.json"
	}
	return
}

func aiResponseHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

// AI requests validate origins even on reads, without trusting forwarded headers.
func aiSameOrigin(r *http.Request) bool {
	for _, value := range r.Header.Values("Sec-Fetch-Site") {
		for _, site := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(site), "cross-site") {
				return false
			}
		}
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 || origins[0] == "" {
		return false
	}
	origin, err := url.Parse(origins[0])
	if err != nil || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return false
	}
	// TLS may terminate at a reverse proxy; never relax the host comparison.
	return (origin.Scheme == "http" || origin.Scheme == "https") && strings.EqualFold(origin.Host, r.Host)
}

func aiValidScopes(scopes []string) bool {
	if len(scopes) < 1 || len(scopes) > 3 {
		return false
	}
	seen := make(map[string]bool, len(scopes))
	for _, scope := range scopes {
		if seen[scope] || (scope != "read" && scope != "write" && scope != "secrets") {
			return false
		}
		seen[scope] = true
	}
	return seen["read"]
}

func aiValidHex(value string, size int) bool {
	if len(value) != size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func aiTokenDigest(password, token string) []byte {
	mac := hmac.New(sha256.New, []byte(password))
	_, _ = mac.Write([]byte(token))
	return mac.Sum(nil)
}

// Callers hold aiMu; disk reads prevent stale credentials after revocation.
func readAITokens(path string) ([]aiStoredToken, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return []aiStoredToken{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, aiTokenFileLimit))
	if err != nil {
		return nil, err
	}
	if len(data) >= aiTokenFileLimit {
		return nil, errors.New("AI token file is too large")
	}
	var stored aiTokenFile
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, err
	}
	if stored.Tokens == nil || len(stored.Tokens) > aiTokenLimit {
		return nil, errors.New("invalid AI token file")
	}
	ids := make(map[string]bool, len(stored.Tokens))
	for _, token := range stored.Tokens {
		// A zero expiry is valid only when explicitly marked unlimited.
		if !aiValidHex(token.ID, 8) || ids[token.ID] || !aiValidHex(token.Digest, sha256.Size) ||
			strings.TrimSpace(token.Name) != token.Name || utf8.RuneCountInString(token.Name) < 1 ||
			utf8.RuneCountInString(token.Name) > 80 || !aiValidScopes(token.Scopes) ||
			token.CreatedAt.IsZero() || token.NeverExpires != token.ExpiresAt.IsZero() {
			return nil, errors.New("invalid AI token record")
		}
		ids[token.ID] = true
	}
	return stored.Tokens, nil
}

// Atomic replacement keeps valid credentials intact on a failed write.
func writeAITokens(path string, tokens []aiStoredToken) error {
	data, err := json.Marshal(aiTokenFile{Tokens: tokens})
	if err != nil {
		return err
	}
	if len(data) >= aiTokenFileLimit || len(tokens) > aiTokenLimit {
		return errors.New("AI token storage limit exceeded")
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".ai-tokens-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	defer temporary.Close()
	if err := temporary.Chmod(0o600); err != nil {
		return err
	}
	if _, err := temporary.Write(data); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

func (s *Server) handleAITokens(w http.ResponseWriter, r *http.Request) {
	aiResponseHeaders(w)
	if !aiSameOrigin(r) {
		writeStatusJSON(w, http.StatusForbidden, map[string]any{"error": "Cross-origin AI requests are not allowed"})
		return
	}
	id := ""
	if r.URL.Path == aiTokensPath {
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			w.Header().Set("Allow", "GET, POST")
			writeStatusJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "Use GET or POST"})
			return
		}
	} else {
		id = strings.TrimPrefix(r.URL.Path, aiTokensPath+"/")
		if !strings.HasPrefix(r.URL.Path, aiTokensPath+"/") || id == "" || strings.Contains(id, "/") {
			writeStatusJSON(w, http.StatusNotFound, map[string]any{"error": "AI token not found"})
			return
		}
		if r.Method != http.MethodDelete {
			w.Header().Set("Allow", "DELETE")
			writeStatusJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "Use DELETE"})
			return
		}
	}

	password, path := s.aiAuthConfig()
	// Passwordless dashboard access must never authorize minting AI tokens.
	if r.Method == http.MethodPost && (password == "" || !s.validateSession(requestSessionToken(r))) {
		writeStatusJSON(w, http.StatusUnauthorized, map[string]any{"error": "Set a management password and sign in before creating AI tokens"})
		return
	}
	if path == "" {
		writeStatusJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "AI token storage requires a config file path"})
		return
	}

	var metadata aiTokenMetadata
	if r.Method == http.MethodPost {
		var request struct {
			Name          string          `json:"name"`
			Scopes        json.RawMessage `json:"scopes"`
			ExpiresInDays json.RawMessage `json:"expires_in_days"`
		}
		if err := decodeManagementJSON(w, r, aiRequestBodyLimit, &request); err != nil {
			writeStatusJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid token request"})
			return
		}
		metadata.Name = strings.TrimSpace(request.Name)
		if length := utf8.RuneCountInString(metadata.Name); length < 1 || length > 80 {
			writeStatusJSON(w, http.StatusBadRequest, map[string]any{"error": "name must contain 1 to 80 characters"})
			return
		}
		metadata.Scopes = []string{"read"}
		if request.Scopes != nil {
			if err := json.Unmarshal(request.Scopes, &metadata.Scopes); err != nil || !aiValidScopes(metadata.Scopes) {
				writeStatusJSON(w, http.StatusBadRequest, map[string]any{"error": "scopes must include read, with optional write and secrets, without duplicates"})
				return
			}
		}
		days := 30
		if request.ExpiresInDays != nil {
			days = -1 // JSON null leaves an integer unchanged and must not mean unlimited.
			if err := json.Unmarshal(request.ExpiresInDays, &days); err != nil || (days != 0 && days != 7 && days != 30 && days != 90) {
				writeStatusJSON(w, http.StatusBadRequest, map[string]any{"error": "expires_in_days must be 0 (unlimited), 7, 30 or 90"})
				return
			}
		}
		metadata.CreatedAt = time.Now().UTC()
		metadata.NeverExpires = days == 0
		if days > 0 {
			metadata.ExpiresAt = metadata.CreatedAt.Add(time.Duration(days) * 24 * time.Hour)
		}
	}

	s.aiMu.Lock()
	defer s.aiMu.Unlock()
	tokens, err := readAITokens(path)
	if err != nil {
		writeStatusJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "AI token storage is unavailable"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		list := make([]aiTokenMetadata, 0, len(tokens))
		for _, token := range tokens {
			list = append(list, token.aiTokenMetadata)
		}
		writeJSON(w, map[string]any{"tokens": list})
	case http.MethodPost:
		active := make([]aiStoredToken, 0, len(tokens)+1)
		for _, token := range tokens {
			if token.NeverExpires || time.Now().Before(token.ExpiresAt) {
				active = append(active, token)
			}
		}
		if len(active) >= aiTokenLimit {
			writeStatusJSON(w, http.StatusConflict, map[string]any{"error": "AI token limit reached; revoke an existing token first"})
			return
		}
		var tokenBytes [32]byte
		var idBytes [8]byte
		if _, err := rand.Read(tokenBytes[:]); err != nil {
			writeStatusJSON(w, http.StatusInternalServerError, map[string]any{"error": "Could not generate AI token"})
			return
		}
		if _, err := rand.Read(idBytes[:]); err != nil {
			writeStatusJSON(w, http.StatusInternalServerError, map[string]any{"error": "Could not generate AI token"})
			return
		}
		raw := "ep_" + hex.EncodeToString(tokenBytes[:])
		metadata.ID = hex.EncodeToString(idBytes[:])
		active = append(active, aiStoredToken{aiTokenMetadata: metadata, Digest: hex.EncodeToString(aiTokenDigest(password, raw))})
		if err := writeAITokens(path, active); err != nil {
			writeStatusJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "AI token storage could not be updated"})
			return
		}
		writeStatusJSON(w, http.StatusCreated, struct {
			aiTokenMetadata
			Token string `json:"token"`
		}{metadata, raw})
	case http.MethodDelete:
		for index, token := range tokens {
			if token.ID != id {
				continue
			}
			remaining := append(tokens[:index:index], tokens[index+1:]...)
			if err := writeAITokens(path, remaining); err != nil {
				writeStatusJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "AI token storage could not be updated"})
				return
			}
			writeJSON(w, map[string]any{"deleted": true})
			return
		}
		writeStatusJSON(w, http.StatusNotFound, map[string]any{"error": "AI token not found"})
	}
}

func aiUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="easy-proxies"`)
	writeStatusJSON(w, http.StatusUnauthorized, map[string]any{"error": "A valid AI bearer token is required"})
}

func (s *Server) withAIAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		aiResponseHeaders(w)
		if !aiSameOrigin(r) {
			writeStatusJSON(w, http.StatusForbidden, map[string]any{"error": "Cross-origin AI requests are not allowed"})
			return
		}
		password, path := s.aiAuthConfig()
		if password == "" {
			aiUnauthorized(w)
			return
		}
		if path == "" {
			writeStatusJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "AI token storage requires a config file path"})
			return
		}
		headers := r.Header.Values("Authorization")
		if len(headers) != 1 {
			aiUnauthorized(w)
			return
		}
		parts := strings.Fields(headers[0])
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") ||
			!strings.HasPrefix(parts[1], "ep_") || !aiValidHex(strings.TrimPrefix(parts[1], "ep_"), 32) {
			aiUnauthorized(w)
			return
		}
		s.aiMu.Lock()
		tokens, err := readAITokens(path)
		s.aiMu.Unlock()
		if err != nil {
			writeStatusJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "AI token storage is unavailable"})
			return
		}
		wanted := aiTokenDigest(password, parts[1])
		var principal aiPrincipal
		for _, token := range tokens {
			digest, _ := hex.DecodeString(token.Digest) // Validated when loading.
			if hmac.Equal(digest, wanted) && (token.NeverExpires || time.Now().Before(token.ExpiresAt)) {
				principal = aiPrincipal{ID: token.ID, Scopes: append([]string(nil), token.Scopes...)}
				break
			}
		}
		if principal.ID == "" {
			aiUnauthorized(w)
			return
		}
		// Oversized suffixes must be rejected before a valid JSON prefix can mutate state.
		if r.ContentLength > aiRequestBodyLimit {
			writeStatusJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "AI request body exceeds 1 MiB"})
			return
		}
		if r.Body != nil {
			limited := http.MaxBytesReader(w, r.Body, aiRequestBodyLimit)
			body, err := io.ReadAll(limited)
			_ = limited.Close()
			if err != nil {
				var oversized *http.MaxBytesError
				if errors.As(err, &oversized) {
					writeStatusJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "AI request body exceeds 1 MiB"})
				} else {
					writeStatusJSON(w, http.StatusBadRequest, map[string]any{"error": "Could not read AI request body"})
				}
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		next(w, r.WithContext(context.WithValue(r.Context(), aiPrincipalContextKey{}, principal)))
	}
}
