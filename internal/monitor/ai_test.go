package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"easy_proxies/internal/config"
	"easy_proxies/internal/routing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newAIToolTestServer(t *testing.T) *Server {
	t.Helper()
	cfg, _ := loadProxySettingsFixture(t)
	cfg.Management.Password = "ai-test-management-password"
	s, _ := newProxySessionTestServer(t, cfg)
	s.logger = log.New(io.Discard, "", 0)
	return s
}

func aiTestHTTPRequest(t *testing.T, s *Server, token, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "http://dashboard.example:9091"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(w, r)
	return w
}

func aiTestToken(t *testing.T, s *Server, scopes ...string) string {
	t.Helper()
	session, err := s.createSession()
	if err != nil {
		t.Fatal(err)
	}
	body := aiTestJSON(t, map[string]any{"name": "operation tests", "scopes": scopes})
	w := aiTestHTTPRequest(t, s, session.Token, http.MethodPost, "/api/ai/tokens", body)
	if w.Code != http.StatusCreated {
		t.Fatalf("create fixture token: %d %s", w.Code, w.Body.String())
	}
	token, _ := decodeProxyResponse(t, w)["token"].(string)
	if token == "" {
		t.Fatal("fixture token is empty")
	}
	return token
}

func aiTestJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func aiTestObject(t *testing.T, value any) map[string]any {
	t.Helper()
	var result map[string]any
	if err := json.Unmarshal([]byte(aiTestJSON(t, value)), &result); err != nil || result == nil {
		t.Fatalf("expected JSON object, got %#v: %v", value, err)
	}
	return result
}

func aiToolPrincipalRequest(ctx context.Context) *http.Request {
	principal := aiPrincipal{ID: "operation-test", Scopes: []string{"read", "write", "secrets"}}
	ctx = context.WithValue(ctx, aiPrincipalContextKey{}, principal)
	return httptest.NewRequest(http.MethodPost, "http://dashboard.example:9091/api/v1/tools/test", nil).WithContext(ctx)
}

func aiTestCall(t *testing.T, s *Server, name, args string) map[string]any {
	t.Helper()
	data, failure := s.callAITool(aiToolPrincipalRequest(t.Context()), name, json.RawMessage(args))
	if failure != nil {
		t.Fatalf("%s(%s): status=%d error=%+v", name, args, failure.status, failure)
	}
	return aiTestObject(t, data)
}

func aiTestRESTData(t *testing.T, s *Server, token, name, args string) map[string]any {
	t.Helper()
	w := aiTestHTTPRequest(t, s, token, http.MethodPost, "/api/v1/tools/"+name, args)
	if w.Code != http.StatusOK {
		t.Fatalf("REST %s: %d %s", name, w.Code, w.Body.String())
	}
	body := decodeProxyResponse(t, w)
	if body["success"] != true {
		t.Fatalf("REST success envelope: %v", body)
	}
	return aiTestObject(t, body["data"])
}

func aiTestRESTError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status=%d, want %d: %s", w.Code, status, w.Body.String())
	}
	body := decodeProxyResponse(t, w)
	failure := aiTestObject(t, body["error"])
	if body["success"] != false || failure["code"] != code || failure["message"] == "" {
		t.Fatalf("invalid error envelope: %v", body)
	}
	return failure
}

type aiTestBearerTransport struct {
	base  http.RoundTripper
	token string
}

func (tr aiTestBearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	request := r.Clone(r.Context())
	request.Header.Set("Authorization", "Bearer "+tr.token)
	return tr.base.RoundTrip(request)
}

func aiTestMCPClient(t *testing.T, server *httptest.Server, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "ai-integration-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: server.URL + "/mcp",
		HTTPClient: &http.Client{Transport: aiTestBearerTransport{
			base: server.Client().Transport, token: token,
		}, Timeout: 10 * time.Second},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err != nil {
		t.Fatalf("MCP initialize: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	initialized := session.InitializeResult()
	if initialized == nil || initialized.ServerInfo.Name != "easy_proxies" || initialized.ProtocolVersion == "" {
		t.Fatalf("unexpected initialize result: %+v", initialized)
	}
	return session
}

func aiTestMCPResult(t *testing.T, result *mcp.CallToolResult) map[string]any {
	t.Helper()
	if result == nil || len(result.Content) != 1 {
		t.Fatalf("expected one JSON text content block: %+v", result)
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content type = %T", result.Content[0])
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(text.Text), &decoded); err != nil {
		t.Fatalf("text content is not JSON: %v", err)
	}
	structured := aiTestObject(t, result.StructuredContent)
	if !reflect.DeepEqual(decoded, structured) {
		t.Fatalf("text and structuredContent disagree: %v / %v", decoded, structured)
	}
	return structured
}

func aiTestNoSecrets(t *testing.T, value any) {
	t.Helper()
	var visit func(any)
	visit = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			for key, child := range v {
				if slices.Contains([]string{"uri", "password", "username", "last_error", "error", "refresh_error", "subscriptions"}, key) {
					t.Errorf("secret/diagnostic key %q remains in response", key)
				}
				visit(child)
			}
		case []any:
			for _, child := range v {
				visit(child)
			}
		}
	}
	visit(value)
	if strings.Contains(aiTestJSON(t, value), "SENSITIVE-MARKER") {
		t.Error("response leaked a credential or raw diagnostic")
	}
}

type aiTestNodeManager struct {
	nodes     []config.NodeConfig
	list      func(context.Context) ([]config.NodeConfig, error)
	delete    func(context.Context, string) error
	reload    func(context.Context) error
	deleted   []string
	updated   string
	written   config.NodeConfig
	mutations int
}

