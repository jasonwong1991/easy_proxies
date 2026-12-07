package monitor

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const aiTestPassword = "management-password-for-ai-tests"

func newAIAuthTestServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	cfg := proxySessionTestConfig()
	cfg.Management.Password = aiTestPassword
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("mode: pool\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.SetFilePath(path)
	s, _ := newProxySessionTestServer(t, cfg)
	return s, aiTestSession(t, s), path + ".ai-tokens.json"
}

func aiTestSession(t *testing.T, s *Server) string {
	t.Helper()
	session, err := s.createSession()
	if err != nil {
		t.Fatal(err)
	}
	return session.Token
}

func aiTestRequest(method, path, body string) *http.Request {
	return httptest.NewRequest(method, "http://dashboard.example:9091"+path, strings.NewReader(body))
}

func aiTestHeaders(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing security headers: %v", w.Header())
	}
	for key := range w.Header() {
		if strings.HasPrefix(strings.ToLower(key), "access-control-") {
			t.Errorf("unexpected CORS header: %s", key)
		}
	}
}

func aiTestManage(t *testing.T, s *Server, method, path, body, session string) *httptest.ResponseRecorder {
	t.Helper()
	r := aiTestRequest(method, path, body)
	if session != "" {
		r.AddCookie(&http.Cookie{Name: "session_token", Value: session})
	}
	w := httptest.NewRecorder()
	s.withAuth(s.handleAITokens)(w, r)
	aiTestHeaders(t, w)
	return w
}

type aiTestCreatedToken struct {
	aiTokenMetadata
	Token string `json:"token"`
}

func aiTestCreate(t *testing.T, s *Server, session, body string) aiTestCreatedToken {
	t.Helper()
	w := aiTestManage(t, s, http.MethodPost, aiTokensPath, body, session)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: status=%d body=%s", w.Code, w.Body.String())
	}
	var token aiTestCreatedToken
	if err := json.Unmarshal(w.Body.Bytes(), &token); err != nil {
		t.Fatal(err)
	}
	return token
}

func aiTestAuthorize(t *testing.T, s *Server, raw string) *httptest.ResponseRecorder {
	t.Helper()
	r := aiTestRequest(http.MethodGet, "/api/v1/status", "")
	r.Header.Set("Authorization", "Bearer "+raw)
	w := httptest.NewRecorder()
	s.withAIAuth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, aiPrincipalFromContext(r.Context()))
	})(w, r)
	aiTestHeaders(t, w)
	return w
}

func aiTestReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func aiTestStoredTokens(t *testing.T, s *Server, path string) []aiStoredToken {
	t.Helper()
	s.aiMu.Lock()
	defer s.aiMu.Unlock()
	tokens, err := readAITokens(path)
	if err != nil {
		t.Fatal(err)
	}
	return tokens
}

func aiTestSaveTokens(t *testing.T, s *Server, path string, tokens []aiStoredToken) {
	t.Helper()
	s.aiMu.Lock()
	defer s.aiMu.Unlock()
	if err := writeAITokens(path, tokens); err != nil {
		t.Fatal(err)
	}
}

func TestAITokenCreationRequiresPasswordAndBrowserSession(t *testing.T) {
	for _, tc := range []struct {
		name, password, credential string
		bearer, expired            bool
	}{
		{name: "no session", password: aiTestPassword},
		{name: "invalid cookie", password: aiTestPassword, credential: "invalid"},
		{name: "admin password", password: aiTestPassword, credential: aiTestPassword, bearer: true},
		{name: "expired session", password: aiTestPassword, credential: "session", expired: true},
		{name: "no password"},
		{name: "no password with session", credential: "session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, path := newAIAuthTestServer(t)
			s.cfgMu.Lock()
			s.setPasswordLocked(tc.password)
			s.cfgMu.Unlock()
			credential := tc.credential
			if credential == "session" {
				credential = aiTestSession(t, s)
				if tc.expired {
					s.sessionMu.Lock()
					s.sessions[credential].ExpiresAt = time.Now().Add(-time.Hour)
					s.sessionMu.Unlock()
				}
			}
			for _, wrapped := range []bool{false, true} {
				r := aiTestRequest(http.MethodPost, aiTokensPath, `{"name":"agent"}`)
				if tc.bearer {
					r.Header.Set("Authorization", "Bearer "+credential)
				} else if credential != "" {
					r.AddCookie(&http.Cookie{Name: "session_token", Value: credential})
				}
				w := httptest.NewRecorder()
				handler := s.handleAITokens
				if wrapped {
					handler = s.withAuth(handler)
				}
				handler(w, r)
				if w.Code != http.StatusUnauthorized {
					t.Errorf("wrapped=%v: status=%d body=%s", wrapped, w.Code, w.Body.String())
				}
				aiTestHeaders(t, w)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("unauthorized creation touched storage: %v", err)
			}
		})
	}
}

