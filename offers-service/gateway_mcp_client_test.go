package main

// Проверки MCP-клиента шлюза для агента КП (2026-12-30, фаза 3 единого MCP,
// план docs/superpowers/plans/2026-12-30-sbe-unified-mcp-phase3-plan.md §1.7, E1).
//
// Сервисный JWT берётся у подставного auth-service (`POST /internal/service-token`
// с `X-Service-Secret`), MCP-вызовы идут на подставной шлюз. Проверяем границу:
// заголовки и аргументы, разбор isError/content, один повтор после 401, таймаут,
// отказ без настройки и отсутствие токена/секрета в ошибках и логах.
// Настоящая сеть и секреты в тесты не входят.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testGatewayMCPSecret = "offers-secret-sentinel-7b2d4e91"

type mcpTestRecord struct {
	Method      string
	Tool        string
	Args        map[string]any
	Auth        string
	Actor       string
	SessionID   string
	Accept      string
	ContentType string
}

type fakeMCPOptions struct {
	toolResult func(name string, args map[string]any, auth string) map[string]any
	failTools  int
	delay      time.Duration
}

type fakeGatewayMCP struct {
	t      *testing.T
	auth   *httptest.Server
	mcp    *httptest.Server
	secret string

	mu        sync.Mutex
	authCalls int
	toolCalls int
	records   []mcpTestRecord
}