func (m *aiTestNodeManager) ListConfigNodes(ctx context.Context) ([]config.NodeConfig, error) {
	if m.list != nil {
		return m.list(ctx)
	}
	return slices.Clone(m.nodes), nil
}
func (m *aiTestNodeManager) CreateNode(_ context.Context, node config.NodeConfig) (config.NodeConfig, error) {
	m.mutations++
	m.written = node
	return node, nil
}
func (m *aiTestNodeManager) UpdateNode(_ context.Context, name string, node config.NodeConfig) (config.NodeConfig, error) {
	m.mutations++
	m.updated, m.written = name, node
	return node, nil
}
func (m *aiTestNodeManager) DeleteNode(ctx context.Context, name string) error {
	if m.delete != nil {
		return m.delete(ctx, name)
	}
	m.mutations++
	m.deleted = append(m.deleted, name)
	return nil
}
func (m *aiTestNodeManager) TriggerReload(ctx context.Context) error {
	if m.reload != nil {
		return m.reload(ctx)
	}
	m.mutations++
	return nil
}

func TestAIToolCatalogAndMCPRuntime(t *testing.T) {
	s := newAIToolTestServer(t)
	manager := &aiTestNodeManager{}
	s.SetNodeManager(manager)
	readToken := aiTestToken(t, s, "read")
	fullToken := aiTestToken(t, s, "read", "write", "secrets")
	server := httptest.NewServer(s.srv.Handler)
	t.Cleanup(server.Close)

	wantScopes := map[string]string{}
	for _, name := range strings.Fields("get_status list_nodes get_node list_config_nodes get_settings get_subscription_status get_subscription_config list_sessions get_version") {
		wantScopes[name] = "read"
	}
	for _, name := range strings.Fields("update_settings create_node update_node delete_node probe_node probe_nodes blacklist_node release_node update_subscription_config refresh_subscription reload_core delete_session clear_sessions update_image rollback_update") {
		wantScopes[name] = "write"
	}
	for _, name := range strings.Fields("get_subscription_urls get_proxy_link export_proxies get_logs") {
		wantScopes[name] = "secrets"
	}
	if len(s.aiTools) != 28 {
		t.Fatalf("registry contains %d tools, want 28", len(s.aiTools))
	}
	seen := map[string]bool{}
	for _, tool := range s.aiTools {
		if seen[tool.Name] || wantScopes[tool.Name] != tool.Scope || tool.resolved == nil {
			t.Errorf("invalid registry entry: %+v", tool)
		}
		seen[tool.Name] = true
		if tool.InputSchema["additionalProperties"] != false {
			t.Errorf("%s permits unknown fields", tool.Name)
		}
	}

	for _, tc := range []struct {
		name, token string
		count       int
	}{{"read-only", readToken, 9}, {"all-scopes", fullToken, 28}} {
		t.Run(tc.name, func(t *testing.T) {
			w := aiTestHTTPRequest(t, s, tc.token, http.MethodGet, "/api/v1/tools", "")
			if w.Code != http.StatusOK {
				t.Fatalf("catalog: %d %s", w.Code, w.Body.String())
			}
			catalog := decodeProxyResponse(t, w)["tools"].([]any)
			if len(catalog) != tc.count {
				t.Fatalf("REST catalog size=%d, want %d", len(catalog), tc.count)
			}
			session := aiTestMCPClient(t, server, tc.token)
			listed, err := session.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatalf("MCP tools/list: %v", err)
			}
			if len(listed.Tools) != tc.count || listed.NextCursor != "" {
				t.Fatalf("MCP catalog: %+v", listed)
			}
			byName := map[string]*mcp.Tool{}
			for _, tool := range listed.Tools {
				byName[tool.Name] = tool
			}
			for _, item := range catalog {
				rest := item.(map[string]any)
				name := rest["name"].(string)
				tool := byName[name]
				if tool == nil {
					t.Fatalf("MCP omitted REST tool %s", name)
				}
				if tc.name == "read-only" && rest["scope"] != "read" {
					t.Errorf("read-only catalog exposes %s", name)
				}
				if !reflect.DeepEqual(aiTestObject(t, tool.InputSchema), rest["inputSchema"]) {
					t.Errorf("%s schemas differ across transports", name)
				}
				if tool.Annotations == nil || tool.Annotations.ReadOnlyHint != (rest["scope"] != "write") || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint != rest["destructive"] {
					t.Errorf("%s annotations disagree with registry: %+v", name, tool.Annotations)
				}
			}
			for _, name := range []string{"get_status", "list_nodes", "get_settings"} {
				result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
				if err != nil || result.IsError {
					t.Fatalf("MCP %s: %+v %v", name, result, err)
				}
				data := aiTestMCPResult(t, result)
				rest := aiTestRESTData(t, s, tc.token, name, `{}`)
				if !reflect.DeepEqual(data, rest) {
					t.Errorf("%s REST/MCP results disagree: %v / %v", name, data, rest)
				}
			}
			if tc.name == "read-only" {
				for _, name := range []string{"delete_node", "reload_core", "export_proxies", "get_subscription_urls", "get_logs", "../../api/reload"} {
					result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{"confirm": true, "name": "victim"}})
					if err == nil && (result == nil || !result.IsError) {
						t.Errorf("malicious MCP call %s succeeded: %+v", name, result)
					}
				}
			}
		})
	}
	if manager.mutations != 0 {
		t.Fatalf("catalog or denied calls mutated state %d times", manager.mutations)
	}
}