func TestAITokenCreationDefaultsAndMetadataOnlyList(t *testing.T) {
	s, session, path := newAIAuthTestServer(t)
	w := aiTestManage(t, s, http.MethodGet, aiTokensPath, "", session)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"tokens":[]}` {
		t.Fatalf("empty list: %d %s", w.Code, w.Body.String())
	}
	before := time.Now()
	created := aiTestCreate(t, s, session, `{"name":"  desktop agent  "}`)
	if created.Name != "desktop agent" || !reflect.DeepEqual(created.Scopes, []string{"read"}) {
		t.Fatalf("wrong defaults: %+v", created.aiTokenMetadata)
	}
	if !strings.HasPrefix(created.Token, "ep_") || !aiValidHex(created.Token[3:], 32) || !aiValidHex(created.ID, 8) || strings.Contains(created.Token, created.ID) {
		t.Fatal("invalid or non-independent token/ID")
	}
	if created.NeverExpires || created.CreatedAt.Before(before) || created.CreatedAt.After(time.Now()) || created.ExpiresAt.Sub(created.CreatedAt) != 30*24*time.Hour {
		t.Fatalf("incorrect timestamps: %+v", created.aiTokenMetadata)
	}
	data := aiTestReadFile(t, path)
	if bytes.Contains(data, []byte(created.Token)) || bytes.Contains(data, []byte(aiTestPassword)) || bytes.Contains(data, []byte(`"token"`)) {
		t.Fatal("persisted a raw credential")
	}
	stored := aiTestStoredTokens(t, s, path)
	mac := hmac.New(sha256.New, []byte(aiTestPassword))
	_, _ = mac.Write([]byte(created.Token))
	if len(stored) != 1 || stored[0].Digest != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatal("stored digest is not password-bound HMAC-SHA256")
	}
	if len(data) >= aiTokenFileLimit {
		t.Fatal("token file exceeds its size bound")
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("token file permissions: %v, %v", info, err)
	}
	w = aiTestManage(t, s, http.MethodGet, aiTokensPath, "", session)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	var list struct {
		Tokens []map[string]json.RawMessage `json:"tokens"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Tokens) != 1 || len(list.Tokens[0]) != 6 {
		t.Fatalf("unexpected public metadata: %s (%v)", w.Body.String(), err)
	}
	for _, field := range []string{"id", "name", "scopes", "created_at", "expires_at", "never_expires"} {
		if list.Tokens[0][field] == nil {
			t.Errorf("missing metadata field %q", field)
		}
	}
	if string(list.Tokens[0]["never_expires"]) != "false" {
		t.Errorf("default token must explicitly expire: %s", w.Body.String())
	}
	for _, forbidden := range []string{created.Token, stored[0].Digest, "digest", "hash", aiTestPassword} {
		if strings.Contains(w.Body.String(), forbidden) {
			t.Errorf("list exposed credential data: %s", forbidden)
		}
	}
}

func TestAITokenCreationScopesAndExpiry(t *testing.T) {
	for _, days := range []int{0, 7, 30, 90} {
		t.Run(fmt.Sprint(days), func(t *testing.T) {
			s, session, _ := newAIAuthTestServer(t)
			name := strings.Repeat("名", 80)
			created := aiTestCreate(t, s, session, fmt.Sprintf(`{"name":%q,"scopes":["read","write","secrets"],"expires_in_days":%d}`, name, days))
			if created.Name != name || created.NeverExpires != (days == 0) || created.ExpiresAt.IsZero() != (days == 0) {
				t.Fatalf("incorrect creation metadata: %+v", created.aiTokenMetadata)
			}
			if days > 0 && created.ExpiresAt.Sub(created.CreatedAt) != time.Duration(days)*24*time.Hour {
				t.Fatalf("incorrect expiry: %+v", created.aiTokenMetadata)
			}
			w := aiTestAuthorize(t, s, created.Token)
			var principal aiPrincipal
			if err := json.Unmarshal(w.Body.Bytes(), &principal); err != nil || w.Code != http.StatusOK || principal.ID != created.ID {
				t.Fatalf("principal: status=%d body=%s err=%v", w.Code, w.Body.String(), err)
			}
			for _, scope := range []string{"read", "write", "secrets"} {
				if !principal.HasScope(scope) {
					t.Errorf("missing %s scope", scope)
				}
			}
			if principal.HasScope("admin") || principal.HasScope("") || principal.HasScope("READ") {
				t.Fatal("granted an unlisted scope")
			}
		})
	}
	if principal := aiPrincipalFromContext(context.Background()); principal.ID != "" || principal.HasScope("read") {
		t.Fatal("an unauthenticated context has a principal")
	}
}

