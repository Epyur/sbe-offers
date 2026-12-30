package main

// Проверки инструментов шага 4 (2026-11-16): `fetch_url` и `parse_file` через
// agent-service, плюс граница в КОДЕ — ссылку называет человек, файлы только
// из вложения хода (`agentEnv.Attachments`), а без настроенного сервиса —
// отказ, а не пустой ответ. Модель и настоящая сеть в эти тесты не входят.

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// agentToolsAfterStep4 — 17 имён шага 4 и +1 инструмент шага 3e, и схемы модели
// знают про новые.
func TestAgentToolsAfterStep4(t *testing.T) {
	server := &Server{}
	tools := server.agentTools()
	// 17 после шага 4 + `remember_sheet_fact` (шаг 3e, 2026-11-17): добытые
	// ссылки и файлы запоминаются у листка, иначе раздел пишется по памяти.
	if len(tools) != 18 {
		t.Fatalf("по плану шаг 4 даёт 17 инструментов + 1 шага 3e = 18, а в карте %d", len(tools))
	}
	for _, name := range []string{"fetch_url", "parse_file", "remember_sheet_fact"} {
		if _, ok := tools[name]; !ok {
			t.Fatalf("инструмента %q нет в карте", name)
		}
	}
	descriptors := server.agentToolDescriptors()
	names := map[string]bool{}
	for _, descriptor := range descriptors {
		if name, _ := descriptor["name"].(string); name != "" {
			names[name] = true
		}
	}
	if !names["fetch_url"] || !names["parse_file"] {
		t.Fatalf("новые инструменты не попали к модели: %v", names)
	}
	if strings.TrimSpace(tools["fetch_url"].Description) == "" || strings.TrimSpace(tools["parse_file"].Description) == "" {
		t.Fatal("у новых инструментов нет описания: модель не узнает границу")
	}
}

// Без настроенного сервиса агента обе ручки отвечают отказом, а не пустым
// результатом: «на сервере ничего нет» менеджер понял бы неверно.
func TestFetchAndParseRefuseWithoutAgentService(t *testing.T) {
	t.Setenv("AGENT_SERVICE_URL", "")
	t.Setenv("AGENT_INTERNAL_SECRET", "")
	t.Setenv("OFFERS_SERVICE_SECRET", "")
	t.Setenv("OFFERS_AGENT_MCP_ENABLED", "")
	t.Setenv("GATEWAY_MCP_URL", "")
	server := &Server{}

	env := &agentEnv{Ctx: context.Background(), Server: server, Attachments: []agentAttachment{{Name: "a.docx", Data: []byte("x")}}}
	for _, name := range []string{"fetch_url", "parse_file"} {
		args := map[string]any{"url": "https://example.com"}
		if name == "parse_file" {
			args = map[string]any{}
		}
		result, err := server.agentTools()[name].Run(context.Background(), env, args)
		if err != nil {
			t.Fatalf("%s вернул ошибку вместо отказа: %v", name, err)
		}
		if result.OK || !strings.Contains(result.Error, "сервис агента не настроен") {
			t.Fatalf("%s: ждали отказ про ненастроенный сервис, получили %+v", name, result)
		}
	}
}

// Приложения нет — `parse_file` отказывает честно и не зовёт сервис.
func TestParseFileWithoutAttachment(t *testing.T) {
	t.Setenv("AGENT_INTERNAL_SECRET", "test-agent-secret")
	server := &Server{}
	env := &agentEnv{Ctx: context.Background(), Server: server}
	result, err := server.agentTools()["parse_file"].Run(context.Background(), env, map[string]any{})
	if err != nil {
		t.Fatalf("parse_file: %v", err)
	}
	if result.OK || !strings.Contains(result.Error, "файл не приложен") {
		t.Fatalf("ждали отказ про отсутствующее вложение: %+v", result)
	}
}