func TestAIToolStrictSchemaValidation(t *testing.T) {
	s := newAIToolTestServer(t)
	token := aiTestToken(t, s, "read", "write", "secrets")
	manager := &aiTestNodeManager{}
	s.SetNodeManager(manager)
	cases := []struct{ name, args string }{
		{"get_status", `{"unknown":true}`}, {"get_status", `null`}, {"get_status", `[]`},
		{"get_status", `true`}, {"get_status", `"object"`}, {"get_status", `{}` + ` {}`},
		{"get_status", `{}` + ` trailing`}, {"get_status", `{`},
		{"list_nodes", `{"limit":null}`}, {"list_nodes", `{"limit":"50"}`},
		{"list_nodes", `{"limit":0}`}, {"list_nodes", `{"limit":201}`}, {"list_nodes", `{"limit":1.5}`},
		{"list_nodes", `{"offset":-1}`}, {"list_nodes", `{"offset":1000001}`}, {"list_nodes", `{"offset":0.5}`},
		{"list_nodes", `{"status":"secret"}`}, {"list_nodes", `{"sort":"uri"}`}, {"list_nodes", `{"region":4}`},
		{"get_node", `{}`}, {"get_node", `{"tag":null}`}, {"get_node", `{"tag":""}`},
		{"list_config_nodes", `{"limit":201}`}, {"list_sessions", `{"offset":-1}`},
		{"update_settings", `{"confirm":true,"settings":null}`},
		{"update_settings", `{"confirm":true,"settings":{"pool":{"unexpected":true}}}`},
		{"update_settings", `{"confirm":true,"settings":{"management":{"password":"changed"}}}`},
		{"update_settings", `{"confirm":true,"settings":{"pool":{"failure_threshold":"3"}}}`},
		{"update_settings", `{"confirm":true,"settings":{"pool":{"mode":"invalid"}}}`},
		{"update_settings", `{"confirm":true,"settings":{"sticky":{"session_enabled":null}}}`},
		{"create_node", `{"confirm":true,"node":{"name":"one"}}`},
		{"create_node", `{"confirm":true,"node":{"name":"one","uri":"http://proxy","port":65536}}`},
		{"create_node", `{"confirm":true,"node":{"name":"one","uri":"http://proxy","extra":1}}`},
		{"probe_nodes", `{"tags":[]}`}, {"probe_nodes", `{"tags":["one","one"]}`},
		{"probe_nodes", `{"tags":[null]}`}, {"probe_nodes", `{"tags":[123]}`},
		{"probe_nodes", `{"tags":["one"],"target":"http://arbitrary.invalid"}`},
		{"export_proxies", `{"all":"true"}`}, {"get_logs", `{"lines":201}`},
		{"get_version", `{"unexpected":true}`}, {"get_version", `{"refresh":"yes"}`},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%02d_%s", i, tc.name), func(t *testing.T) {
			w := aiTestHTTPRequest(t, s, token, http.MethodPost, "/api/v1/tools/"+tc.name, tc.args)
			aiTestRESTError(t, w, http.StatusBadRequest, "invalid_arguments")
		})
	}
	validDestructiveArgs := map[string]map[string]any{
		"update_settings": {"settings": map[string]any{}},
		"create_node":     {"node": map[string]any{"name": "one", "uri": "http://proxy"}},
		"update_node":     {"name": "one", "node": map[string]any{"name": "two", "uri": "http://proxy"}},
		"delete_node":     {"name": "one"}, "blacklist_node": {"tag": "one"},
		"update_subscription_config": {"subscriptions": []string{}, "enabled": false, "interval": "5m"},
		"refresh_subscription":       {}, "reload_core": {}, "delete_session": {"id": "one"}, "clear_sessions": {},
		"update_image": {}, "rollback_update": {},
	}
	for _, tool := range s.aiTools {
		if !tool.Destructive {
			continue
		}
		args, ok := validDestructiveArgs[tool.Name]
		if !ok {
			t.Fatalf("missing confirmation test for %s", tool.Name)
		}
		for _, confirm := range []any{nil, false, "true", 1} {
			if confirm != nil {
				args["confirm"] = confirm
			}
			w := aiTestHTTPRequest(t, s, token, http.MethodPost, "/api/v1/tools/"+tool.Name, aiTestJSON(t, args))
			aiTestRESTError(t, w, http.StatusBadRequest, "invalid_arguments")
		}
	}
	if manager.mutations != 0 {
		t.Errorf("invalid arguments reached management operations %d times", manager.mutations)
	}
	// The direct dispatcher also validates instead of depending on an HTTP decoder.
	for _, raw := range []string{`null`, `[]`, `{"limit":201}`} {
		_, failure := s.callAITool(aiToolPrincipalRequest(t.Context()), "list_nodes", json.RawMessage(raw))
		if failure == nil || failure.status != 400 || failure.Code != "invalid_arguments" {
			t.Errorf("direct validation of %s: %+v", raw, failure)
		}
	}
}

func aiTestRegisterSnapshot(s *Server, snapshot Snapshot) *EntryHandle {
	handle := s.mgr.Register(snapshot.NodeInfo)
	handle.ref.mu.Lock()
	handle.ref.initialCheckDone = snapshot.InitialCheckDone
	handle.ref.available = snapshot.Available
	handle.ref.blacklist = snapshot.Blacklisted
	handle.ref.lastProbe = time.Duration(snapshot.LastLatencyMs) * time.Millisecond
	handle.ref.lastError = snapshot.LastError
	handle.ref.timeline = snapshot.Timeline
	handle.ref.mu.Unlock()
	handle.ref.active.Store(snapshot.ActiveConnections)
	return handle
}

func aiTestTags(t *testing.T, page map[string]any) []string {
	t.Helper()
	items, ok := page["items"].([]any)
	if !ok {
		t.Fatalf("items must be an array: %v", page)
	}
	tags := make([]string, len(items))
	for i, item := range items {
		tags[i] = item.(map[string]any)["tag"].(string)
	}
	return tags
}