func TestAITokenUnlimitedCreationMetadata(t *testing.T) {
	s, session, path := newAIAuthTestServer(t)
	w := aiTestManage(t, s, http.MethodPost, aiTokensPath, `{"name":"unlimited","expires_in_days":0}`, session)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created aiTestCreatedToken
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &metadata); err != nil || len(metadata) != 7 {
		t.Fatalf("unexpected creation response: %s (%v)", w.Body.String(), err)
	}
	assertUnlimited := func(record map[string]json.RawMessage) {
		t.Helper()
		if string(record["never_expires"]) != "true" || string(record["expires_at"]) != `"0001-01-01T00:00:00Z"` {
			t.Errorf("incorrect unlimited wire fields: %s", record)
		}
	}
	assertUnlimited(metadata)
	if !created.NeverExpires || !created.ExpiresAt.IsZero() || created.CreatedAt.IsZero() {
		t.Fatalf("incorrect unlimited metadata: %+v", created.aiTokenMetadata)
	}
	data := aiTestReadFile(t, path)
	if bytes.Contains(data, []byte(created.Token)) || bytes.Contains(data, []byte(aiTestPassword)) || bytes.Contains(data, []byte(`"token"`)) {
		t.Fatal("persisted a raw unlimited credential")
	}
	var file struct {
		Tokens []map[string]json.RawMessage `json:"tokens"`
	}
	if err := json.Unmarshal(data, &file); err != nil || len(file.Tokens) != 1 {
		t.Fatalf("invalid stored token: %s (%v)", data, err)
	}
	assertUnlimited(file.Tokens[0])
	stored := aiTestStoredTokens(t, s, path)
	if len(stored) != 1 || stored[0].Digest != hex.EncodeToString(aiTokenDigest(aiTestPassword, created.Token)) {
		t.Fatal("unlimited token lacks a password-bound digest")
	}
	w = aiTestManage(t, s, http.MethodGet, aiTokensPath, "", session)
	var list struct {
		Tokens []map[string]json.RawMessage `json:"tokens"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != http.StatusOK || len(list.Tokens) != 1 || len(list.Tokens[0]) != 6 {
		t.Fatalf("unexpected public metadata: %d %s (%v)", w.Code, w.Body.String(), err)
	}
	assertUnlimited(list.Tokens[0])
	if list.Tokens[0]["token"] != nil || list.Tokens[0]["digest"] != nil || strings.Contains(w.Body.String(), created.Token) || strings.Contains(w.Body.String(), stored[0].Digest) {
		t.Fatal("list exposed unlimited credential data")
	}
}

func TestAITokenCreationRejectsInvalidSchema(t *testing.T) {
	s, session, path := newAIAuthTestServer(t)
	bodies := []string{
		`{}`, `{"name":""}`, `{"name":" \t\n "}`, `{"name":42}`,
		`{"name":"` + strings.Repeat("a", 81) + `"}`,
		`{"name":"` + strings.Repeat("名", 81) + `"}`,
		`{"name":"agent","scopes":[]}`, `{"name":"agent","scopes":null}`,
		`{"name":"agent","scopes":["write"]}`, `{"name":"agent","scopes":["secrets"]}`,
		`{"name":"agent","scopes":["read","read"]}`, `{"name":"agent","scopes":["read","write","write"]}`,
		`{"name":"agent","scopes":["read","admin"]}`, `{"name":"agent","scopes":["READ"]}`,
		`{"name":"agent","scopes":["read","*"]}`, `{"name":"agent","scopes":"read"}`,
		`{"name":"agent","scopes":["read",3]}`,
		`null`, `[]`, `{`, `{"name":"agent"} {}`, `{"name":"agent"} garbage`,
		`{"name":"agent"}` + strings.Repeat(" ", aiRequestBodyLimit),
	}
	for _, days := range []string{"-1", "1", "31", "91", "7.5", "0.0", "7e0", `"30"`, `"0"`, "null", "true", "false", "[]", "{}"} {
		bodies = append(bodies, `{"name":"agent","expires_in_days":`+days+`}`)
	}
	for _, body := range bodies {
		w := aiTestManage(t, s, http.MethodPost, aiTokensPath, body, session)
		if w.Code != http.StatusBadRequest {
			t.Errorf("body=%q status=%d response=%s", body[:min(len(body), 120)], w.Code, w.Body.String())
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("invalid request modified token storage: %v", err)
	}
}

func TestAITokenRestartPersistenceAndRevocation(t *testing.T) {
	for _, days := range []int{30, 0} {
		t.Run(fmt.Sprint(days), func(t *testing.T) {
			s, session, path := newAIAuthTestServer(t)
			created := aiTestCreate(t, s, session, fmt.Sprintf(`{"name":"persistent","expires_in_days":%d}`, days))
			if days == 0 {
				tokens := aiTestStoredTokens(t, s, path)
				// An old issue date must not impose an implicit lifetime on unlimited tokens.
				tokens[0].CreatedAt = created.CreatedAt.Add(-365 * 24 * time.Hour)
				aiTestSaveTokens(t, s, path, tokens)
			}
			s.cfgMu.RLock()
			cfg := s.cfgSrc.SettingsSnapshot()
			s.cfgMu.RUnlock()
			restarted, _ := newProxySessionTestServer(t, &cfg)
			for _, server := range []*Server{s, restarted} {
				if w := aiTestAuthorize(t, server, created.Token); w.Code != http.StatusOK {
					t.Fatalf("token did not survive restart: %d %s", w.Code, w.Body.String())
				}
			}
			before := aiTestReadFile(t, path)
			w := aiTestManage(t, s, http.MethodDelete, aiTokensPath+"/unknown", "", session)
			if w.Code != http.StatusNotFound || !bytes.Equal(before, aiTestReadFile(t, path)) {
				t.Fatal("deleting unknown token changed storage or did not return 404")
			}
			w = aiTestManage(t, s, http.MethodDelete, aiTokensPath+"/"+created.ID, "", session)
			if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"deleted":true}` {
				t.Fatalf("revoke: %d %s", w.Code, w.Body.String())
			}
			for _, server := range []*Server{s, restarted} {
				if w := aiTestAuthorize(t, server, created.Token); w.Code != http.StatusUnauthorized {
					t.Errorf("revoked token remained usable: %d %s", w.Code, w.Body.String())
				}
			}
			w = aiTestManage(t, s, http.MethodGet, aiTokensPath, "", session)
			if strings.TrimSpace(w.Body.String()) != `{"tokens":[]}` {
				t.Fatalf("last deletion did not preserve an empty array: %s", w.Body.String())
			}
		})
	}
}