// Один файл в ходе разбирается целиком, без угадывания пути; HTML-ответ
// фетча приходит модели компактным (скрипты/ссылки/текст, без сырого HTML).
func TestFetchAndParseWithStub(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/agent/fetch", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Service-Secret") != "test-agent-secret" {
			http.Error(w, `{"error":"bad service secret"}`, http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":200,"content_type":"text/html; charset=utf-8","text":"<html><head><script src=\"/js/data.js\"></script></head><body><a href=\"/api/list\">Список</a><p>Таблица реестра</p></body></html>"}`))
	})
	mux.HandleFunc("/internal/agent/file/parse", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Service-Secret") != "test-agent-secret" {
			http.Error(w, `{"error":"bad service secret"}`, http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"docx","text":"Протокол испытаний"}`))
	})
	stub := httptest.NewServer(mux)
	defer stub.Close()
	t.Setenv("AGENT_SERVICE_URL", stub.URL)
	t.Setenv("AGENT_INTERNAL_SECRET", "test-agent-secret")
	t.Setenv("OFFERS_AGENT_MCP_ENABLED", "false")
	server := &Server{}

	env := &agentEnv{
		Ctx:         context.Background(),
		Server:      server,
		Attachments: []agentAttachment{{Name: "protocol.docx", Data: []byte("PK\x03\x04bytes")}},
	}
	fetched, err := server.agentTools()["fetch_url"].Run(context.Background(), env, map[string]any{"url": "https://example.com/reestr"})
	if err != nil || !fetched.OK {
		t.Fatalf("fetch_url: %+v err=%v", fetched, err)
	}
	view, _ := fetched.Data.(map[string]any)["view"].(string)
	for _, want := range []string{"/js/data.js", "/api/list", "Таблица реестра"} {
		if !strings.Contains(view, want) {
			t.Fatalf("компактный вид не содержит %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "<script") || strings.Contains(view, "<p>") {
		t.Fatalf("сырой HTML утёк в контекст модели:\n%s", view)
	}

	parsed, err := server.agentTools()["parse_file"].Run(context.Background(), env, map[string]any{})
	if err != nil || !parsed.OK {
		t.Fatalf("parse_file: %+v err=%v", parsed, err)
	}
	if text, _ := parsed.Data.(map[string]any)["text"].(string); text != "Протокол испытаний" {
		t.Fatalf("текст файла не дошёл: %q", text)
	}
}

// MCP-путь даёт те же инструменты без AGENT_INTERNAL_SECRET: `fetch_url` идёт
// через шлюз, менеджер уходит в X-Actor-Email, ответ разбирается как раньше.
func TestFetchUsesGatewayMCP(t *testing.T) {
	fake := newFakeGatewayMCP(t, fakeMCPOptions{
		toolResult: func(name string, args map[string]any, auth string) map[string]any {
			if name != "agent_fetch_url" {
				return mcpErrorResult("not_found", "не тот инструмент: "+name)
			}
			return mcpTextResult(`{"status":200,"content_type":"text/html; charset=utf-8","text":"<html><body><p>MCP страница</p></body></html>"}`)
		},
	})
	fake.setEnv(t)
	t.Setenv("AGENT_INTERNAL_SECRET", "")
	server := &Server{}
	env := &agentEnv{Ctx: context.Background(), Server: server, Email: "manager@tn.ru"}
	result, err := server.agentTools()["fetch_url"].Run(context.Background(), env, map[string]any{"url": "https://example.com/mcp"})
	if err != nil || !result.OK {
		t.Fatalf("fetch_url через MCP: %+v err=%v", result, err)
	}
	view, _ := result.Data.(map[string]any)["view"].(string)
	if !strings.Contains(view, "MCP страница") {
		t.Fatalf("компактный вид не содержит текст MCP-страницы: %q", view)
	}
	tools := fake.toolRecords()
	if len(tools) != 1 || tools[0].Tool != "agent_fetch_url" {
		t.Fatalf("ждали один вызов agent_fetch_url, получили %+v", tools)
	}
	if tools[0].Actor != "manager@tn.ru" {
		t.Fatalf("X-Actor-Email = %q", tools[0].Actor)
	}
}

// Файл ≤ 700 КиБ идёт `agent_parse_file` через MCP; больше — прежним
// multipart-путём `/internal/agent/file/parse`. Пути не смешиваются.
func TestParseUsesGatewayMCPForSmallAndLegacyForLarge(t *testing.T) {
	small := []byte("small file bytes")
	fake := newFakeGatewayMCP(t, fakeMCPOptions{
		toolResult: func(name string, args map[string]any, auth string) map[string]any {
			if name != "agent_parse_file" {
				return mcpErrorResult("not_found", "не тот инструмент: "+name)
			}
			return mcpTextResult(`{"kind":"docx","text":"Текст из MCP"}`)
		},
	})
	fake.setEnv(t)

	var legacyCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/agent/file/parse", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Service-Secret") != "test-agent-secret" {
			http.Error(w, `{"error":"bad service secret"}`, http.StatusForbidden)
			return
		}
		legacyCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"docx","text":"Текст из legacy"}`))
	})
	legacy := httptest.NewServer(mux)
	defer legacy.Close()
	t.Setenv("AGENT_SERVICE_URL", legacy.URL)
	t.Setenv("AGENT_INTERNAL_SECRET", "test-agent-secret")

	server := &Server{}
	env := &agentEnv{
		Ctx:         context.Background(),
		Server:      server,
		Email:       "manager@tn.ru",
		Attachments: []agentAttachment{{Name: "small.docx", Data: small}},
	}
	parsed, err := server.agentTools()["parse_file"].Run(context.Background(), env, map[string]any{})
	if err != nil || !parsed.OK {
		t.Fatalf("parse_file малого файла через MCP: %+v err=%v", parsed, err)
	}
	if text, _ := parsed.Data.(map[string]any)["text"].(string); text != "Текст из MCP" {
		t.Fatalf("малый файл должен идти через MCP, текст = %q", text)
	}
	if got := legacyCalls.Load(); got != 0 {
		t.Fatalf("малый файл не должен ходить в legacy, вызовов = %d", got)
	}
	tools := fake.toolRecords()
	if len(tools) != 1 || tools[0].Tool != "agent_parse_file" {
		t.Fatalf("ждали один вызов agent_parse_file: %+v", tools)
	}
	if tools[0].Args["file_name"] != "small.docx" {
		t.Fatalf("file_name = %#v", tools[0].Args["file_name"])
	}
	encoded, _ := tools[0].Args["content_base64"].(string)
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || string(decoded) != string(small) {
		t.Fatalf("content_base64 не равен файлу: err=%v, %q", err, decoded)
	}

	large := make([]byte, gatewayMCPParseMaxBytes+1)
	env.Attachments = []agentAttachment{{Name: "big.docx", Data: large}}
	parsed, err = server.agentTools()["parse_file"].Run(context.Background(), env, map[string]any{})
	if err != nil || !parsed.OK {
		t.Fatalf("parse_file большого файла legacy: %+v err=%v", parsed, err)
	}
	if text, _ := parsed.Data.(map[string]any)["text"].(string); text != "Текст из legacy" {
		t.Fatalf("большой файл должен идти прежним путём, текст = %q", text)
	}
	if got := legacyCalls.Load(); got != 1 {
		t.Fatalf("большой файл должен дать ровно один вызов legacy, получили %d", got)
	}
	if got := len(fake.toolRecords()); got != 1 {
		t.Fatalf("большой файл не должен уходить в MCP, tools/call = %d", got)
	}
}

// Флаг OFFERS_AGENT_MCP_ENABLED=false возвращает оба инструмента на прежний
// путь `/internal/agent/*`; шлюз не вызывается вовсе.
func TestFetchLegacyWhenFlagOff(t *testing.T) {
	fake := newFakeGatewayMCP(t, fakeMCPOptions{
		toolResult: func(name string, args map[string]any, auth string) map[string]any {
			return mcpErrorResult("internal", "MCP не должен вызываться при выключенном флаге")
		},
	})
	fake.setEnv(t)
	t.Setenv("OFFERS_AGENT_MCP_ENABLED", "false")

	var fetchCalls, parseCalls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/agent/fetch", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Service-Secret") != "test-agent-secret" {
			http.Error(w, `{"error":"bad service secret"}`, http.StatusForbidden)
			return
		}
		fetchCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":200,"content_type":"text/html","text":"<html><body>legacy страница</body></html>"}`))
	})
	mux.HandleFunc("/internal/agent/file/parse", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Service-Secret") != "test-agent-secret" {
			http.Error(w, `{"error":"bad service secret"}`, http.StatusForbidden)
			return
		}
		parseCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"docx","text":"legacy файл"}`))
	})
	legacy := httptest.NewServer(mux)
	defer legacy.Close()
	t.Setenv("AGENT_SERVICE_URL", legacy.URL)
	t.Setenv("AGENT_INTERNAL_SECRET", "test-agent-secret")

	server := &Server{}
	env := &agentEnv{
		Ctx:         context.Background(),
		Server:      server,
		Email:       "manager@tn.ru",
		Attachments: []agentAttachment{{Name: "a.docx", Data: []byte("x")}},
	}
	fetched, err := server.agentTools()["fetch_url"].Run(context.Background(), env, map[string]any{"url": "https://example.com/legacy"})
	if err != nil || !fetched.OK {
		t.Fatalf("fetch_url legacy: %+v err=%v", fetched, err)
	}
	if view, _ := fetched.Data.(map[string]any)["view"].(string); !strings.Contains(view, "legacy страница") {
		t.Fatalf("legacy-ответ не дошёл: %q", view)
	}
	parsed, err := server.agentTools()["parse_file"].Run(context.Background(), env, map[string]any{})
	if err != nil || !parsed.OK {
		t.Fatalf("parse_file legacy: %+v err=%v", parsed, err)
	}
	if text, _ := parsed.Data.(map[string]any)["text"].(string); text != "legacy файл" {
		t.Fatalf("legacy-разбор не дошёл: %q", text)
	}
	if fetchCalls.Load() != 1 || parseCalls.Load() != 1 {
		t.Fatalf("ждали по одному вызову legacy: fetch=%d parse=%d", fetchCalls.Load(), parseCalls.Load())
	}
	if fake.authCount() != 0 || len(fake.recordsCopy()) != 0 {
		t.Fatalf("при выключенном флаге MCP не должен вызываться: auth=%d records=%d", fake.authCount(), len(fake.recordsCopy()))
	}
}

// Вложение хода кодируется из base64 с проверкой: пустой файл и битый base64
// — отказ с понятным текстом, имя файла — то, что назвал человек.
func TestDecodeAgentAttachments(t *testing.T) {
	data := []byte("содержимое")
	out, err := decodeAgentAttachments([]botAgentAttachment{{Name: " данные.xlsx ", Base64: base64.StdEncoding.EncodeToString(data)}})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out) != 1 || out[0].Name != "данные.xlsx" || string(out[0].Data) != string(data) {
		t.Fatalf("вложение разобрано неверно: %+v", out)
	}
	if _, err := decodeAgentAttachments([]botAgentAttachment{{Name: "a.pdf", Base64: ""}}); err == nil {
		t.Fatal("пустой файл должен быть отказом")
	}
	if _, err := decodeAgentAttachments([]botAgentAttachment{{Name: "", Base64: "AAAA"}}); err == nil {
		t.Fatal("файл без имени должен быть отказом")
	}
	if _, err := decodeAgentAttachments([]botAgentAttachment{{Name: "a.pdf", Base64: "%%%"}}); err == nil {
		t.Fatal("битый base64 должен быть отказом")
	}
}