func TestAIListNodesPaginationAndRedaction(t *testing.T) {
	s := newAIToolTestServer(t)
	for i := 204; i >= 0; i-- {
		aiTestRegisterSnapshot(s, Snapshot{
			NodeInfo:  NodeInfo{Tag: fmt.Sprintf("tag-%03d", i), Name: fmt.Sprintf("node-%03d", i), URI: "http://user:SENSITIVE-MARKER@proxy.invalid"},
			LastError: "dial http://SENSITIVE-MARKER@proxy.invalid failed",
			Timeline:  []TimelineEvent{{Error: "SENSITIVE-MARKER", Success: false}},
		})
	}
	for _, tc := range []struct {
		args                  string
		offset, limit, length int
		more                  bool
	}{
		{`{}`, 0, 50, 50, true}, {`{"limit":200}`, 0, 200, 200, true},
		{`{"offset":200,"limit":200}`, 200, 200, 5, false},
		{`{"offset":1000000}`, 1000000, 50, 0, false},
	} {
		page := aiTestCall(t, s, "list_nodes", tc.args)
		tags := aiTestTags(t, page)
		if len(tags) != tc.length || page["total"] != float64(205) || page["offset"] != float64(tc.offset) || page["limit"] != float64(tc.limit) || page["has_more"] != tc.more {
			t.Fatalf("bad page for %s: %v", tc.args, page)
		}
		if tc.more && page["next_offset"] != float64(tc.offset+tc.length) {
			t.Errorf("bad next_offset: %v", page)
		}
		if !tc.more {
			if _, ok := page["next_offset"]; ok {
				t.Error("final page has next_offset")
			}
		}
		for i, tag := range tags {
			if tag != fmt.Sprintf("tag-%03d", tc.offset+i) {
				t.Errorf("default name sorting at %d: %s", i, tag)
			}
			item := page["items"].([]any)[i].(map[string]any)
			if _, ok := item["timeline"]; ok || item["has_error"] != true {
				t.Errorf("list diagnostics should be summarized: %v", item)
			}
		}
		aiTestNoSecrets(t, page)
	}
	one := aiTestCall(t, s, "get_node", `{"tag":"tag-000"}`)
	if len(one["timeline"].([]any)) != 1 || one["has_error"] != true {
		t.Fatalf("node details lost sanitized diagnostics: %v", one)
	}
	aiTestNoSecrets(t, one)
	if s.mgr.Snapshot()[0].URI == "" {
		t.Error("redaction mutated manager data")
	}
}

func TestAIListNodesFiltersSortingAndStatus(t *testing.T) {
	s := newAIToolTestServer(t)
	for _, snapshot := range []Snapshot{
		{NodeInfo: NodeInfo{Tag: "fast-b", Name: "Bravo", Region: "us"}, InitialCheckDone: true, Available: true, LastLatencyMs: 5, ActiveConnections: 2},
		{NodeInfo: NodeInfo{Tag: "fast-a", Name: "Bravo", Region: "us"}, InitialCheckDone: true, Available: true, LastLatencyMs: 5, ActiveConnections: 3},
		{NodeInfo: NodeInfo{Tag: "slow", Name: "Alpha", Region: "jp"}, InitialCheckDone: true, Available: true, LastLatencyMs: 20},
		{NodeInfo: NodeInfo{Tag: "blocked", Name: "Blocked", Region: "us"}, InitialCheckDone: true, Available: true, Blacklisted: true, LastLatencyMs: 1},
		{NodeInfo: NodeInfo{Tag: "offline", Name: "Offline", Region: "jp"}, InitialCheckDone: true, LastLatencyMs: 1},
		{NodeInfo: NodeInfo{Tag: "pending", Name: "Pending"}, Available: true, LastLatencyMs: 1},
	} {
		aiTestRegisterSnapshot(s, snapshot)
	}
	for _, tc := range []struct {
		args string
		want []string
	}{
		{`{}`, []string{"slow", "blocked", "fast-a", "fast-b", "offline", "pending"}},
		{`{"sort":"latency"}`, []string{"fast-a", "fast-b", "slow", "blocked", "offline", "pending"}},
		{`{"region":"US","status":"healthy","query":"BRAVO"}`, []string{"fast-a", "fast-b"}},
		{`{"query":"FAST-A"}`, []string{"fast-a"}},
		{`{"status":"blacklisted"}`, []string{"blocked"}},
		{`{"status":"unavailable"}`, []string{"offline", "pending"}},
		{`{"region":"unknown"}`, []string{}},
	} {
		if got := aiTestTags(t, aiTestCall(t, s, "list_nodes", tc.args)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s tags=%v, want %v", tc.args, got, tc.want)
		}
	}
	s.mgr.probeSweepActive.Store(1)
	s.mgr.probeSweepDone.Store(3)
	s.mgr.probeSweepTotal.Store(6)
	s.mgr.probeSweepOK.Store(2)
	s.mgr.probeSweepFail.Store(1)
	status := aiTestCall(t, s, "get_status", `{}`)
	want := aiTestObject(t, map[string]any{
		"total_nodes": 6, "healthy_nodes": 3, "blacklisted_nodes": 1, "pending_nodes": 1, "active_connections": 5,
		"regions":     map[string]int{"us": 3, "jp": 2, "other": 1},
		"probe_sweep": map[string]any{"active": true, "done": 3, "total": 6, "available": 2, "failed": 1},
	})
	if !reflect.DeepEqual(status, want) {
		t.Errorf("status=%v, want %v", status, want)
	}
}