func TestAITokenLegacyTimedStorage(t *testing.T) {
	s, session, path := newAIAuthTestServer(t)
	created := aiTestCreate(t, s, session, `{"name":"legacy"}`)
	var file struct {
		Tokens []map[string]json.RawMessage `json:"tokens"`
	}
	if err := json.Unmarshal(aiTestReadFile(t, path), &file); err != nil || len(file.Tokens) != 1 {
		t.Fatalf("invalid fixture: %v", err)
	}
	delete(file.Tokens[0], "never_expires")
	for _, tc := range []struct {
		name   string
		expiry time.Time
		status int
	}{
		{"active", created.ExpiresAt, http.StatusOK},
		{"expired", created.CreatedAt.Add(-time.Hour), http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			file.Tokens[0]["expires_at"], err = json.Marshal(tc.expiry)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(file)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			tokens := aiTestStoredTokens(t, s, path)
			if len(tokens) != 1 || tokens[0].NeverExpires || !tokens[0].ExpiresAt.Equal(tc.expiry) {
				t.Fatalf("legacy timed metadata changed: %+v", tokens)
			}
			if w := aiTestAuthorize(t, s, created.Token); w.Code != tc.status {
				t.Fatalf("legacy token auth: %d %s", w.Code, w.Body.String())
			}
			if !bytes.Equal(data, aiTestReadFile(t, path)) {
				t.Fatal("reading legacy token rewrote storage")
			}
		})
	}
}

func TestAITokenExpiryAndPruning(t *testing.T) {
	s, session, path := newAIAuthTestServer(t)
	created := aiTestCreate(t, s, session, `{"name":"expired"}`)
	unlimited := aiTestCreate(t, s, session, `{"name":"unlimited","expires_in_days":0}`)
	tokens := aiTestStoredTokens(t, s, path)
	tokens[0].ExpiresAt = time.Now().Add(-time.Second)
	aiTestSaveTokens(t, s, path, tokens)
	before := aiTestReadFile(t, path)
	if w := aiTestAuthorize(t, s, created.Token); w.Code != http.StatusUnauthorized {
		t.Fatalf("expired token accepted: %d", w.Code)
	}
	w := aiTestManage(t, s, http.MethodGet, aiTokensPath, "", session)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), created.ID) || !bytes.Equal(before, aiTestReadFile(t, path)) {
		t.Fatal("read/list should show expired metadata without mutating storage")
	}
	fresh := aiTestCreate(t, s, session, `{"name":"fresh"}`)
	tokens = aiTestStoredTokens(t, s, path)
	if len(tokens) != 2 || tokens[0].ID != unlimited.ID || tokens[1].ID != fresh.ID {
		t.Fatal("creation must prune expired credentials and retain unlimited tokens")
	}
	if w := aiTestAuthorize(t, s, unlimited.Token); w.Code != http.StatusOK {
		t.Fatalf("pruning invalidated unlimited token: %d %s", w.Code, w.Body.String())
	}
}

func TestAITokenPasswordRotation(t *testing.T) {
	for _, days := range []int{30, 0} {
		t.Run(fmt.Sprint(days), func(t *testing.T) {
			s, session, path := newAIAuthTestServer(t)
			old := aiTestCreate(t, s, session, fmt.Sprintf(`{"name":"before rotation","expires_in_days":%d}`, days))
			before := aiTestReadFile(t, path)
			s.cfgMu.Lock()
			s.setPasswordLocked("rotated-management-password")
			s.cfgMu.Unlock()
			if w := aiTestAuthorize(t, s, old.Token); w.Code != http.StatusUnauthorized {
				t.Fatalf("old token survived password rotation: %d", w.Code)
			}
			if !bytes.Equal(before, aiTestReadFile(t, path)) {
				t.Fatal("password rotation required rewriting token storage")
			}
			fresh := aiTestCreate(t, s, aiTestSession(t, s), fmt.Sprintf(`{"name":"after rotation","expires_in_days":%d}`, days))
			if w := aiTestAuthorize(t, s, fresh.Token); w.Code != http.StatusOK {
				t.Fatalf("new password-bound token rejected: %d %s", w.Code, w.Body.String())
			}
			s.cfgMu.Lock()
			s.setPasswordLocked("")
			s.cfgMu.Unlock()
			for _, token := range []string{old.Token, fresh.Token, ""} {
				if w := aiTestAuthorize(t, s, token); w.Code != http.StatusUnauthorized {
					t.Errorf("passwordless AI access accepted: %d", w.Code)
				}
			}
		})
	}
}

