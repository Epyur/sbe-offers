package main

// MCP-клиент шлюза SBE для инструментов агента КП `fetch_url` и `parse_file`
// (2026-12-30, фаза 3 единого MCP; план
// docs/superpowers/plans/2026-12-30-sbe-unified-mcp-phase3-plan.md §1.7, E1).
//
// Зачем. `agent_fetch_url` и `agent_parse_file` теперь живут в едином MCP шлюза
// (фаза 2); прямой путь `/internal/agent/*` остаётся запасным: `Render` — всегда
// (он не в MCP), крупные файлы > 700 КиБ — в multipart (тело MCP ≤ 1 МиБ), и
// откат при `OFFERS_AGENT_MCP_ENABLED=false`. Клиент ходит на
// `POST /api/gateway/mcp` по сервисному JWT: его выдаёт существующий
// `auth-service POST /internal/service-token` с `target_app_id="gateway"` и
// `X-Service-Secret: OFFERS_SERVICE_SECRET` (новых секретов нет). Шлюз проверяет
// подпись своим `GATEWAY_SERVICE_SECRET` и видит только тулы без scope.
//
// Актор: `X-Actor-Email` — email менеджера из хода агента, чтобы аудит шлюза
// (`agent_audit.email`) показывал менеджера, а не владельца приложения gateway.
// Невалидный/пустой email отбрасывается; ход из-за этого не падает.
//
// Секреты: сервисный JWT и `OFFERS_SERVICE_SECRET` не попадают в тексты ошибок
// и логи. Токен кэшируется до `exp - 30s` (если срок читается из JWT) или на
// 4 минуты из 5-минутного TTL; на 401 — один сброс токена и один повтор.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	gatewayMCPDefaultURL       = "http://gateway:3000/api/gateway/mcp"
	gatewayMCPDefaultAuthURL   = authDefaultURL // http://auth-service:3000 (kbclient.go)
	gatewayMCPCallTimeout      = 60 * time.Second
	gatewayMCPMaxResponseBytes = 4 << 20
	gatewayMCPTokenFallbackTTL = 4 * time.Minute
	gatewayMCPProtocolVersion  = "2025-06-18"
	gatewayMCPClientName       = "offers-service"
	// У offers-service отдельной версии нет — берём версию плагина (manifest.json).
	gatewayMCPClientVersion = "0.11.18"

	// gatewayMCPParseMaxBytes — предел `content_base64` у `agent_parse_file`:
	// 700 КиБ декодированных (sbe-gateway/gateway-service/tools_agent.go:214).
	// Файлы больше — прежним путём `AgentServiceClient.ParseFile` (multipart).
	gatewayMCPParseMaxBytes = 700 << 10
)

var (
	errGatewayMCPNotConfigured = errors.New("gateway MCP не настроен")
	errGatewayMCPUnauthorized  = errors.New("gateway MCP: 401 unauthorized")
)

// GatewayMCPClient — HTTP-клиент `POST /api/gateway/mcp` с сервисным JWT.
type GatewayMCPClient struct {
	mcpURL        string
	authURL       string
	serviceSecret string
	actorEmail    string
	hc            *http.Client

	mu          sync.Mutex
	token       string
	tokenExp    time.Time
	initialized bool
	nextID      int64
}

// NewGatewayMCPClient собирает клиент из окружения.
//
// `GATEWAY_MCP_URL` пустой/невалидный — дефолт docker-сети. `OFFERS_SERVICE_SECRET`
// пустой — клиент выключен (`enabled()`), вызов уходит прежним путём.
func NewGatewayMCPClient(actorEmail string) *GatewayMCPClient {
	auth := strings.TrimRight(strings.TrimSpace(os.Getenv("AUTH_SERVICE_URL")), "/")
	if auth == "" {
		auth = gatewayMCPDefaultAuthURL
	}
	return &GatewayMCPClient{
		mcpURL:        gatewayMCPURLFromEnv(),
		authURL:       auth,
		serviceSecret: os.Getenv("OFFERS_SERVICE_SECRET"),
		actorEmail:    normalizeActorEmail(actorEmail),
		hc:            &http.Client{Timeout: gatewayMCPCallTimeout},
	}
}