func TestAIConfigNodesForwardingAndRedaction(t *testing.T) {
	s := newAIToolTestServer(t)
	token := aiTestToken(t, s, "read", "write")
	manager := &aiTestNodeManager{nodes: []config.NodeConfig{
		{Name: "Zulu", URI: "http://SENSITIVE-MARKER@proxy.invalid", Username: "SENSITIVE-MARKER", Password: "SENSITIVE-MARKER", Port: 2002},
		{Name: "Alpha", URI: "http://SENSITIVE-MARKER@proxy.invalid", Port: 2001},
	}}
	s.SetNodeManager(manager)
	page := aiTestRESTData(t, s, token, "list_config_nodes", `{"limit":1}`)
	if page["total"] != float64(2) || page["has_more"] != true || page["items"].([]any)[0].(map[string]any)["name"] != "Alpha" {
		t.Errorf("configured node sorting/pagination: %v", page)
	}
	aiTestNoSecrets(t, page)
	for _, name := range []string{"Tokyo / premium", "literal%2Fname", "节点 ?#%+", "../folder/node"} {
		aiTestRESTData(t, s, token, "delete_node", aiTestJSON(t, map[string]any{"name": name, "confirm": true}))
		if manager.deleted[len(manager.deleted)-1] != name {
			t.Errorf("delete forwarded %q, want %q", manager.deleted[len(manager.deleted)-1], name)
		}
	}
	node := map[string]any{"name": "renamed", "uri": "http://SENSITIVE-MARKER@proxy.invalid", "username": "SENSITIVE-MARKER", "password": "SENSITIVE-MARKER", "port": 4321}
	for _, tool := range []string{"create_node", "update_node"} {
		args := map[string]any{"node": node, "confirm": true}
		if tool == "update_node" {
			args["name"] = "old /%2F?#名"
		}
		result := aiTestRESTData(t, s, token, tool, aiTestJSON(t, args))
		aiTestNoSecrets(t, result)
		if manager.written.URI != node["uri"] || manager.written.Password != node["password"] || manager.written.Port != 4321 {
			t.Errorf("%s dropped input credentials/port: %+v", tool, manager.written)
		}
	}
	if manager.updated != "old /%2F?#名" {
		t.Errorf("update forwarded incorrectly decoded name %q", manager.updated)
	}
}

func TestAISettingsRedactionAndPartialPoolUpdate(t *testing.T) {
	s := newAIToolTestServer(t)
	s.cfgSrc.Listener.Password = "SENSITIVE-MARKER"
	s.cfgSrc.MultiPort.Password = "SENSITIVE-MARKER"
	s.cfgSrc.Management.ProbeTarget = "https://SENSITIVE-MARKER@probe.invalid"
	s.cfg.ProbeTarget = s.cfgSrc.Management.ProbeTarget
	settings := aiTestCall(t, s, "get_settings", `{}`)
	aiTestNoSecrets(t, settings)
	if _, exists := settings["probe_target"]; exists {
		t.Error("read-only settings exposed credential-bearing probe target")
	}
	before := s.cfgSrc.SettingsSnapshot()
	result := aiTestCall(t, s, "update_settings", `{"confirm":true,"settings":{"pool":{"blacklist_failed_pin":false},"sticky":{"session_enabled":true}}}`)
	aiTestNoSecrets(t, result)
	if result["need_reload"] != true {
		t.Errorf("settings update did not advertise reload requirement: %v", result)
	}
	loaded, err := config.Load(s.cfgSrc.FilePath())
	if err != nil {
		t.Fatal(err)
	}
	wantPool := before.Pool
	pin := false
	wantPool.BlacklistFailedPin = &pin
	if !reflect.DeepEqual(loaded.Pool, wantPool) || !reflect.DeepEqual(s.cfgSrc.Pool, wantPool) {
		t.Errorf("partial pool update lost omitted fields: live=%+v disk=%+v want=%+v", s.cfgSrc.Pool, loaded.Pool, wantPool)
	}
	wantSticky := before.Sticky
	enabled := true
	wantSticky.SessionEnabled = &enabled
	if !reflect.DeepEqual(loaded.Sticky, wantSticky) || !reflect.DeepEqual(s.cfgSrc.Sticky, wantSticky) {
		t.Errorf("partial sticky update lost omitted fields: live=%+v disk=%+v want=%+v", s.cfgSrc.Sticky, loaded.Sticky, wantSticky)
	}
	if loaded.Listener != before.Listener || !reflect.DeepEqual(loaded.Management, before.Management) || loaded.ExternalIP != before.ExternalIP {
		t.Errorf("AI settings patch changed omitted credentials or settings: listener=%+v want=%+v management=%+v want=%+v external_ip=%q want=%q", loaded.Listener, before.Listener, loaded.Management, before.Management, loaded.ExternalIP, before.ExternalIP)
	}
	aiTestCall(t, s, "update_settings", `{"confirm":true,"settings":{"pool":{"mode":"random"}}}`)
	if s.cfgSrc.Pool.Mode != "random" || s.cfgSrc.Pool.FailureThreshold != before.Pool.FailureThreshold || s.cfgSrc.Pool.BlacklistFailedPinOrDefault() {
		t.Errorf("second partial pool update reset omitted fields: %+v", s.cfgSrc.Pool)
	}
}