func TestAIAuthRejectsOtherCredentials(t *testing.T) {
	s, session, _ := newAIAuthTestServer(t)
	created := aiTestCreate(t, s, session, `{"name":"AI only"}`)
	for _, tc := range []struct {
		name, path, authorization, cookie string
		duplicate                         bool
	}{
		{name: "absent"},
		{name: "browser cookie", cookie: session},
		{name: "AI token cookie", cookie: created.Token},
		{name: "query token", path: "/mcp?token=" + created.Token},
		{name: "query access_token", path: "/mcp?access_token=" + created.Token},
		{name: "browser bearer", authorization: "Bearer " + session},
		{name: "password bearer", authorization: "Bearer " + aiTestPassword},
		{name: "basic password", authorization: "Basic " + aiTestPassword},
		{name: "bare token", authorization: created.Token},
		{name: "basic AI token", authorization: "Basic " + created.Token},
		{name: "empty bearer", authorization: "Bearer"},
		{name: "wrong token", authorization: "Bearer ep_" + strings.Repeat("0", 64)},
		{name: "short token", authorization: "Bearer ep_00"},
		{name: "non hex token", authorization: "Bearer ep_" + strings.Repeat("z", 64)},
		{name: "two tokens", authorization: "Bearer " + created.Token + " " + created.Token},
		{name: "duplicate header", authorization: "Bearer " + created.Token, duplicate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path
			if path == "" {
				path = "/mcp"
			}
			r := aiTestRequest(http.MethodPost, path, `{}`)
			if tc.authorization != "" {
				r.Header.Set("Authorization", tc.authorization)
			}
			if tc.duplicate {
				r.Header.Add("Authorization", tc.authorization)
			}
			if tc.cookie != "" {
				r.AddCookie(&http.Cookie{Name: "session_token", Value: tc.cookie})
			}
			w := httptest.NewRecorder()
			s.withAIAuth(func(http.ResponseWriter, *http.Request) { t.Error("unauthorized handler executed") })(w, r)
			if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") == "" {
				t.Fatalf("status=%d headers=%v body=%s", w.Code, w.Header(), w.Body.String())
			}
			aiTestHeaders(t, w)
		})
	}
	// AI credentials are not browser sessions and cannot manage other tokens.
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		path := aiTokensPath
		if method == http.MethodDelete {
			path += "/" + created.ID
		}
		r := aiTestRequest(method, path, `{"name":"forbidden"}`)
		r.Header.Set("Authorization", "Bearer "+created.Token)
		w := httptest.NewRecorder()
		s.withAuth(s.handleAITokens)(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("AI token managed tokens with %s: %d", method, w.Code)
		}
	}
	// A browser session transported as Bearer remains a browser session.
	r := aiTestRequest(http.MethodPost, aiTokensPath, `{"name":"browser bearer"}`)
	r.Header.Set("Authorization", "Bearer "+session)
	w := httptest.NewRecorder()
	s.withAuth(s.handleAITokens)(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("valid browser session rejected: %d %s", w.Code, w.Body.String())
	}
}