func newFakeGatewayMCP(t *testing.T, opts fakeMCPOptions) *fakeGatewayMCP {
	t.Helper()
	fake := &fakeGatewayMCP{t: t, secret: testGatewayMCPSecret}
	writeJSON := func(w http.ResponseWriter, status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}

	authMux := http.NewServeMux()
	authMux.HandleFunc("/internal/service-token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
			return
		}
		if r.Header.Get("X-Service-Secret") != fake.secret {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		}
		var body struct {
			TargetAppID string `json:"target_app_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.TargetAppID != "gateway" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad_target"})
			return
		}
		fake.mu.Lock()
		fake.authCalls++
		n := fake.authCalls
		fake.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"jwt":        fmt.Sprintf("svc.jwt.%d", n),
			"expires_at": time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339),
		})
	})
	fake.auth = httptest.NewServer(authMux)
	t.Cleanup(fake.auth.Close)

	mcpMux := http.NewServeMux()
	mcpMux.HandleFunc("/api/gateway/mcp", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.Unmarshal(raw, &req)
		record := mcpTestRecord{
			Method:      req.Method,
			Tool:        req.Params.Name,
			Args:        req.Params.Arguments,
			Auth:        r.Header.Get("Authorization"),
			Actor:       r.Header.Get("X-Actor-Email"),
			SessionID:   r.Header.Get("Mcp-Session-Id"),
			Accept:      r.Header.Get("Accept"),
			ContentType: r.Header.Get("Content-Type"),
		}
		fake.mu.Lock()
		fake.records = append(fake.records, record)
		fake.mu.Unlock()

		if opts.delay > 0 {
			time.Sleep(opts.delay)
		}
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
			return
		}
		if req.Method == "tools/call" {
			fake.mu.Lock()
			fake.toolCalls++
			callIndex := fake.toolCalls
			fake.mu.Unlock()
			if callIndex <= opts.failTools {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		switch req.Method {
		case "initialize":
			writeJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-06-18",
					"capabilities":    map[string]any{},
					"serverInfo":      map[string]any{"name": "sbe", "version": "0.2.0"},
				},
			})
		case "tools/call":
			var result map[string]any
			if opts.toolResult != nil {
				result = opts.toolResult(req.Params.Name, req.Params.Arguments, r.Header.Get("Authorization"))
			}
			if result == nil {
				result = mcpErrorResult("not_found", "нет инструмента")
			}
			writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		default:
			writeJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
		}
	})
	fake.mcp = httptest.NewServer(mcpMux)
	t.Cleanup(fake.mcp.Close)
	return fake
}

func (f *fakeGatewayMCP) setEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GATEWAY_MCP_URL", f.mcp.URL+"/api/gateway/mcp")
	t.Setenv("AUTH_SERVICE_URL", f.auth.URL)
	t.Setenv("OFFERS_SERVICE_SECRET", f.secret)
	t.Setenv("OFFERS_AGENT_MCP_ENABLED", "")
}

func mcpTextResult(text string) map[string]any {
	return map[string]any{
		"content": []any{map[string]any{"type": "text", "text": text}},
	}
}

func mcpErrorResult(code, message string) map[string]any {
	raw, _ := json.Marshal(map[string]string{"code": code, "message": message})
	return map[string]any{
		"isError": true,
		"content": []any{map[string]any{"type": "text", "text": string(raw)}},
	}
}

func (f *fakeGatewayMCP) authCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.authCalls
}

func (f *fakeGatewayMCP) recordsCopy() []mcpTestRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]mcpTestRecord, len(f.records))
	copy(out, f.records)
	return out
}

func (f *fakeGatewayMCP) toolRecords() []mcpTestRecord {
	all := f.recordsCopy()
	out := make([]mcpTestRecord, 0, len(all))
	for _, record := range all {
		if record.Method == "tools/call" {
			out = append(out, record)
		}
	}
	return out
}

func TestGatewayMCPFetchOK(t *testing.T) {
	fake := newFakeGatewayMCP(t, fakeMCPOptions{
		toolResult: func(name string, args map[string]any, auth string) map[string]any {
			if name != "agent_fetch_url" {
				return mcpErrorResult("not_found", "не тот инструмент: "+name)
			}
			return mcpTextResult(`{"status":200,"content_type":"text/html; charset=utf-8","text":"<html>ok</html>"}`)
		},
	})
	fake.setEnv(t)
	client := NewGatewayMCPClient(" Manager@TN.ru ")
	if client.actorEmail != "manager@tn.ru" {
		t.Fatalf("actorEmail нормализован неверно: %q", client.actorEmail)
	}
	if !client.enabled() {
		t.Fatal("клиент должен быть включён при настроенном секрете и флаге по умолчанию")
	}

	result, err := client.Fetch(context.Background(), AgentFetchRequest{
		Method:    "POST",
		URL:       "https://example.com/api",
		Body:      `{"a":1}`,
		Headers:   map[string]string{"X-Test": "1"},
		TimeoutMs: 12345,
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if result.Status != 200 || result.ContentType != "text/html; charset=utf-8" || result.Text != "<html>ok</html>" {
		t.Fatalf("результат fetch разобран неверно: %+v", result)
	}
	tools := fake.toolRecords()
	if len(tools) != 1 {
		t.Fatalf("ждали 1 tools/call, получили %d", len(tools))
	}
	call := tools[0]
	if call.Auth != "Bearer svc.jwt.1" {
		t.Fatalf("Authorization = %q", call.Auth)
	}
	if call.Actor != "manager@tn.ru" {
		t.Fatalf("X-Actor-Email = %q", call.Actor)
	}
	if call.SessionID != "" {
		t.Fatalf("Mcp-Session-Id не должен отправляться, получен %q", call.SessionID)
	}
	if !strings.Contains(call.Accept, "application/json") || !strings.Contains(call.Accept, "text/event-stream") {
		t.Fatalf("Accept = %q", call.Accept)
	}
	if call.ContentType != "application/json" {
		t.Fatalf("Content-Type = %q", call.ContentType)
	}
	if call.Args["url"] != "https://example.com/api" || call.Args["method"] != "POST" ||
		call.Args["body"] != `{"a":1}` || call.Args["timeout_ms"] != float64(12345) {
		t.Fatalf("аргументы fetch = %#v", call.Args)
	}
	headers, _ := call.Args["headers"].(map[string]any)
	if headers["X-Test"] != "1" {
		t.Fatalf("headers не переданы: %#v", call.Args["headers"])
	}

	// Второй вызов тем же клиентом: токен и initialize закэшированы, пустые
	// поля аргументов не отправляются.
	if _, err := client.Fetch(context.Background(), AgentFetchRequest{URL: "https://example.com/next"}); err != nil {
		t.Fatalf("повторный Fetch: %v", err)
	}
	if got := fake.authCount(); got != 1 {
		t.Fatalf("сервисный токен должен кэшироваться: запросов service-token = %d", got)
	}
	records := fake.recordsCopy()
	initializes := 0
	for _, record := range records {
		if record.Method == "initialize" {
			initializes++
		}
	}
	if initializes != 1 {
		t.Fatalf("initialize должен уходить один раз на клиент, ушёл %d", initializes)
	}
	tools = fake.toolRecords()
	if len(tools) != 2 {
		t.Fatalf("ждали 2 tools/call, получили %d", len(tools))
	}
	second := tools[1].Args
	for _, key := range []string{"method", "body", "headers", "timeout_ms"} {
		if _, ok := second[key]; ok {
			t.Fatalf("пустое поле %q не должно отправляться: %#v", key, second)
		}
	}
	if second["url"] != "https://example.com/next" {
		t.Fatalf("url второго вызова = %#v", second["url"])
	}
}

func TestGatewayMCPParseOK(t *testing.T) {
	fake := newFakeGatewayMCP(t, fakeMCPOptions{
		toolResult: func(name string, args map[string]any, auth string) map[string]any {
			if name != "agent_parse_file" {
				return mcpErrorResult("not_found", "не тот инструмент: "+name)
			}
			return mcpTextResult(`{"kind":"docx","text":"Протокол испытаний","title":"Игнор"}`)
		},
	})
	fake.setEnv(t)
	client := NewGatewayMCPClient("manager@tn.ru")
	data := []byte("PK\x03\x04docx-bytes")
	result, err := client.ParseFile(context.Background(), "protocol.docx", data)
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if result.Kind != "docx" || result.Text != "Протокол испытаний" {
		t.Fatalf("результат parse разобран неверно: %+v", result)
	}
	tools := fake.toolRecords()
	if len(tools) != 1 {
		t.Fatalf("ждали 1 tools/call, получили %d", len(tools))
	}
	if tools[0].Args["file_name"] != "protocol.docx" {
		t.Fatalf("file_name = %#v", tools[0].Args["file_name"])
	}
	encoded, _ := tools[0].Args["content_base64"].(string)
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("content_base64 не декодируется: %v", err)
	}
	if !bytes.Equal(decoded, data) {
		t.Fatalf("base64 вернул не исходные байты: %q", decoded)
	}

	// Свыше 700 КиБ — не в инлайн-путь MCP: клиент отказывает, вызов не уходит.
	if _, err := client.ParseFile(context.Background(), "big.docx", make([]byte, gatewayMCPParseMaxBytes+1)); err == nil {
		t.Fatal("клиент должен отказать для файла больше 700 КиБ")
	}
	if got := len(fake.toolRecords()); got != 1 {
		t.Fatalf("после отказа лишний вызов не должен уходить, tools/call = %d", got)
	}
}

func TestGatewayMCPIsError(t *testing.T) {
	fake := newFakeGatewayMCP(t, fakeMCPOptions{
		toolResult: func(name string, args map[string]any, auth string) map[string]any {
			return mcpErrorResult("not_found", "нет")
		},
	})
	fake.setEnv(t)
	client := NewGatewayMCPClient("manager@tn.ru")
	_, err := client.Fetch(context.Background(), AgentFetchRequest{URL: "https://example.com"})
	if err == nil {
		t.Fatal("ждали ошибку при isError")
	}
	if !strings.Contains(err.Error(), "not_found") || !strings.Contains(err.Error(), "нет") {
		t.Fatalf("ошибка не содержит код/сообщение: %v", err)
	}
	if strings.Contains(err.Error(), "svc.jwt") || strings.Contains(err.Error(), testGatewayMCPSecret) {
		t.Fatalf("в ошибке утекли токен/секрет: %v", err)
	}
}

func TestGatewayMCP401RefreshesTokenOnce(t *testing.T) {
	t.Run("один повтор после 401", func(t *testing.T) {
		fake := newFakeGatewayMCP(t, fakeMCPOptions{
			failTools: 1,
			toolResult: func(name string, args map[string]any, auth string) map[string]any {
				return mcpTextResult(`{"status":200,"content_type":"text/plain","text":"ok"}`)
			},
		})
		fake.setEnv(t)
		client := NewGatewayMCPClient("manager@tn.ru")
		result, err := client.Fetch(context.Background(), AgentFetchRequest{URL: "https://example.com"})
		if err != nil {
			t.Fatalf("после 401 клиент должен повторить запрос: %v", err)
		}
		if result.Status != 200 {
			t.Fatalf("результат повтора: %+v", result)
		}
		if got := fake.authCount(); got != 2 {
			t.Fatalf("ждали 2 запроса service-token, получили %d", got)
		}
		tools := fake.toolRecords()
		if len(tools) != 2 {
			t.Fatalf("ждали 2 вызова tools/call (первый 401, второй успех), получили %d", len(tools))
		}
		if tools[0].Auth != "Bearer svc.jwt.1" || tools[1].Auth != "Bearer svc.jwt.2" {
			t.Fatalf("токены вызовов: %q, %q", tools[0].Auth, tools[1].Auth)
		}
	})

	t.Run("второй 401 — ошибка, ровно два токена", func(t *testing.T) {
		fake := newFakeGatewayMCP(t, fakeMCPOptions{
			failTools: 10,
			toolResult: func(name string, args map[string]any, auth string) map[string]any {
				return mcpTextResult(`{"status":200,"content_type":"text/plain","text":"ok"}`)
			},
		})
		fake.setEnv(t)
		client := NewGatewayMCPClient("manager@tn.ru")
		_, err := client.Fetch(context.Background(), AgentFetchRequest{URL: "https://example.com"})
		if err == nil {
			t.Fatal("повторный 401 должен вернуть ошибку")
		}
		if strings.Contains(err.Error(), "svc.jwt") || strings.Contains(err.Error(), testGatewayMCPSecret) {
			t.Fatalf("в ошибке утекли токен/секрет: %v", err)
		}
		if got := fake.authCount(); got != 2 {
			t.Fatalf("ждали ровно 2 запроса service-token, получили %d", got)
		}
		if got := len(fake.toolRecords()); got != 2 {
			t.Fatalf("ждали 2 вызова tools/call, получили %d", got)
		}
	})
}

func TestGatewayMCPNotConfigured(t *testing.T) {
	t.Setenv("OFFERS_SERVICE_SECRET", "")
	t.Setenv("OFFERS_AGENT_MCP_ENABLED", "")
	t.Setenv("GATEWAY_MCP_URL", "")
	client := NewGatewayMCPClient("manager@tn.ru")
	if client.enabled() {
		t.Fatal("без OFFERS_SERVICE_SECRET клиент должен быть выключен")
	}
	if client.mcpURL != gatewayMCPDefaultURL {
		t.Fatalf("пустой GATEWAY_MCP_URL должен давать дефолт, получили %q", client.mcpURL)
	}
	if _, err := client.Fetch(context.Background(), AgentFetchRequest{URL: "https://example.com"}); err == nil || !strings.Contains(err.Error(), "не настроен") {
		t.Fatalf("Fetch без настройки: %v", err)
	}
	if _, err := client.ParseFile(context.Background(), "a.docx", []byte("x")); err == nil || !strings.Contains(err.Error(), "не настроен") {
		t.Fatalf("ParseFile без настройки: %v", err)
	}

	t.Setenv("OFFERS_SERVICE_SECRET", testGatewayMCPSecret)
	t.Setenv("OFFERS_AGENT_MCP_ENABLED", "false")
	if NewGatewayMCPClient("manager@tn.ru").enabled() {
		t.Fatal("OFFERS_AGENT_MCP_ENABLED=false должен выключать клиент")
	}
	t.Setenv("OFFERS_AGENT_MCP_ENABLED", "")
	if !NewGatewayMCPClient("manager@tn.ru").enabled() {
		t.Fatal("по умолчанию (флаг пуст) клиент должен быть включён")
	}
	t.Setenv("GATEWAY_MCP_URL", "ftp://bad")
	if got := NewGatewayMCPClient("manager@tn.ru").mcpURL; got != gatewayMCPDefaultURL {
		t.Fatalf("невалидный GATEWAY_MCP_URL должен давать дефолт, получили %q", got)
	}
	if got := NewGatewayMCPClient("bad email").actorEmail; got != "" {
		t.Fatalf("невалидный email актёра должен отбрасываться, получили %q", got)
	}
}

func TestGatewayMCPTimeout(t *testing.T) {
	fake := newFakeGatewayMCP(t, fakeMCPOptions{
		delay: 500 * time.Millisecond,
		toolResult: func(name string, args map[string]any, auth string) map[string]any {
			return mcpTextResult(`{"status":200,"content_type":"text/plain","text":"ok"}`)
		},
	})
	fake.setEnv(t)
	client := NewGatewayMCPClient("manager@tn.ru")
	client.hc = &http.Client{Timeout: 100 * time.Millisecond}
	_, err := client.Fetch(context.Background(), AgentFetchRequest{URL: "https://example.com"})
	if err == nil {
		t.Fatal("ждали ошибку таймаута")
	}
	if strings.Contains(err.Error(), "svc.jwt") || strings.Contains(err.Error(), testGatewayMCPSecret) {
		t.Fatalf("в ошибке таймаута утекли токен/секрет: %v", err)
	}
}

func TestGatewayMCPNoSecretsInLogs(t *testing.T) {
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)

	fake := newFakeGatewayMCP(t, fakeMCPOptions{
		failTools: 10,
		toolResult: func(name string, args map[string]any, auth string) map[string]any {
			return mcpErrorResult("not_found", "нет")
		},
	})
	fake.setEnv(t)
	client := NewGatewayMCPClient("manager@tn.ru")
	_, _ = client.Fetch(context.Background(), AgentFetchRequest{URL: "https://example.com"})
	_, _ = client.ParseFile(context.Background(), "a.docx", []byte("x"))
	if strings.Contains(logs.String(), "svc.jwt") || strings.Contains(logs.String(), testGatewayMCPSecret) {
		t.Fatalf("в логах утекли токен/секрет: %s", logs.String())
	}
}