func TestAIProbeNodesBoundsAndNoArbitraryTargets(t *testing.T) {
	s := newAIToolTestServer(t)
	var calls, active, maximum atomic.Int32
	started := make(chan struct{}, 20)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	tags := make([]string, 20)
	for i := range tags {
		tag := fmt.Sprintf("tag-%02d", 19-i)
		tags[i] = tag
		handle := s.mgr.Register(NodeInfo{Tag: tag})
		handle.SetProbe(func(ctx context.Context) (time.Duration, error) {
			calls.Add(1)
			count := active.Add(1)
			defer active.Add(-1)
			for old := maximum.Load(); count > old && !maximum.CompareAndSwap(old, count); old = maximum.Load() {
			}
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
			if tag == "tag-05" {
				return 0, errors.New("SENSITIVE-MARKER upstream URI")
			}
			return 500 * time.Microsecond, nil
		})
	}
	for _, tc := range []struct {
		tags []string
		code string
	}{
		{append(slices.Clone(tags), "http://arbitrary.invalid"), "invalid_arguments"},
		{[]string{tags[0], "http://arbitrary.invalid"}, "node_not_found"},
		{[]string{tags[0], "missing"}, "node_not_found"},
	} {
		_, failure := s.callAITool(aiToolPrincipalRequest(t.Context()), "probe_nodes", json.RawMessage(aiTestJSON(t, map[string]any{"tags": tc.tags})))
		if failure == nil || failure.Code != tc.code {
			t.Fatalf("probe preflight: %+v, want %s", failure, tc.code)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("rejected probe batch performed work before validating all tags")
	}
	type outcome struct {
		data any
		err  *aiError
	}
	done := make(chan outcome, 1)
	request := aiToolPrincipalRequest(t.Context())
	args := json.RawMessage(aiTestJSON(t, map[string]any{"tags": tags}))
	go func() {
		data, failure := s.callAITool(request, "probe_nodes", args)
		done <- outcome{data, failure}
	}()
	for range 4 {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("probe workers did not start")
		}
	}
	select {
	case <-started:
		t.Fatal("probe_nodes started more than four concurrent callbacks")
	case <-time.After(30 * time.Millisecond):
	}
	unblock()
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatal(result.err)
		}
		data := aiTestObject(t, result.data)
		results := data["results"].([]any)
		if data["total"] != float64(20) || len(results) != 20 || calls.Load() != 20 || maximum.Load() > 4 || active.Load() != 0 {
			t.Fatalf("batch counts total=%v calls=%d max=%d active=%d", data["total"], calls.Load(), maximum.Load(), active.Load())
		}
		for i, value := range results {
			item := value.(map[string]any)
			if item["tag"] != tags[i] || item["success"] != (tags[i] != "tag-05") {
				t.Errorf("unordered or incorrect probe result: %v", item)
			}
			if tags[i] == "tag-05" {
				if item["error"] != "probe failed" {
					t.Errorf("probe failure not sanitized: %v", item)
				}
			} else if item["latency_ms"] != float64(1) {
				t.Errorf("sub-millisecond latency not rounded up: %v", item)
			}
		}
		if strings.Contains(aiTestJSON(t, data), "SENSITIVE-MARKER") {
			t.Error("probe batch leaked raw error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probe batch did not finish")
	}
}

func TestAIProbeNodesCancellationStopsQueuedWork(t *testing.T) {
	s := newAIToolTestServer(t)
	started, stopped := make(chan struct{}, 20), make(chan struct{}, 20)
	var calls atomic.Int32
	tags := make([]string, 20)
	for i := range tags {
		tags[i] = fmt.Sprintf("cancel-%d", i)
		s.mgr.Register(NodeInfo{Tag: tags[i]}).SetProbe(func(ctx context.Context) (time.Duration, error) {
			calls.Add(1)
			started <- struct{}{}
			<-ctx.Done()
			stopped <- struct{}{}
			return 0, ctx.Err()
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := aiToolPrincipalRequest(ctx)
	raw := json.RawMessage(aiTestJSON(t, map[string]any{"tags": tags}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.callAITool(r, "probe_nodes", raw)
	}()
	for range 4 {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("probe did not start")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not stop the batch")
	}
	for range 4 {
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Fatal("probe callback did not receive cancellation")
		}
	}
	if calls.Load() != 4 || len(s.aiSlots) != 0 {
		t.Errorf("cancellation started queued probes or leaked a slot: calls=%d slots=%d", calls.Load(), len(s.aiSlots))
	}
}

func TestAISharedErrorsAcrossRESTAndMCP(t *testing.T) {
	s := newAIToolTestServer(t)
	token := aiTestToken(t, s, "read", "write", "secrets")
	readToken := aiTestToken(t, s, "read")
	server := httptest.NewServer(s.srv.Handler)
	t.Cleanup(server.Close)
	session := aiTestMCPClient(t, server, token)
	manager := &aiTestNodeManager{}
	s.SetNodeManager(manager)
	for _, tc := range []struct {
		label, tool, args, code string
		status                  int
		setup                   func()
	}{
		{"schema", "list_nodes", `{"limit":201}`, "invalid_arguments", 400, nil},
		{"missing-node", "get_node", `{"tag":"missing"}`, "node_not_found", 404, nil},
		{"missing-config-node", "delete_node", `{"name":"missing","confirm":true}`, "operation_failed", 404, func() {
			manager.delete = func(context.Context, string) error { return fmt.Errorf("SENSITIVE-MARKER: %w", ErrNodeNotFound) }
		}},
		{"conflict", "delete_node", `{"name":"conflict","confirm":true}`, "operation_failed", 400, func() {
			manager.delete = func(context.Context, string) error { return fmt.Errorf("SENSITIVE-MARKER: %w", ErrNodeConflict) }
		}},
		{"backend", "delete_node", `{"name":"broken","confirm":true}`, "operation_failed", 500, func() { manager.delete = func(context.Context, string) error { return errors.New("SENSITIVE-MARKER") } }},
		{"unavailable", "list_config_nodes", `{}`, "unavailable", 503, func() { s.SetNodeManager(nil) }},
		{"reload-unavailable", "reload_core", `{"confirm":true}`, "operation_failed", 503, nil},
	} {
		t.Run(tc.label, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup()
			}
			w := aiTestHTTPRequest(t, s, token, http.MethodPost, "/api/v1/tools/"+tc.tool, tc.args)
			failure := aiTestRESTError(t, w, tc.status, tc.code)
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: json.RawMessage(tc.args)})
			if err != nil || !result.IsError {
				t.Fatalf("MCP should return tool error: %+v %v", result, err)
			}
			mcpFailure := aiTestMCPResult(t, result)["error"]
			if !reflect.DeepEqual(mcpFailure, failure) || strings.Contains(w.Body.String(), "SENSITIVE-MARKER") {
				t.Errorf("errors differ or leak diagnostics: REST=%v MCP=%v", failure, mcpFailure)
			}
		})
	}
	aiTestRESTError(t, aiTestHTTPRequest(t, s, token, http.MethodPost, "/api/v1/tools/unknown", `{}`), 404, "unknown_tool")
	for _, tool := range []string{"reload_core", "delete_node", "get_logs", "get_proxy_link"} {
		aiTestRESTError(t, aiTestHTTPRequest(t, s, readToken, http.MethodPost, "/api/v1/tools/"+tool, `{}`), 403, "insufficient_scope")
	}
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/tools"}, {http.MethodGet, "/api/v1/tools/get_status"},
	} {
		w := aiTestHTTPRequest(t, s, token, endpoint.method, endpoint.path, `{}`)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("method check: %d %s", w.Code, w.Body.String())
		}
	}
}