func TestAIRequestsEnforceOriginOnAllMethods(t *testing.T) {
	s, session, _ := newAIAuthTestServer(t)
	created := aiTestCreate(t, s, session, `{"name":"origin test"}`)
	for _, tc := range []struct {
		name, origin, site string
		setOrigin, second  bool
		allowed            bool
	}{
		{name: "non browser", allowed: true},
		{name: "same origin", origin: "http://dashboard.example:9091", setOrigin: true, allowed: true},
		{name: "same origin fetch", origin: "http://dashboard.example:9091", site: "same-origin", setOrigin: true, allowed: true},
		{name: "foreign origin", origin: "http://evil.example", setOrigin: true},
		{name: "TLS terminated at proxy", origin: "https://dashboard.example:9091", site: "same-origin", setOrigin: true, allowed: true},
		{name: "invalid scheme", origin: "ftp://dashboard.example:9091", setOrigin: true},
		{name: "other port", origin: "http://dashboard.example:9092", setOrigin: true},
		{name: "null origin", origin: "null", setOrigin: true},
		{name: "empty origin", setOrigin: true},
		{name: "multiple origins", origin: "http://dashboard.example:9091", setOrigin: true, second: true},
		{name: "origin user info", origin: "http://user@dashboard.example:9091", setOrigin: true},
		{name: "origin path", origin: "http://dashboard.example:9091/path", setOrigin: true},
		{name: "cross site fetch", site: "cross-site"},
		{name: "cross site overrides origin", origin: "http://dashboard.example:9091", site: "cross-site", setOrigin: true},
	} {
		for _, endpoint := range []struct {
			method, path string
			management   bool
			want         int
		}{
			{http.MethodGet, "/mcp", false, http.StatusNoContent},
			{http.MethodPost, "/mcp", false, http.StatusNoContent},
			{http.MethodGet, "/api/v1/status", false, http.StatusNoContent},
			{http.MethodPost, "/api/v1/action", false, http.StatusNoContent},
			{http.MethodGet, aiTokensPath, true, http.StatusOK},
			{http.MethodPost, aiTokensPath, true, http.StatusCreated},
			{http.MethodDelete, aiTokensPath + "/unknown", true, http.StatusNotFound},
		} {
			t.Run(tc.name+"/"+endpoint.method+endpoint.path, func(t *testing.T) {
				r := aiTestRequest(endpoint.method, endpoint.path, `{"name":"origin test"}`)
				if tc.setOrigin {
					r.Header.Set("Origin", tc.origin)
				}
				if tc.second {
					r.Header.Add("Origin", "http://evil.example")
				}
				r.Header.Set("Sec-Fetch-Site", tc.site)
				w := httptest.NewRecorder()
				if endpoint.management {
					r.AddCookie(&http.Cookie{Name: "session_token", Value: session})
					s.withAuth(s.handleAITokens)(w, r)
				} else {
					r.Header.Set("Authorization", "bEaReR "+created.Token)
					s.withAIAuth(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })(w, r)
				}
				want := http.StatusForbidden
				if tc.allowed {
					want = endpoint.want
				}
				if w.Code != want {
					t.Errorf("status=%d want=%d body=%s", w.Code, want, w.Body.String())
				}
				aiTestHeaders(t, w)
			})
		}
	}
	// TLS requests match an HTTPS origin without trusting forwarding headers.
	r := httptest.NewRequest(http.MethodGet, "https://dashboard.example/mcp", nil)
	r.Header.Set("Origin", "https://dashboard.example")
	r.Header.Set("Authorization", "Bearer "+created.Token)
	w := httptest.NewRecorder()
	s.withAIAuth(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("same-origin HTTPS request rejected: %d", w.Code)
	}
}

func TestAIAuthBoundsBodyBeforeExecutingHandler(t *testing.T) {
	s, session, _ := newAIAuthTestServer(t)
	created := aiTestCreate(t, s, session, `{"name":"bounded"}`)
	for _, size := range []int{0, aiRequestBodyLimit, aiRequestBodyLimit + 1} {
		for _, unknownLength := range []bool{false, true} {
			t.Run(fmt.Sprintf("size=%d/unknown=%v", size, unknownLength), func(t *testing.T) {
				r := aiTestRequest(http.MethodPost, "/mcp", strings.Repeat("x", size))
				r.Header.Set("Authorization", "Bearer "+created.Token)
				if unknownLength {
					r.ContentLength = -1
				}
				called := false
				w := httptest.NewRecorder()
				s.withAIAuth(func(w http.ResponseWriter, r *http.Request) {
					called = true
					body, err := io.ReadAll(r.Body)
					if err != nil || len(body) != size {
						t.Errorf("middleware did not preserve body: len=%d error=%v", len(body), err)
					}
					if principal := aiPrincipalFromContext(r.Context()); principal.ID != created.ID || !principal.HasScope("read") || principal.HasScope("write") {
						t.Errorf("incorrect request principal: %+v", principal)
					}
					w.WriteHeader(http.StatusNoContent)
				})(w, r)
				if size > aiRequestBodyLimit {
					if w.Code != http.StatusRequestEntityTooLarge || called {
						t.Fatalf("oversized body executed: status=%d called=%v", w.Code, called)
					}
				} else if w.Code != http.StatusNoContent || !called {
					t.Fatalf("bounded body rejected: status=%d called=%v", w.Code, called)
				}
				aiTestHeaders(t, w)
			})
		}
	}
}