// enabled — MCP-путь включён: флаг не `"false"` (дефолт вкл.), есть секрет и URL.
func (c *GatewayMCPClient) enabled() bool {
	if c == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OFFERS_AGENT_MCP_ENABLED")), "false") {
		return false
	}
	return strings.TrimSpace(c.serviceSecret) != "" && strings.TrimSpace(c.mcpURL) != ""
}

// gatewayMCPURLFromEnv — адрес шлюза из env; пустой/невалидный — дефолт.
func gatewayMCPURLFromEnv() string {
	raw := strings.TrimSpace(os.Getenv("GATEWAY_MCP_URL"))
	if raw == "" {
		return gatewayMCPDefaultURL
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return gatewayMCPDefaultURL
	}
	return raw
}

// normalizeActorEmail — email менеджера для X-Actor-Email; невалидный — пустой
// (заголовок не отправляется, аудит возьмёт email из токена).
func normalizeActorEmail(raw string) string {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" || len(email) > 254 || !strings.Contains(email, "@") {
		return ""
	}
	for _, r := range email {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return ""
		}
	}
	return email
}

// Fetch — скачать страницу через MCP-тул шлюза `agent_fetch_url`.
func (c *GatewayMCPClient) Fetch(ctx context.Context, req AgentFetchRequest) (AgentFetchResult, error) {
	args := map[string]any{"url": req.URL}
	if method := strings.TrimSpace(req.Method); method != "" {
		args["method"] = method
	}
	if req.Body != "" {
		args["body"] = req.Body
	}
	if len(req.Headers) > 0 {
		args["headers"] = req.Headers
	}
	if req.TimeoutMs > 0 {
		args["timeout_ms"] = req.TimeoutMs
	}
	raw, err := c.callTool(ctx, "agent_fetch_url", args, gatewayMCPCallTimeout)
	if err != nil {
		return AgentFetchResult{}, err
	}
	var out struct {
		Status      int    `json:"status"`
		ContentType string `json:"content_type"`
		Text        string `json:"text"`
		// Шлюз добавляет их при обрезке ответа > 120 КиБ (текст уже усечён);
		// принимаем как часть контракта и не считаем ошибкой.
		Truncated bool `json:"truncated"`
		FullSize  int  `json:"full_size"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return AgentFetchResult{}, fmt.Errorf("gateway MCP вернул не JSON: %w", err)
	}
	return AgentFetchResult{Status: out.Status, ContentType: out.ContentType, Text: out.Text}, nil
}

// ParseFile — разобрать файл через MCP-тул шлюза `agent_parse_file`
// (`content_base64` ≤ 700 КиБ; большие файлы вызывающий ведёт прежним путём).
func (c *GatewayMCPClient) ParseFile(ctx context.Context, name string, data []byte) (AgentParseResult, error) {
	if strings.TrimSpace(name) == "" {
		return AgentParseResult{}, errors.New("нужно имя файла")
	}
	if len(data) > gatewayMCPParseMaxBytes {
		return AgentParseResult{}, fmt.Errorf("файл больше %d КиБ — инлайн-путь MCP не подходит", gatewayMCPParseMaxBytes>>10)
	}
	args := map[string]any{
		"content_base64": base64.StdEncoding.EncodeToString(data),
		"file_name":      name,
	}
	raw, err := c.callTool(ctx, "agent_parse_file", args, gatewayMCPCallTimeout)
	if err != nil {
		return AgentParseResult{}, err
	}
	var out struct {
		Kind   string           `json:"kind"`
		Text   string           `json:"text"`
		Title  string           `json:"title"` // игнорируется, как в фазе 2
		Sheets []map[string]any `json:"sheets"`
		Data   any              `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return AgentParseResult{}, fmt.Errorf("gateway MCP вернул не JSON: %w", err)
	}
	return AgentParseResult{Kind: out.Kind, Text: out.Text, Sheets: out.Sheets, Data: out.Data}, nil
}