func TestAIInvokeBoundsAndErrorSanitization(t *testing.T) {
	s := newAIToolTestServer(t)
	for _, tc := range []struct {
		name, contentType, body, code string
		status, wantStatus            int
	}{
		{"legacy-error", "application/json", `{"error":"SENSITIVE-MARKER"}`, "operation_failed", 200, 422},
		{"backend-error", "application/json", `{"error":"SENSITIVE-MARKER"}`, "operation_failed", 503, 503},
		{"invalid-json", "application/json", `not JSON SENSITIVE-MARKER`, "operation_failed", 200, 502},
		{"oversized", "text/plain", strings.Repeat("x", (2<<20)+1), "result_too_large", 200, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, failure := s.aiInvoke(aiToolPrincipalRequest(t.Context()), func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}, http.MethodGet, "/api/test", nil)
			if failure == nil || failure.status != tc.wantStatus || failure.Code != tc.code || strings.Contains(failure.Message, "SENSITIVE-MARKER") {
				t.Errorf("unexpected bridge failure: %+v", failure)
			}
		})
	}
	data, failure := s.aiInvoke(aiToolPrincipalRequest(t.Context()), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "http://proxy.invalid:2323\n")
	}, http.MethodGet, "/api/export", nil)
	if failure != nil || data["text"] != "http://proxy.invalid:2323\n" {
		t.Errorf("plain text export bridge: %v %+v", data, failure)
	}
}

func TestAIOpenAPIMatchesRegistry(t *testing.T) {
	s := newAIToolTestServer(t)
	w := aiTestHTTPRequest(t, s, "", http.MethodGet, "/api/v1/openapi.json", "")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("public OpenAPI: %d %s", w.Code, w.Body.String())
	}
	doc := decodeProxyResponse(t, w)
	if doc["openapi"] != "3.1.0" {
		t.Errorf("OpenAPI version: %v", doc["openapi"])
	}
	paths := doc["paths"].(map[string]any)
	if len(paths) != len(s.aiTools)+1 {
		t.Errorf("OpenAPI paths=%d, want %d", len(paths), len(s.aiTools)+1)
	}
	for _, tool := range s.aiTools {
		path, ok := paths["/api/v1/tools/"+tool.Name].(map[string]any)
		if !ok {
			t.Fatalf("missing OpenAPI operation for %s", tool.Name)
		}
		op := path["post"].(map[string]any)
		if op["operationId"] != tool.Name || op["x-required-scope"] != tool.Scope || op["x-destructive"] != tool.Destructive || !reflect.DeepEqual(op["tags"], []any{tool.Scope}) {
			t.Errorf("%s metadata differs: %v", tool.Name, op)
		}
		body := op["requestBody"].(map[string]any)
		schema := body["content"].(map[string]any)["application/json"].(map[string]any)["schema"]
		if body["required"] != true || !reflect.DeepEqual(schema, aiTestObject(t, tool.InputSchema)) {
			t.Errorf("%s OpenAPI schema differs from dispatcher", tool.Name)
		}
		responses := op["responses"].(map[string]any)
		for _, code := range []string{"200", "400", "401", "403", "404", "429", "default"} {
			if responses[code] == nil {
				t.Errorf("%s lacks response %s", tool.Name, code)
			}
		}
	}
	security := doc["components"].(map[string]any)["securitySchemes"].(map[string]any)["bearerAuth"].(map[string]any)
	if security["type"] != "http" || security["scheme"] != "bearer" || len(doc["security"].([]any)) != 1 {
		t.Errorf("missing bearer security declaration: %v", security)
	}
	if paths["/api/v1/tools"].(map[string]any)["get"].(map[string]any)["operationId"] != "list_tools" {
		t.Error("catalog operation ID does not match")
	}
	w = aiTestHTTPRequest(t, s, "", http.MethodPost, "/api/v1/openapi.json", `{}`)
	if w.Code != 405 || w.Header().Get("Allow") != "GET" {
		t.Errorf("OpenAPI method handling: %d %v", w.Code, w.Header())
	}
}

func TestAISessionPaginationAndOpaqueIDs(t *testing.T) {
	s := newAIToolTestServer(t)
	store := routing.NewStore(10000, time.Hour)
	s.SetRoutingStore(store)
	for i := range 10000 {
		lease, err := store.Acquire(t.Context(), fmt.Sprintf("SENSITIVE-MARKER.account.session-%05d", i))
		if err != nil {
			t.Fatal(err)
		}
		lease.Bind("node-id", "node-tag", strings.Repeat("node-name", 12), "initial")
		lease.Release()
	}
	readToken := aiTestToken(t, s, "read")
	page := aiTestRESTData(t, s, readToken, "list_sessions", `{"offset":9999,"limit":1}`)
	aiTestNoSecrets(t, page)
	if page["total"] != float64(10000) || page["has_more"] != false {
		t.Fatalf("pagination metadata: %v", page)
	}
	items := page["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("page size=%d", len(items))
	}
	item := items[0].(map[string]any)
	id := item["id"].(string)
	if !aiValidHex(id, 32) || item["session_name"] != "session-09999" {
		t.Fatalf("opaque session view: %v", item)
	}
	writeToken := aiTestToken(t, s, "read", "write")
	response := aiTestHTTPRequest(t, s, writeToken, http.MethodPost, "/api/v1/tools/delete_session", `{"id":"SENSITIVE-MARKER.account.session-09999","confirm":true}`)
	aiTestRESTError(t, response, 404, "session_not_found")
	args := aiTestJSON(t, map[string]any{"id": id, "confirm": true})
	response = aiTestHTTPRequest(t, s, readToken, http.MethodPost, "/api/v1/tools/delete_session", args)
	aiTestRESTError(t, response, 403, "insufficient_scope")
	aiTestRESTData(t, s, writeToken, "delete_session", args)
	if len(store.List()) != 9999 {
		t.Fatal("opaque ID did not delete the expected binding")
	}
	response = aiTestHTTPRequest(t, s, writeToken, http.MethodPost, "/api/v1/tools/delete_session", args)
	aiTestRESTError(t, response, 404, "session_not_found")
}