func TestAITokenMissingConfigPath(t *testing.T) {
	for _, variant := range []string{"nil config", "empty path", "blank path"} {
		t.Run(variant, func(t *testing.T) {
			s, session, _ := newAIAuthTestServer(t)
			s.cfgMu.Lock()
			switch variant {
			case "nil config":
				s.cfgSrc = nil
			case "empty path":
				s.cfgSrc.SetFilePath("")
			case "blank path":
				s.cfgSrc.SetFilePath(" \t ")
			}
			s.cfgMu.Unlock()
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
				path := aiTokensPath
				if method == http.MethodDelete {
					path += "/unknown"
				}
				w := aiTestManage(t, s, method, path, `{"name":"no location"}`, session)
				if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "config file path") {
					t.Errorf("%s without config path: %d %s", method, w.Code, w.Body.String())
				}
			}
			if w := aiTestAuthorize(t, s, "ep_"+strings.Repeat("0", 64)); w.Code != http.StatusServiceUnavailable {
				t.Fatalf("AI access without config path: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestAITokenCountLimitPrunesOnlyOnSuccessfulCreation(t *testing.T) {
	for _, days := range []int{30, 0} {
		t.Run(fmt.Sprint(days), func(t *testing.T) {
			s, session, path := newAIAuthTestServer(t)
			aiTestCreate(t, s, session, fmt.Sprintf(`{"name":"seed","expires_in_days":%d}`, days))
			seed := aiTestStoredTokens(t, s, path)[0]
			tokens := make([]aiStoredToken, aiTokenLimit)
			for i := range tokens {
				tokens[i] = seed
				tokens[i].ID = fmt.Sprintf("%016x", i+1)
			}
			aiTestSaveTokens(t, s, path, tokens)
			before := aiTestReadFile(t, path)
			w := aiTestManage(t, s, http.MethodPost, aiTokensPath, `{"name":"over limit"}`, session)
			if w.Code != http.StatusConflict || !bytes.Equal(before, aiTestReadFile(t, path)) {
				t.Fatalf("token cap not enforced atomically: %d %s", w.Code, w.Body.String())
			}
			tokens[0].NeverExpires = false
			tokens[0].ExpiresAt = time.Now().Add(-time.Hour)
			aiTestSaveTokens(t, s, path, tokens)
			created := aiTestCreate(t, s, session, `{"name":"replacement"}`)
			stored := aiTestStoredTokens(t, s, path)
			if len(stored) != aiTokenLimit || stored[len(stored)-1].ID != created.ID {
				t.Fatal("expired slot was not reused")
			}
			for _, record := range stored {
				if record.ID == tokens[0].ID {
					t.Fatal("expired token was retained")
				}
			}
			if !reflect.DeepEqual(stored[:len(stored)-1], tokens[1:]) {
				t.Fatal("creation changed active tokens while pruning")
			}
		})
	}
}

func TestAITokenCorruptAndOversizedStorageFailsClosed(t *testing.T) {
	s, session, path := newAIAuthTestServer(t)
	created := aiTestCreate(t, s, session, `{"name":"valid"}`)
	valid := aiTestReadFile(t, path)
	stored := aiTestStoredTokens(t, s, path)
	tests := map[string][]byte{
		"truncated":     []byte(`{"tokens":[`),
		"missing array": []byte(`{}`),
		"null array":    []byte(`{"tokens":null}`),
		"null file":     []byte(`null`),
		"exact limit":   append(append([]byte(nil), valid...), bytes.Repeat([]byte(" "), aiTokenFileLimit-len(valid))...),
		"over limit":    bytes.Repeat([]byte(" "), aiTokenFileLimit+1),
	}
	tokens := make([]aiStoredToken, aiTokenLimit+1)
	for i := range tokens {
		tokens[i] = stored[0]
		tokens[i].ID = fmt.Sprintf("%016x", i+1)
	}
	tests["too many records"], _ = json.Marshal(aiTokenFile{Tokens: tokens})
	invalid := stored[0]
	invalid.Digest = "not a digest"
	tests["invalid digest"], _ = json.Marshal(aiTokenFile{Tokens: []aiStoredToken{invalid}})
	invalid = stored[0]
	invalid.NeverExpires = true
	tests["unlimited with nonzero expiry"], _ = json.Marshal(aiTokenFile{Tokens: []aiStoredToken{invalid}})
	invalid = stored[0]
	invalid.ExpiresAt = time.Time{}
	tests["timed with zero expiry"], _ = json.Marshal(aiTokenFile{Tokens: []aiStoredToken{invalid}})
	var file struct {
		Tokens []map[string]json.RawMessage `json:"tokens"`
	}
	if err := json.Unmarshal(valid, &file); err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []bool{false, true} {
		if legacy {
			delete(file.Tokens[0], "never_expires")
		}
		for name, expiry := range map[string]json.RawMessage{
			"missing": nil,
			"null":    json.RawMessage(`null`),
			"zero":    json.RawMessage(`"0001-01-01T00:00:00Z"`),
		} {
			if expiry == nil {
				delete(file.Tokens[0], "expires_at")
			} else {
				file.Tokens[0]["expires_at"] = expiry
			}
			tests[fmt.Sprintf("legacy=%v/%s expiry", legacy, name)], _ = json.Marshal(file)
		}
	}
	for name, data := range tests {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
				endpoint := aiTokensPath
				if method == http.MethodDelete {
					endpoint += "/" + created.ID
				}
				w := aiTestManage(t, s, method, endpoint, `{"name":"no overwrite"}`, session)
				if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), path) {
					t.Errorf("unsafe storage error: %d %s", w.Code, w.Body.String())
				}
			}
			if w := aiTestAuthorize(t, s, created.Token); w.Code != http.StatusServiceUnavailable {
				t.Errorf("corrupt storage accepted: %d", w.Code)
			}
			if !bytes.Equal(data, aiTestReadFile(t, path)) {
				t.Fatal("unreadable storage was overwritten")
			}
		})
	}
}

