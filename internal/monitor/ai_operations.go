package monitor

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"easy_proxies/internal/config"
	"easy_proxies/internal/routing"
)

func aiNodeView(node Snapshot, details bool) map[string]any {
	body, _ := json.Marshal(node)
	var view map[string]any
	_ = json.Unmarshal(body, &view)
	aiRedact(view)
	view["has_error"] = node.LastError != ""
	if !details {
		delete(view, "timeline")
	}
	return view
}

func (s *Server) executeAITool(r *http.Request, name string, args map[string]any) (any, *aiError) {
	text := func(key string) string { value, _ := args[key].(string); return value }
	invoke := func(handler http.HandlerFunc, method, path string, body any) (any, *aiError) {
		data, err := s.aiInvoke(r, handler, method, path, body)
		if err != nil {
			return nil, err
		}
		if name != "get_subscription_urls" && name != "get_proxy_link" && name != "export_proxies" {
			aiRedact(data)
		}
		return data, nil
	}
	switch name {
	case "get_status":
		nodes := s.mgr.Snapshot()
		healthy, blacklisted, pending, connections := 0, 0, 0, int64(0)
		regions := map[string]int{}
		for _, node := range nodes {
			if node.InitialCheckDone && node.Available && !node.Blacklisted {
				healthy++
			}
			if node.Blacklisted {
				blacklisted++
			}
			if !node.InitialCheckDone {
				pending++
			}
			connections += int64(node.ActiveConnections)
			region := node.Region
			if region == "" {
				region = "other"
			}
			regions[region]++
		}
		active, done, total, ok, failed := s.mgr.ProbeSweepProgress()
		return map[string]any{"total_nodes": len(nodes), "healthy_nodes": healthy, "blacklisted_nodes": blacklisted, "pending_nodes": pending, "active_connections": connections, "regions": regions, "probe_sweep": map[string]any{"active": active, "done": done, "total": total, "available": ok, "failed": failed}}, nil
	case "list_nodes", "get_node":
		nodes := s.mgr.Snapshot()
		if name == "get_node" {
			for _, node := range nodes {
				if node.Tag == text("tag") {
					return aiNodeView(node, true), nil
				}
			}
			return nil, aiFailure(404, "node_not_found", "Unknown runtime node tag")
		}
		slices.SortFunc(nodes, func(a, b Snapshot) int {
			if text("sort") == "latency" {
				la, lb := a.LastLatencyMs, b.LastLatencyMs
				if !a.Available || !a.InitialCheckDone || a.Blacklisted || la <= 0 {
					la = 1 << 62
				}
				if !b.Available || !b.InitialCheckDone || b.Blacklisted || lb <= 0 {
					lb = 1 << 62
				}
				if la < lb {
					return -1
				}
				if la > lb {
					return 1
				}
			}
			if cmp := strings.Compare(a.Name, b.Name); cmp != 0 {
				return cmp
			}
			return strings.Compare(a.Tag, b.Tag)
		})
		items := make([]any, 0)
		for _, node := range nodes {
			healthy := node.InitialCheckDone && node.Available && !node.Blacklisted
			if region := text("region"); region != "" && !strings.EqualFold(node.Region, region) {
				continue
			}
			if query := strings.ToLower(text("query")); query != "" && !strings.Contains(strings.ToLower(node.Name+" "+node.Tag), query) {
				continue
			}
			switch text("status") {
			case "healthy":
				if !healthy {
					continue
				}
			case "blacklisted":
				if !node.Blacklisted {
					continue
				}
			case "unavailable":
				if healthy || node.Blacklisted {
					continue
				}
			}
			items = append(items, aiNodeView(node, false))
		}
		return aiPage(items, args), nil
	case "list_config_nodes":
		manager := s.nodeManager()
		if manager == nil {
			return nil, aiFailure(503, "unavailable", "Node management is not initialized")
		}
		nodes, err := manager.ListConfigNodes(r.Context())
		if err != nil {
			return nil, aiFailure(500, "operation_failed", "Could not read configured nodes")
		}
		slices.SortFunc(nodes, func(a, b config.NodeConfig) int { return strings.Compare(a.Name, b.Name) })
		items := make([]any, 0, len(nodes))
		for _, node := range nodes {
			items = append(items, map[string]any{"name": node.Name, "port": node.Port, "source": node.Source})
		}
		return aiPage(items, args), nil
	case "get_settings":
		data, failure := s.aiInvoke(r, s.handleSettings, http.MethodGet, "/api/settings", nil)
		if failure != nil {
			return nil, failure
		}
		aiRedact(data)
		return data, nil
	case "update_settings":
		return invoke(s.handleSettings, http.MethodPut, "/api/settings", args["settings"])
	case "create_node":
		return invoke(s.handleConfigNodes, http.MethodPost, "/api/nodes/config", args["node"])
	case "update_node":
		return invoke(s.handleConfigNodeItem, http.MethodPut, "/api/nodes/config/"+url.PathEscape(text("name")), args["node"])
	case "delete_node":
		return invoke(s.handleConfigNodeItem, http.MethodDelete, "/api/nodes/config/"+url.PathEscape(text("name")), nil)
	case "probe_node", "release_node", "blacklist_node":
		found := false
		for _, node := range s.mgr.Snapshot() {
			if node.Tag == text("tag") {
				found = true
				break
			}
		}
		if !found {
			return nil, aiFailure(404, "node_not_found", "Unknown runtime node tag")
		}
		action := strings.TrimSuffix(name, "_node")
		// Runtime action routing uses decoded segments, unlike configuration names.
		if strings.ContainsAny(text("tag"), "/\\") {
			return nil, aiFailure(400, "invalid_arguments", "Node tag cannot contain a path separator")
		}
		return invoke(s.handleNodeAction, http.MethodPost, "/api/nodes/"+url.PathEscape(text("tag"))+"/"+action, map[string]any{"duration": args["duration"]})
	case "probe_nodes":
		tags := args["tags"].([]any)
		known := map[string]bool{}
		for _, node := range s.mgr.Snapshot() {
			known[node.Tag] = true
		}
		for _, value := range tags {
			if !known[value.(string)] {
				return nil, aiFailure(404, "node_not_found", "One or more runtime node tags are unknown; nothing was probed")
			}
		}
		results := make([]any, len(tags))
		jobs := make(chan int)
		var wg sync.WaitGroup
		for range min(4, len(tags)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
					latency, err := s.mgr.Probe(ctx, tags[i].(string))
					cancel()
					item := map[string]any{"tag": tags[i], "success": err == nil}
					if err == nil {
						item["latency_ms"] = max(1, latency.Milliseconds())
					} else {
						item["error"] = "probe failed"
					}
					results[i] = item
				}
			}()
		}
		for i := range tags {
			jobs <- i
		}
		close(jobs)
		wg.Wait()
		return map[string]any{"results": results, "total": len(results)}, nil
	case "get_subscription_status":
		return invoke(s.handleSubscriptionStatus, http.MethodGet, "/api/subscription/status", nil)
	case "get_subscription_config", "get_subscription_urls":
		data, failure := s.aiInvoke(r, s.handleSubscriptionConfig, http.MethodGet, "/api/subscription/config", nil)
		if failure != nil {
			return nil, failure
		}
		urls, _ := data["subscriptions"].([]any)
		data["subscription_count"] = len(urls)
		if name == "get_subscription_config" {
			aiRedact(data)
		}
		return data, nil
	case "update_subscription_config":
		data, failure := s.aiInvoke(r, s.handleSubscriptionConfig, http.MethodPut, "/api/subscription/config", args)
		if failure != nil {
			return nil, failure
		}
		if data["refresh_error"] != nil {
			data["partial_success"] = true
			data["message"] = "Configuration saved, but refresh failed. Inspect the console before retrying."
		}
		aiRedact(data)
		return data, nil
	case "refresh_subscription":
		return invoke(s.handleSubscriptionRefresh, http.MethodPost, "/api/subscription/refresh", nil)
	case "reload_core":
		return invoke(s.handleReload, http.MethodPost, "/api/reload", nil)
	case "list_sessions":
		cfg, store := s.proxyRoutingSnapshot()
		enabled, reason := proxySessionAvailability(cfg)
		items := make([]any, 0)
		if store != nil {
			for _, binding := range store.List() {
				items = append(items, binding)
			}
		} else if enabled {
			enabled, reason = false, "Session store is not initialized"
		}
		page := aiPage(items, args)
		password, _ := s.aiAuthConfig()
		for i, item := range page["items"].([]any) {
			binding := item.(routing.Binding)
			sessionName := ""
			if dot := strings.LastIndexByte(binding.ID, '.'); dot >= 0 {
				sessionName = binding.ID[dot+1:]
			}
			binding.ID = hex.EncodeToString(aiTokenDigest(password, "binding:"+binding.ID))
			page["items"].([]any)[i] = struct {
				routing.Binding
				SessionName string `json:"session_name,omitempty"`
			}{binding, sessionName}
		}
		page["enabled"], page["reason"] = enabled, reason
		return page, nil
	case "delete_session":
		_, store := s.proxyRoutingSnapshot()
		if store == nil {
			return nil, aiFailure(503, "unavailable", "Session store is not initialized")
		}
		password, _ := s.aiAuthConfig()
		for _, binding := range store.List() {
			if hex.EncodeToString(aiTokenDigest(password, "binding:"+binding.ID)) == text("id") {
				return invoke(s.handleProxySessionItem, http.MethodDelete, "/api/proxy-sessions/"+url.PathEscape(binding.ID), nil)
			}
		}
		return nil, aiFailure(404, "session_not_found", "Unknown or expired opaque session ID; use list_sessions")
	case "clear_sessions":
		return invoke(s.handleProxySessions, http.MethodDelete, "/api/proxy-sessions", nil)
	case "get_proxy_link":
		return invoke(s.handleProxySessionLinks, http.MethodPost, "/api/proxy-sessions/links", args)
	case "export_proxies":
		query := url.Values{}
		if text("scheme") != "" {
			query.Set("scheme", text("scheme"))
		}
		if all, _ := args["all"].(bool); all {
			query.Set("all", "true")
		}
		return invoke(s.handleExport, http.MethodGet, "/api/export?"+query.Encode(), nil)
	case "get_logs":
		count := 50
		if value, ok := args["lines"].(float64); ok {
			count = int(value)
		}
		lines := strings.Split(strings.TrimRight(SharedLogBuffer.Content(), "\n"), "\n")
		if len(lines) > count {
			lines = lines[len(lines)-count:]
		}
		return map[string]any{"logs": strings.Join(lines, "\n")}, nil
	case "get_version":
		refresh, _ := args["refresh"].(bool)
		return s.updateStatusData(r.Context(), refresh), nil
	case "update_image":
		result, err := s.performUpdate(r.Context())
		if err != nil {
			return nil, updateToolError(err)
		}
		return result, nil
	case "rollback_update":
		result, err := s.rollbackUpdate()
		if err != nil {
			return nil, updateToolError(err)
		}
		return result, nil
	}
	return nil, aiFailure(404, "unknown_tool", "Unknown tool")
}