func TestAIMCPBehindTLSProxyAndRebindingDenial(t *testing.T) {
	s := newAIToolTestServer(t)
	token := aiTestToken(t, s, "read")
	session, err := s.createSession()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.srv.Handler)
	defer server.Close()
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","clientInfo":{"name":"proxy-test","version":"1"},"capabilities":{}}}`
	for _, test := range []struct {
		name, token, origin, site string
		cookie                    bool
		status                    int
	}{
		{"TLS proxy", token, "https://pool.example", "same-origin", false, 200},
		{"native client via proxy", token, "", "", false, 200},
		{"foreign origin", token, "https://attacker.example", "", false, 403},
		{"cross-site", token, "https://pool.example", "cross-site", false, 403},
		{"rebinding without token", "", "http://pool.example", "same-origin", false, 401},
		{"rebinding with ambient cookie", "", "http://pool.example", "same-origin", true, 401},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/mcp", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			r.Host = "pool.example"
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
			if test.token != "" {
				r.Header.Set("Authorization", "Bearer "+test.token)
			}
			if test.origin != "" {
				r.Header.Set("Origin", test.origin)
			}
			if test.site != "" {
				r.Header.Set("Sec-Fetch-Site", test.site)
			}
			if test.cookie {
				r.AddCookie(&http.Cookie{Name: "session_token", Value: session.Token})
			}
			response, err := server.Client().Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			data, _ := io.ReadAll(response.Body)
			if response.StatusCode != test.status {
				t.Fatalf("HTTP %d want %d: %s", response.StatusCode, test.status, data)
			}
			if test.status == 200 && !strings.Contains(string(data), `"serverInfo"`) {
				t.Fatalf("MCP handshake failed: %s", data)
			}
		})
	}
}

func TestAIReloadConfirmation(t *testing.T) {
	s := newAIToolTestServer(t)
	token := aiTestToken(t, s, "read", "write")
	manager := &aiTestNodeManager{}
	s.SetNodeManager(manager)
	for _, body := range []string{`{}`, `{"confirm":false}`, `{"confirm":null}`, `{"confirm":"true"}`} {
		w := aiTestHTTPRequest(t, s, token, http.MethodPost, "/api/v1/tools/reload_core", body)
		aiTestRESTError(t, w, http.StatusBadRequest, "invalid_arguments")
	}
	if manager.mutations != 0 {
		t.Fatal("reload ran without explicit confirmation")
	}
	aiTestRESTData(t, s, token, "reload_core", `{"confirm":true}`)
	if manager.mutations != 1 {
		t.Errorf("confirmed reload calls=%d, want 1", manager.mutations)
	}
}

func TestAIConcurrencyLimitSharedByTransports(t *testing.T) {
	s := newAIToolTestServer(t)
	token := aiTestToken(t, s, "read")
	server := httptest.NewServer(s.srv.Handler)
	t.Cleanup(server.Close)
	session := aiTestMCPClient(t, server, token)
	if cap(s.aiSlots) != 8 {
		t.Fatalf("operation capacity=%d, want 8", cap(s.aiSlots))
	}
	entered := make(chan struct{}, 8)
	s.SetNodeManager(&aiTestNodeManager{list: func(ctx context.Context) ([]config.NodeConfig, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan *aiError, 8)
	for range 8 {
		go func() {
			_, failure := s.callAITool(aiToolPrincipalRequest(ctx), "list_config_nodes", json.RawMessage(`{}`))
			done <- failure
		}()
	}
	for range 8 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight operation did not reach manager")
		}
	}
	w := aiTestHTTPRequest(t, s, token, http.MethodPost, "/api/v1/tools/get_status", `{}`)
	restError := aiTestRESTError(t, w, http.StatusTooManyRequests, "busy")
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_status", Arguments: map[string]any{}})
	if err != nil || !result.IsError {
		t.Fatalf("MCP concurrency failure: %+v %v", result, err)
	}
	if got := aiTestMCPResult(t, result)["error"]; !reflect.DeepEqual(got, restError) {
		t.Errorf("MCP/REST busy errors differ: %v / %v", got, restError)
	}
	cancel()
	for range 8 {
		select {
		case failure := <-done:
			if failure == nil {
				t.Error("cancelled operation unexpectedly succeeded")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("cancelled operation retained an AI slot")
		}
	}
	if len(s.aiSlots) != 0 {
		t.Fatalf("leaked %d concurrency slots", len(s.aiSlots))
	}
	aiTestRESTData(t, s, token, "get_status", `{}`)
}

func TestAIMCPHTTPCancellationReachesReload(t *testing.T) {
	s := newAIToolTestServer(t)
	token := aiTestToken(t, s, "read", "write")
	entered, cancelled := make(chan struct{}), make(chan struct{})
	s.SetNodeManager(&aiTestNodeManager{reload: func(ctx context.Context) error {
		close(entered)
		<-ctx.Done()
		close(cancelled)
		return ctx.Err()
	}})
	server := httptest.NewServer(s.srv.Handler)
	t.Cleanup(server.Close)
	session := aiTestMCPClient(t, server, token)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "reload_core", Arguments: map[string]any{"confirm": true}})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("MCP reload never reached manager")
	}
	cancel()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP/MCP cancellation did not reach manager")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Error("cancelled MCP call unexpectedly succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled MCP client did not return")
	}
}