func TestAITokenWriteFailurePreservesValidState(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix directory permissions and an unprivileged user")
	}
	s, session, path := newAIAuthTestServer(t)
	created := aiTestCreate(t, s, session, `{"name":"still valid"}`)
	tokens := aiTestStoredTokens(t, s, path)
	expired := tokens[0]
	expired.ID = "0000000000000000"
	expired.ExpiresAt = time.Now().Add(-time.Hour)
	aiTestSaveTokens(t, s, path, append(tokens, expired))
	before := aiTestReadFile(t, path)
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		endpoint := aiTokensPath
		if method == http.MethodDelete {
			endpoint += "/" + created.ID
		}
		w := aiTestManage(t, s, method, endpoint, `{"name":"not persisted"}`, session)
		if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), dir) || strings.Contains(w.Body.String(), "permission denied") || strings.Contains(w.Body.String(), "ep_") {
			t.Errorf("write failure not safely reported: %d %s", w.Code, w.Body.String())
		}
		if !bytes.Equal(before, aiTestReadFile(t, path)) {
			t.Fatal("failed write revoked or pruned valid storage")
		}
		if w := aiTestAuthorize(t, s, created.Token); w.Code != http.StatusOK {
			t.Fatalf("failed write invalidated existing token: %d", w.Code)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".ai-tokens-") {
			t.Error("failed persistence leaked a temporary file")
		}
	}
}

func TestAITokenAtomicRenameFailureCleansTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "existing-directory")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(path, "sentinel")
	if err := os.WriteFile(sentinel, []byte("preserve"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeAITokens(path, []aiStoredToken{}); err == nil {
		t.Fatal("renaming over a directory unexpectedly succeeded")
	}
	if string(aiTestReadFile(t, sentinel)) != "preserve" {
		t.Fatal("rename failure modified the destination")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary file leaked after rename failure: %v, %v", entries, err)
	}
}

func TestAITokenManagementUsesBrowserAuthWrapper(t *testing.T) {
	s, session, _ := newAIAuthTestServer(t)
	created := aiTestCreate(t, s, session, `{"name":"managed"}`)
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		path := aiTokensPath
		if method == http.MethodDelete {
			path += "/" + created.ID
		}
		if w := aiTestManage(t, s, method, path, "", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s: %d %s", method, w.Code, w.Body.String())
		}
	}
	// Passwordless deployments can inspect and revoke metadata through withAuth,
	// but cannot mint or authenticate AI credentials.
	s.cfgMu.Lock()
	s.setPasswordLocked("")
	s.cfgMu.Unlock()
	w := aiTestManage(t, s, http.MethodGet, aiTokensPath, "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), created.ID) {
		t.Fatalf("passwordless list: %d %s", w.Code, w.Body.String())
	}
	w = aiTestManage(t, s, http.MethodDelete, aiTokensPath+"/"+created.ID, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("passwordless revoke: %d %s", w.Code, w.Body.String())
	}
}

func TestAITokenMethodAndPathValidation(t *testing.T) {
	s, session, _ := newAIAuthTestServer(t)
	for _, tc := range []struct {
		method, path, allow string
		status              int
	}{
		{http.MethodPut, aiTokensPath, "GET, POST", http.StatusMethodNotAllowed},
		{http.MethodDelete, aiTokensPath, "GET, POST", http.StatusMethodNotAllowed},
		{http.MethodPost, aiTokensPath + "/id", "DELETE", http.StatusMethodNotAllowed},
		{http.MethodGet, aiTokensPath + "/id", "DELETE", http.StatusMethodNotAllowed},
		{http.MethodDelete, aiTokensPath + "/", "", http.StatusNotFound},
		{http.MethodDelete, aiTokensPath + "/one/two", "", http.StatusNotFound},
		{http.MethodDelete, "/other", "", http.StatusNotFound},
	} {
		w := aiTestManage(t, s, tc.method, tc.path, "", session)
		if w.Code != tc.status || w.Header().Get("Allow") != tc.allow {
			t.Errorf("%s %s: status=%d allow=%q", tc.method, tc.path, w.Code, w.Header().Get("Allow"))
		}
	}
}

func TestAITokenConcurrentCreationDoesNotLoseUpdates(t *testing.T) {
	s, session, path := newAIAuthTestServer(t)
	const count = 20
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := aiTestManage(t, s, http.MethodPost, aiTokensPath, fmt.Sprintf(`{"name":"agent-%d"}`, i), session)
			if w.Code != http.StatusCreated {
				t.Errorf("concurrent create: %d %s", w.Code, w.Body.String())
			}
		}(i)
	}
	wg.Wait()
	stored := aiTestStoredTokens(t, s, path)
	if len(stored) != count {
		t.Fatalf("lost concurrent updates: got %d want %d", len(stored), count)
	}
	ids := make(map[string]bool)
	for _, token := range stored {
		if ids[token.ID] {
			t.Fatal("duplicate token ID")
		}
		ids[token.ID] = true
	}
}