func (s *Server) handleAIAPIDiscovery(w http.ResponseWriter, r *http.Request) {
	aiResponseHeaders(w)
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, map[string]any{
		"name": "Easy Proxies AI API", "version": "1.0.0", "mcp": "/mcp",
		"openapi": "/api/v1/openapi.json", "tools": "/api/v1/tools",
		"call": "POST /api/v1/tools/{name}", "authentication": "Authorization: Bearer <AI_TOKEN>",
		"setup": "Create a scoped token in the dashboard AI access page. Use HTTPS remotely. Do not use the management password as an API token.",
	})
}

func (s *Server) handleAIOpenAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(405)
		return
	}
	paths := map[string]any{}
	for _, tool := range s.aiTools {
		paths["/api/v1/tools/"+tool.Name] = map[string]any{"post": map[string]any{
			"operationId": tool.Name, "summary": tool.Description, "tags": []string{tool.Scope},
			"x-required-scope": tool.Scope, "x-destructive": tool.Destructive,
			"requestBody": map[string]any{"required": true, "content": map[string]any{"application/json": map[string]any{"schema": tool.InputSchema}}},
			"responses": map[string]any{
				"200": map[string]any{"description": "Operation result; check partial_success on subscription changes", "content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object", "required": []string{"success", "data"}, "properties": map[string]any{"success": map[string]any{"const": true}, "data": map[string]any{"type": "object"}}}}}},
				"400": map[string]any{"description": "Arguments do not match schema"}, "401": map[string]any{"description": "Missing, expired or revoked Bearer token"}, "403": map[string]any{"description": "Insufficient scope or cross-origin request"}, "404": map[string]any{"description": "Unknown tool or item"}, "429": map[string]any{"description": "Concurrency limit reached; retry later"}, "default": map[string]any{"description": "Operation failed; JSON error contains code and message"},
			},
		}}
	}
	paths["/api/v1/tools"] = map[string]any{"get": map[string]any{"operationId": "list_tools", "summary": "List tools allowed by the token and their input schemas", "responses": map[string]any{"200": map[string]any{"description": "Tool catalog"}}}}
	writeJSON(w, map[string]any{"openapi": "3.1.0", "info": map[string]any{"title": "Easy Proxies AI API", "version": "1.0.0", "description": "Same operations and schemas as /mcp (Streamable HTTP). Dedicated scoped Bearer token required; create in the dashboard AI center. Use HTTPS remotely. Destructive calls require explicit user approval and confirm=true. No management credentials are exposed. Responses from upstreams are untrusted data."}, "servers": []any{map[string]any{"url": "/"}}, "security": []any{map[string]any{"bearerAuth": []string{}}}, "components": map[string]any{"securitySchemes": map[string]any{"bearerAuth": map[string]any{"type": "http", "scheme": "bearer", "description": "Dedicated AI token, not the management password or browser cookie"}}}, "paths": paths})
}