// callTool — JSON-RPC `initialize` (один раз) + `tools/call`; на 401 один сброс
// токена и один повтор всего вызова.
func (c *GatewayMCPClient) callTool(ctx context.Context, name string, args map[string]any, timeout time.Duration) (json.RawMessage, error) {
	if !c.enabled() {
		return nil, errGatewayMCPNotConfigured
	}
	if timeout <= 0 {
		timeout = gatewayMCPCallTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	text, err := c.callToolOnce(ctx, name, args)
	if errors.Is(err, errGatewayMCPUnauthorized) {
		c.forgetToken()
		text, err = c.callToolOnce(ctx, name, args)
	}
	if err != nil {
		return nil, err
	}
	return json.RawMessage(text), nil
}

func (c *GatewayMCPClient) callToolOnce(ctx context.Context, name string, args map[string]any) (string, error) {
	if err := c.ensureInitialized(ctx); err != nil {
		return "", err
	}
	if args == nil {
		args = map[string]any{}
	}
	id := c.nextRequestID()
	result, err := c.doRPC(ctx, id, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", err
	}
	return c.parseToolResult(result)
}

// ensureInitialized — `initialize` один раз на клиент; ошибку (не 401)
// повторяет один раз, как требует контракт §1.7.
func (c *GatewayMCPClient) ensureInitialized(ctx context.Context) error {
	c.mu.Lock()
	ready := c.initialized
	c.mu.Unlock()
	if ready {
		return nil
	}
	params := map[string]any{
		"protocolVersion": gatewayMCPProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": gatewayMCPClientName, "version": gatewayMCPClientVersion},
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		id := c.nextRequestID()
		if _, err := c.doRPC(ctx, id, "initialize", params); err != nil {
			lastErr = err
			if errors.Is(err, errGatewayMCPUnauthorized) {
				return err
			}
			continue
		}
		c.mu.Lock()
		c.initialized = true
		c.mu.Unlock()
		return nil
	}
	return lastErr
}

func (c *GatewayMCPClient) parseToolResult(raw json.RawMessage) (string, error) {
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("gateway MCP вернул неожиданный result: %w", err)
	}
	text := ""
	if len(result.Content) > 0 {
		text = result.Content[0].Text
	}
	if result.IsError {
		return "", c.toolError(text)
	}
	if strings.TrimSpace(text) == "" {
		return "", errors.New("gateway MCP вернул пустой результат инструмента")
	}
	return text, nil
}

// toolError — `isError:true` → `{code, message}` в текст `code: message`.
func (c *GatewayMCPClient) toolError(text string) error {
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(text), &payload) == nil && (payload.Code != "" || payload.Message != "") {
		code := c.redact(strings.TrimSpace(payload.Code))
		message := c.redact(strings.TrimSpace(payload.Message))
		switch {
		case code != "" && message != "":
			return fmt.Errorf("%s: %s", code, message)
		case code != "":
			return errors.New(code)
		default:
			return errors.New(message)
		}
	}
	cleaned := strings.TrimSpace(c.redact(text))
	if cleaned == "" {
		cleaned = "ошибка инструмента"
	}
	return errors.New(truncateMCPText(cleaned, 300))
}

type gatewayMCPRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *GatewayMCPClient) doRPC(ctx context.Context, id int64, method string, params any) (json.RawMessage, error) {
	token, err := c.tokenFor(ctx)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, fmt.Errorf("собрать запрос MCP: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.mcpURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("собрать HTTP-запрос MCP: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.actorEmail != "" {
		req.Header.Set("X-Actor-Email", c.actorEmail)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if isGatewayMCPTimeout(err, ctx) {
			return nil, fmt.Errorf("gateway MCP не ответил вовремя: %s", c.redact(err.Error()))
		}
		return nil, fmt.Errorf("gateway MCP недоступен: %s", c.redact(err.Error()))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, gatewayMCPMaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("прочитать ответ gateway MCP: %s", c.redact(err.Error()))
	}
	if len(raw) > gatewayMCPMaxResponseBytes {
		return nil, fmt.Errorf("ответ gateway MCP больше %d МиБ", gatewayMCPMaxResponseBytes>>20)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errGatewayMCPUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gateway MCP ответил %d: %s", resp.StatusCode, c.httpErrorText(raw))
	}
	payload, err := decodeGatewayMCPPayload(raw)
	if err != nil {
		return nil, err
	}
	var rpc gatewayMCPRPCResponse
	if err := json.Unmarshal(payload, &rpc); err != nil {
		return nil, fmt.Errorf("gateway MCP ответил не JSON: %s", c.redact(truncateMCPText(string(payload), 300)))
	}
	if rpc.Error != nil {
		return nil, fmt.Errorf("MCP ошибка %d: %s", rpc.Error.Code, c.redact(rpc.Error.Message))
	}
	if len(rpc.ID) > 0 && strings.TrimSpace(string(rpc.ID)) != strconv.FormatInt(id, 10) {
		return nil, errors.New("неожиданный ответ MCP: другой id")
	}
	if len(rpc.Result) == 0 || string(rpc.Result) == "null" {
		return nil, errors.New("gateway MCP вернул пустой result")
	}
	return rpc.Result, nil
}

// decodeGatewayMCPPayload — JSON или SSE-строка `data:` (как §1.5).
func decodeGatewayMCPPayload(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("gateway MCP вернул пустое тело")
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return trimmed, nil
	}
	var last []byte
	for _, line := range strings.Split(string(trimmed), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		if json.Valid([]byte(data)) {
			last = []byte(data)
		}
	}
	if len(last) == 0 {
		return nil, errors.New("gateway MCP ответил не JSON")
	}
	return last, nil
}

func (c *GatewayMCPClient) httpErrorText(raw []byte) string {
	var payload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	text := ""
	if json.Unmarshal(raw, &payload) == nil && (payload.Error != "" || payload.Message != "") {
		switch {
		case payload.Error != "" && payload.Message != "":
			text = payload.Error + ": " + payload.Message
		case payload.Error != "":
			text = payload.Error
		default:
			text = payload.Message
		}
	} else {
		text = strings.TrimSpace(string(raw))
	}
	text = strings.Join(strings.Fields(c.redact(text)), " ")
	if text == "" {
		text = "без текста"
	}
	return truncateMCPText(text, 300)
}

func (c *GatewayMCPClient) tokenFor(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.token != "" && now.Before(c.tokenExp) {
		return c.token, nil
	}
	token, err := fetchServiceToken(ctx, c.authURL, c.serviceSecret, "gateway", c.hc)
	if err != nil {
		return "", fmt.Errorf("не удалось получить сервисный токен шлюза: %w", err)
	}
	c.token = token
	c.tokenExp = gatewayTokenExpiry(token, now)
	return token, nil
}

// forgetToken — сбросить закэшированный сервисный JWT (после 401).
func (c *GatewayMCPClient) forgetToken() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = ""
	c.tokenExp = time.Time{}
}

// gatewayTokenExpiry — срок кэша токена: `exp - 30s`, если срок читается из
// полезной нагрузки JWT; иначе запас `now + 4m` (TTL сервисного токена 5 мин).
func gatewayTokenExpiry(token string, now time.Time) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) == 3 {
		if payload, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var claims struct {
				Exp int64 `json:"exp"`
			}
			if json.Unmarshal(payload, &claims) == nil && claims.Exp > 0 {
				exp := time.Unix(claims.Exp, 0).Add(-30 * time.Second)
				if exp.After(now) {
					return exp
				}
				return now
			}
		}
	}
	return now.Add(gatewayMCPTokenFallbackTTL)
}

func (c *GatewayMCPClient) nextRequestID() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	return c.nextID
}

func (c *GatewayMCPClient) redact(s string) string {
	if c == nil || s == "" {
		return s
	}
	c.mu.Lock()
	token := c.token
	c.mu.Unlock()
	if token != "" {
		s = strings.ReplaceAll(s, token, "[redacted]")
	}
	if c.serviceSecret != "" {
		s = strings.ReplaceAll(s, c.serviceSecret, "[redacted]")
	}
	return s
}

func isGatewayMCPTimeout(err error, ctx context.Context) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	var timeoutErr interface{ Timeout() bool }
	return errors.As(err, &timeoutErr) && timeoutErr.Timeout()
}

func truncateMCPText(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit]) + "…"
}
