package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"nraft.do/backend/internal/model"
)

func TestOpenRouterFree_FetchModels_FiltersUnsupportedAndPreservesOrder(t *testing.T) {
	tempDir := t.TempDir()

	mockOpenRouter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"data": [
				{
					"id": "anthropic/claude-3.5-sonnet",
					"name": "Anthropic: Claude 3.5 Sonnet",
					"architecture": {
						"modality": "text+image->text",
						"input_modalities": ["text", "image"],
						"output_modalities": ["text"]
					},
					"pricing": {"prompt": "0.000003", "completion": "0.000015"},
					"supported_parameters": ["temperature", "top_p", "max_tokens", "tools"]
				},
				{
					"id": "scaledown/toolcall:free",
					"name": "Scaledown: Toolcall (free)",
					"architecture": {
						"modality": "text->text",
						"input_modalities": ["text"],
						"output_modalities": ["text"]
					},
					"pricing": {"prompt": "0", "completion": "0"},
					"supported_parameters": ["tools", "tool_choice"]
				},
				{
					"id": "scaledown/toolcall-fast:free",
					"name": "Scaledown: Toolcall Fast (free)",
					"architecture": {
						"modality": "text->text",
						"input_modalities": ["text"],
						"output_modalities": ["text"]
					},
					"pricing": {"prompt": "0", "completion": "0"},
					"supported_parameters": ["tools", "tool_choice", "parallel_tool_calls"]
				},
				{
					"id": "vendor/future-tool-only:free",
					"name": "Future Tool Router (free)",
					"architecture": {
						"modality": "text->text",
						"input_modalities": ["text"],
						"output_modalities": ["text"]
					},
					"pricing": {"prompt": "0", "completion": "0"},
					"supported_parameters": ["tools", "tool_choice"]
				},
				{
					"id": "~recursive/flint-latest:free",
					"name": "Recursive Flint Alias (free)",
					"architecture": {
						"modality": "text->text",
						"input_modalities": ["text"],
						"output_modalities": ["text"]
					},
					"pricing": {"prompt": "0", "completion": "0"},
					"supported_parameters": ["temperature", "max_tokens"]
				},
				{
					"id": "meta-llama/llama-guard-3:free",
					"name": "Meta: Llama Guard 3 (free)",
					"architecture": {
						"modality": "text->text",
						"input_modalities": ["text"],
						"output_modalities": ["text"]
					},
					"pricing": {"prompt": "0", "completion": "0"},
					"supported_parameters": ["temperature", "max_tokens"]
				},
				{
					"id": "google/shieldgemma-9b:free",
					"name": "Google: ShieldGemma 9B",
					"supported_parameters": ["temperature"]
				},
				{
					"id": "openai/gpt-oss-safeguard-20b:free",
					"name": "OpenAI: Safeguard 20B",
					"supported_parameters": ["temperature"]
				},
				{
					"id": "google/gemini-2.5-flash:free",
					"name": "Google: Gemini 2.5 Flash (free)",
					"architecture": {
						"modality": "text+image->text",
						"input_modalities": ["text", "image"],
						"output_modalities": ["text"]
					},
					"pricing": {"prompt": "0", "completion": "0"},
					"supported_parameters": ["temperature", "reasoning"]
				},
				{
					"id": "openrouter/free",
					"name": "Free Models Router",
					"architecture": {
						"modality": "text+image->text",
						"input_modalities": ["text", "image"],
						"output_modalities": ["text"]
					},
					"supported_parameters": ["temperature", "max_tokens"]
				}
			]
		}`)
	}))
	defer mockOpenRouter.Close()

	aiH := &AIHandler{DataDir: tempDir, AllowLocalhostForTest: true}
	r := chi.NewRouter()
	r.Post("/api/v1/workspaces/{ws}/ai/models", aiH.FetchModels)

	reqBody := `{"provider":"openrouter","baseUrl":"` + mockOpenRouter.URL + `/api/v1","apiKey":"sk-or-v1-test"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/ws-1/ai/models", strings.NewReader(reqBody))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("FetchModels 預期 HTTP 200，實際: %d (%s)", rec.Code, rec.Body.String())
	}

	var resp struct {
		Code int `json:"code"`
		Data struct {
			Count  int             `json:"count"`
			Models []AIModelOption `json:"models"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析回應失敗: %v", err)
	}

	wantIDs := []string{
		"anthropic/claude-3.5-sonnet",
		"google/gemini-2.5-flash:free",
		"openrouter/free",
	}
	if resp.Data.Count != len(wantIDs) || len(resp.Data.Models) != len(wantIDs) {
		t.Fatalf("預期僅保留 %d 個合法對話模型，實際 %d: %+v", len(wantIDs), resp.Data.Count, resp.Data.Models)
	}
	for i, wantID := range wantIDs {
		if resp.Data.Models[i].ID != wantID {
			t.Errorf("模型索引 %d 順序或過濾結果不符：預期 %q，實際 %q", i, wantID, resp.Data.Models[i].ID)
		}
	}
	if resp.Data.Models[2].Pricing == nil || !resp.Data.Models[2].Pricing.IsFree {
		t.Errorf("openrouter/free 應自動標記為免費模型: %+v", resp.Data.Models[2].Pricing)
	}

	// 驗證 FetchModels 順手更新免費模型快取（排除 openrouter/free 本身，並正確記錄 SupportsImage）
	cached, ok := aiH.getOpenRouterFreeModelsCache(mockOpenRouter.URL + "/api/v1")
	if !ok || len(cached) != 1 || cached[0].ID != "google/gemini-2.5-flash:free" || !cached[0].SupportsImage {
		t.Fatalf("FetchModels 寫入之免費模型快取不符預期: ok=%v, cached=%+v", ok, cached)
	}
}

func TestOpenRouterFree_ExtractUpstreamErrorMessage_MetadataAndPrivacyHint(t *testing.T) {
	// 1. 解析 metadata.raw（內嵌 JSON）與 provider_name，且保留原始 message
	rawBody := []byte(`{
		"error": {
			"message": "Provider returned error",
			"code": 429,
			"metadata": {
				"provider_name": "Chutes",
				"raw": "{\"error\":{\"message\":\"Free tier upstream rate limit exceeded\"}}"
			}
		}
	}`)
	msg := extractUpstreamErrorMessage(http.StatusTooManyRequests, rawBody)
	if !strings.Contains(msg, "Provider returned error") {
		t.Errorf("應保留原本 error.message，實際: %q", msg)
	}
	if !strings.Contains(msg, "Chutes") || !strings.Contains(msg, "Free tier upstream rate limit exceeded") {
		t.Errorf("應解析出 provider_name 與內嵌 raw 詳情，實際: %q", msg)
	}
	if utf8.RuneCountInString(msg) > 360 {
		t.Errorf("錯誤訊息長度不得超過 360 runes，實際: %d", utf8.RuneCountInString(msg))
	}

	// 2. data policy 404 附加繁中隱私設定連結指引
	policyBody := []byte(`{
		"error": {
			"message": "No endpoints found matching your data policy (Free model publication).",
			"code": 404
		}
	}`)
	policyMsg := extractUpstreamErrorMessage(http.StatusNotFound, policyBody)
	if !strings.Contains(policyMsg, "No endpoints found matching your data policy") {
		t.Errorf("應保留原始 data policy 錯誤訊息，實際: %q", policyMsg)
	}
	if !strings.Contains(policyMsg, "https://openrouter.ai/settings/privacy") || !strings.Contains(policyMsg, "Free model publication") {
		t.Errorf("data policy 錯誤應附加繁中隱私設定連結指引，實際: %q", policyMsg)
	}
	if utf8.RuneCountInString(policyMsg) > 360 {
		t.Errorf("附加指引後總長度不得超過 360 runes，實際: %d", utf8.RuneCountInString(policyMsg))
	}

	// 3. 超長 raw 字串截斷不超過 360 runes 且 UTF-8 合法
	longDetail := strings.Repeat("過載錯誤詳情", 120)
	longPayload, _ := json.Marshal(map[string]interface{}{
		"error": map[string]interface{}{
			"message": "Provider returned error",
			"metadata": map[string]interface{}{
				"provider_name": "Venice",
				"raw":           longDetail,
			},
		},
	})
	longMsg := extractUpstreamErrorMessage(http.StatusBadGateway, longPayload)
	if !utf8.ValidString(longMsg) {
		t.Errorf("截斷後字串必須為合法 UTF-8")
	}
	if utf8.RuneCountInString(longMsg) > 360 {
		t.Errorf("超長訊息應截斷於 360 runes 內，實際: %d", utf8.RuneCountInString(longMsg))
	}
}

func TestOpenRouterFree_HistoryMergeAndDocTextTruncation(t *testing.T) {
	tempDir := t.TempDir()

	// 1. 單元驗證 normalizeAIHistoryTurns 合併相鄰同角色並守住圖片數量上限
	const samplePNG = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII="
	turns, err := normalizeAIHistoryTurns([]AIChatHistoryMessage{
		{Role: "user", Content: "第一句", Images: []string{samplePNG, samplePNG}},
		{Role: "system", Content: "非法角色應被濾除"},
		{Role: "user", Content: "   "},
		{Role: "user", Content: "第二句", Images: []string{samplePNG, samplePNG, samplePNG}},
		{Role: "ai", Content: "回覆一"},
		{Role: "assistant", Content: "回覆二"},
		{Role: "user", Content: "追問一"},
	}, 12)
	if err != nil {
		t.Fatalf("normalizeAIHistoryTurns 失敗: %v", err)
	}
	if len(turns) != 3 {
		t.Fatalf("預期合併為 3 輪 [user, assistant, user]，實際 %d: %+v", len(turns), turns)
	}
	if turns[0].Role != "user" || turns[0].Text != "第一句\n\n第二句" {
		t.Errorf("相鄰 user 應以 \\n\\n 合併，實際: %+v", turns[0])
	}
	if len(turns[0].Images) != aiMaxImagesPerMessage {
		t.Errorf("合併後單輪圖片應守住上限 %d，實際: %d", aiMaxImagesPerMessage, len(turns[0].Images))
	}
	if turns[1].Role != "assistant" || turns[1].Text != "回覆一\n\n回覆二" {
		t.Errorf("相鄰 assistant 應以 \\n\\n 合併，實際: %+v", turns[1])
	}

	// 2. 端對端驗證 StreamChat：history 最後為 user 時與當次 userContent 合併，且免費模型 DocText 截斷於 48000 runes
	var receivedPayload map[string]interface{}
	mockOpenRouter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &receivedPayload)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer mockOpenRouter.Close()

	router := setupAIHandlerTestRouter(t, tempDir, true)
	hugeDoc := strings.Repeat("繁", 52000)
	reqObj := map[string]interface{}{
		"provider": "openrouter",
		"baseUrl":  mockOpenRouter.URL + "/api/v1",
		"apiKey":   "sk-or-v1-test",
		"model":    "google/gemma-3-27b-it:free",
		"docTitle": "超長技術白皮書",
		"docText":  hugeDoc,
		"prompt":   "請整理重點",
		"history": []map[string]interface{}{
			{"role": "user", "content": "歷史問題 A"},
			{"role": "user", "content": "歷史問題 B"},
		},
	}
	reqBytes, _ := json.Marshal(reqObj)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/ws-1/ai/chat", strings.NewReader(string(reqBytes)))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("預期 HTTP 200，實際: %d (%s)", rec.Code, rec.Body.String())
	}
	msgs, _ := receivedPayload["messages"].([]interface{})
	if len(msgs) != 2 {
		t.Fatalf("history 皆為 user 時應與當次提問合併為 [system, user] 共 2 則，實際 %d: %#v", len(msgs), msgs)
	}
	userMsg, _ := msgs[1].(map[string]interface{})
	userContent, _ := userMsg["content"].(string)
	if !strings.Contains(userContent, "歷史問題 A\n\n歷史問題 B\n\n【文件標題】：超長技術白皮書") {
		t.Errorf("連續 user 歷史與當次提問未正確合併: 前 120 runes=%q", truncateRunesWithEllipsis(userContent, 120))
	}
	if !strings.Contains(userContent, "...[文件上下文過長，已自動節錄前段重點以符合模型上下文限制]") {
		t.Errorf("免費模型超長 DocText 應附上截斷提示")
	}
	if strings.Count(userContent, "繁") != 48000 {
		t.Errorf("OpenRouter 免費模型 DocText 應精準截斷至 48000 runes，實際保留 %d 個", strings.Count(userContent, "繁"))
	}
}

func TestOpenRouterFree_SameModel400SelfHeal(t *testing.T) {
	t.Run("system role 不支援合併入 user 重試成功", func(t *testing.T) {
		tempDir := t.TempDir()
		var mu sync.Mutex
		var attempts []map[string]interface{}

		mockOR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			attempts = append(attempts, payload)
			attemptNum := len(attempts)
			mu.Unlock()

			if attemptNum == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"Provider returned error","code":400,"metadata":{"raw":"{\"error\":{\"message\":\"Developer instruction is not enabled for models/gemma-3-27b-it\"}}"}}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"自癒成功\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer mockOR.Close()

		router := setupAIHandlerTestRouter(t, tempDir, true)
		reqBody := `{"provider":"openrouter","baseUrl":"` + mockOR.URL + `/api/v1","apiKey":"sk-or-test","model":"google/gemma-3-27b-it:free","prompt":"哈囉"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/ws-1/ai/chat", strings.NewReader(reqBody))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("預期同模型自癒後回傳 200，實際 %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "自癒成功") {
			t.Errorf("未收到自癒後串流內容: %s", rec.Body.String())
		}
		if rec.Header().Get("X-AI-Resolved-Model") != "google/gemma-3-27b-it:free" {
			t.Errorf("X-AI-Resolved-Model 應維持原模型，實際: %q", rec.Header().Get("X-AI-Resolved-Model"))
		}
		if rec.Header().Get("X-AI-Fallback-From") != "" {
			t.Errorf("同模型自癒不應設定 X-AI-Fallback-From，實際: %q", rec.Header().Get("X-AI-Fallback-From"))
		}

		mu.Lock()
		defer mu.Unlock()
		if len(attempts) != 2 {
			t.Fatalf("預期同模型重試共 2 次，實際 %d", len(attempts))
		}
		if attempts[1]["model"] != "google/gemma-3-27b-it:free" {
			t.Errorf("重試應維持同一模型，實際: %v", attempts[1]["model"])
		}
		msgs2, _ := attempts[1]["messages"].([]interface{})
		if len(msgs2) != 1 {
			t.Fatalf("合併 system 後預期僅剩 1 則 user 訊息，實際 %d: %#v", len(msgs2), msgs2)
		}
		firstMsg := msgs2[0].(map[string]interface{})
		if firstMsg["role"] != "user" {
			t.Errorf("重試訊息不得含 system role，實際 role=%v", firstMsg["role"])
		}
		if content, _ := firstMsg["content"].(string); !strings.Contains(content, "Nimbus") || !strings.Contains(content, "Glow") || !strings.Contains(content, "哈囉") {
			t.Errorf("system prompt 應併入首則 user 訊息並包含 Nimbus 與 Glow，實際: %q", content)
		}
	})

	t.Run("reasoning 與 top_p 參數不支援剝除後同模型重試成功", func(t *testing.T) {
		tempDir := t.TempDir()
		var mu sync.Mutex
		var attempts []map[string]interface{}

		mockOR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			attempts = append(attempts, payload)
			attemptNum := len(attempts)
			mu.Unlock()

			if attemptNum == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"Unsupported parameter: reasoning and top_p are not supported"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"去參數重試成功\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer mockOR.Close()

		router := setupAIHandlerTestRouter(t, tempDir, true)
		reqBody := `{
			"provider":"openrouter",
			"baseUrl":"` + mockOR.URL + `/api/v1",
			"apiKey":"sk-or-test",
			"model":"qwen/qwen3-coder:free",
			"prompt":"寫個排序",
			"temperature":0.4,
			"topP":0.9,
			"maxTokens":1024,
			"reasoningEffort":"high"
		}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/ws-1/ai/chat", strings.NewReader(reqBody))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("預期剝除參數自癒後回傳 200，實際 %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "去參數重試成功") {
			t.Errorf("未收到自癒後串流內容: %s", rec.Body.String())
		}

		mu.Lock()
		defer mu.Unlock()
		if len(attempts) != 2 {
			t.Fatalf("預期同模型重試共 2 次，實際 %d", len(attempts))
		}
		for _, forbiddenKey := range []string{"temperature", "top_p", "max_tokens", "reasoning", "reasoning_effort"} {
			if _, exists := attempts[1][forbiddenKey]; exists {
				t.Errorf("第二次重試應已剝除可選參數 %q，實際 payload=%+v", forbiddenKey, attempts[1])
			}
		}
	})
}

func TestOpenRouterFree_CrossModelFallbackAndSSEPeekError(t *testing.T) {
	t.Run("scaledown/toolcall:free 起手直接改導 openrouter/free", func(t *testing.T) {
		tempDir := t.TempDir()
		var requestedModels []string

		mockOR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			m, _ := payload["model"].(string)
			requestedModels = append(requestedModels, m)

			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"路由成功\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer mockOR.Close()

		router := setupAIHandlerTestRouter(t, tempDir, true)
		reqBody := `{"provider":"openrouter","baseUrl":"` + mockOR.URL + `/api/v1","apiKey":"sk-or-test","model":"scaledown/toolcall:free","prompt":"你好"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/ws-1/ai/chat", strings.NewReader(reqBody))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("預期 HTTP 200，實際 %d: %s", rec.Code, rec.Body.String())
		}
		if len(requestedModels) != 1 || requestedModels[0] != "openrouter/free" {
			t.Fatalf("toolcall 模型應跳過直接呼叫 openrouter/free，實際呼叫序: %v", requestedModels)
		}
		if rec.Header().Get("X-AI-Resolved-Model") != "openrouter/free" {
			t.Errorf("預期 X-AI-Resolved-Model=openrouter/free，實際: %q", rec.Header().Get("X-AI-Resolved-Model"))
		}
		if rec.Header().Get("X-AI-Fallback-From") != "scaledown/toolcall:free" {
			t.Errorf("預期 X-AI-Fallback-From=scaledown/toolcall:free，實際: %q", rec.Header().Get("X-AI-Fallback-From"))
		}
	})

	t.Run("429 限流與帶圖優先視覺免費模型備援", func(t *testing.T) {
		tempDir := t.TempDir()
		const samplePNG = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII="
		var mu sync.Mutex
		var requestedModels []string

		mockOR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/models" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{
					"data": [
						{
							"id": "meta-llama/llama-3.3-70b-instruct:free",
							"name": "Llama 3.3 Text Only (free)",
							"architecture": {"modality":"text->text","input_modalities":["text"],"output_modalities":["text"]},
							"supported_parameters": ["temperature", "max_tokens"]
						},
						{
							"id": "google/gemma-4-31b-it:free",
							"name": "Google Gemma 4 31B VL (free)",
							"architecture": {"modality":"text+image->text","input_modalities":["text","image"],"output_modalities":["text"]},
							"supported_parameters": ["temperature", "max_tokens"]
						}
					]
				}`)
				return
			}

			var payload map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			m, _ := payload["model"].(string)
			mu.Lock()
			requestedModels = append(requestedModels, m)
			mu.Unlock()

			if m == "qwen/qwen3-vl:free" || m == "openrouter/free" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"message":"Rate limit exceeded: free-models-per-min"}}`)
				return
			}

			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"視覺免費模型救援成功\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer mockOR.Close()

		router := setupAIHandlerTestRouter(t, tempDir, true)
		reqBytes, _ := json.Marshal(map[string]interface{}{
			"provider": "openrouter",
			"baseUrl":  mockOR.URL + "/api/v1",
			"apiKey":   "sk-or-test",
			"model":    "qwen/qwen3-vl:free",
			"prompt":   "描述這張圖",
			"images":   []string{samplePNG},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/ws-1/ai/chat", strings.NewReader(string(reqBytes)))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("預期跨免費模型備援成功 (200)，實際 %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "視覺免費模型救援成功") {
			t.Errorf("未收到預期串流文字: %s", rec.Body.String())
		}
		if rec.Header().Get("X-AI-Resolved-Model") != "google/gemma-4-31b-it:free" {
			t.Errorf("帶圖備援應優先選中支援 image 之免費模型 google/gemma-4-31b-it:free，實際: %q", rec.Header().Get("X-AI-Resolved-Model"))
		}
		if rec.Header().Get("X-AI-Fallback-From") != "qwen/qwen3-vl:free" {
			t.Errorf("X-AI-Fallback-From 應為原始請求模型，實際: %q", rec.Header().Get("X-AI-Fallback-From"))
		}

		mu.Lock()
		gotSeq := append([]string(nil), requestedModels...)
		mu.Unlock()
		wantSeq := []string{"qwen/qwen3-vl:free", "openrouter/free", "google/gemma-4-31b-it:free"}
		if strings.Join(gotSeq, ",") != strings.Join(wantSeq, ",") {
			t.Errorf("候選嘗試順序不符預期：want=%v got=%v", wantSeq, gotSeq)
		}
	})

	t.Run("HTTP 200 SSE 首包內嵌 error JSON 攔截後自動備援成功", func(t *testing.T) {
		tempDir := t.TempDir()
		var requestedModels []string

		mockOR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			m, _ := payload["model"].(string)
			requestedModels = append(requestedModels, m)

			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if m == "deepseek/deepseek-r1:free" {
				_, _ = io.WriteString(w, ": OPENROUTER PROCESSING\n\n")
				_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"Provider returned error\",\"code\":502,\"metadata\":{\"provider_name\":\"Chutes\"}}}\n\n")
				return
			}
			_, _ = io.WriteString(w, ": OPENROUTER PROCESSING\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"首包攔截備援成功\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer mockOR.Close()

		router := setupAIHandlerTestRouter(t, tempDir, true)
		reqBody := `{"provider":"openrouter","baseUrl":"` + mockOR.URL + `/api/v1","apiKey":"sk-or-test","model":"deepseek/deepseek-r1:free","prompt":"分析架構"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/ws-1/ai/chat", strings.NewReader(reqBody))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("預期攔截 SSE 200 error 後備援成功回 200，實際 %d: %s", rec.Code, rec.Body.String())
		}
		bodyStr := rec.Body.String()
		if strings.Contains(bodyStr, "Provider returned error") {
			t.Errorf("被攔截的首包錯誤不應洩漏至最終 SSE 回應流: %s", bodyStr)
		}
		if strings.Contains(bodyStr, ": OPENROUTER PROCESSING") {
			t.Errorf("SSE keepalive 註解行不應透傳入回應流: %s", bodyStr)
		}
		if !strings.Contains(bodyStr, "首包攔截備援成功") {
			t.Errorf("應收到備援模型串流回應，實際: %s", bodyStr)
		}
		if rec.Header().Get("X-AI-Resolved-Model") != "openrouter/free" {
			t.Errorf("預期 X-AI-Resolved-Model=openrouter/free，實際: %q", rec.Header().Get("X-AI-Resolved-Model"))
		}
		if rec.Header().Get("X-AI-Fallback-From") != "deepseek/deepseek-r1:free" {
			t.Errorf("預期 X-AI-Fallback-From=deepseek/deepseek-r1:free，實際: %q", rec.Header().Get("X-AI-Fallback-From"))
		}
		if len(requestedModels) != 2 || requestedModels[0] != "deepseek/deepseek-r1:free" || requestedModels[1] != "openrouter/free" {
			t.Errorf("預期依序呼叫 deepseek/deepseek-r1:free -> openrouter/free，實際: %v", requestedModels)
		}
	})

	t.Run("所有免費候選均失敗時真實回傳錯誤與 X-AI-Upstream-Error 絕不降級離線", func(t *testing.T) {
		tempDir := t.TempDir()
		mockOR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/models" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"Provider returned error","code":429,"metadata":{"raw":"upstream free quota exhausted","provider_name":"Venice"}}}`)
		}))
		defer mockOR.Close()

		router := setupAIHandlerTestRouter(t, tempDir, true)
		reqBody := `{"provider":"openrouter","baseUrl":"` + mockOR.URL + `/api/v1","apiKey":"sk-or-test","model":"google/gemma-3-27b-it:free","prompt":"hello"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/ws-1/ai/chat", strings.NewReader(reqBody))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("全失敗時應回傳真實 HTTP 429，實際 %d: %s", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-AI-Upstream-Error") != "1" {
			t.Errorf("必須附帶 X-AI-Upstream-Error: 1")
		}
		if !strings.Contains(rec.Body.String(), "upstream free quota exhausted") || !strings.Contains(rec.Body.String(), "openrouter/free") {
			t.Errorf("錯誤回應應包含嘗試摘要與上游真實詳情，實際: %s", rec.Body.String())
		}
	})
}

func TestOpenRouterFree_NoRetryGuardForFatalAndPaidModels(t *testing.T) {
	fatalCases := []struct {
		name       string
		statusCode int
		body       string
		wantSubstr string
	}{
		{
			name:       "HTTP 401 金鑰無效不重試",
			statusCode: http.StatusUnauthorized,
			body:       `{"error":{"message":"Invalid OpenRouter API key"}}`,
			wantSubstr: "Invalid OpenRouter API key",
		},
		{
			name:       "HTTP 402 餘額不足不重試",
			statusCode: http.StatusPaymentRequired,
			body:       `{"error":{"message":"Insufficient credits"}}`,
			wantSubstr: "Insufficient credits",
		},
		{
			name:       "HTTP 404 data policy 限制不重試且附隱私指引",
			statusCode: http.StatusNotFound,
			body:       `{"error":{"message":"No endpoints found matching your data policy (Free model publication)."}}`,
			wantSubstr: "https://openrouter.ai/settings/privacy",
		},
	}

	for _, tc := range fatalCases {
		t.Run(tc.name, func(t *testing.T) {
			tempDir := t.TempDir()
			var hits atomic.Int32
			mockOR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer mockOR.Close()

			router := setupAIHandlerTestRouter(t, tempDir, true)
			reqBody := `{"provider":"openrouter","baseUrl":"` + mockOR.URL + `/api/v1","apiKey":"sk-or-test","model":"google/gemma-3-27b-it:free","prompt":"test"}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/ws-1/ai/chat", strings.NewReader(reqBody))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if hits.Load() != 1 {
				t.Fatalf("不可重試錯誤應僅呼叫上游 1 次，實際呼叫 %d 次", hits.Load())
			}
			if rec.Code != tc.statusCode {
				t.Fatalf("預期原實回傳 HTTP %d，實際 %d (%s)", tc.statusCode, rec.Code, rec.Body.String())
			}
			if rec.Header().Get("X-AI-Upstream-Error") != "1" {
				t.Errorf("必須附帶 X-AI-Upstream-Error: 1")
			}
			if !strings.Contains(rec.Body.String(), tc.wantSubstr) {
				t.Errorf("錯誤訊息應包含 %q，實際: %s", tc.wantSubstr, rec.Body.String())
			}
		})
	}

	// 付費模型遇 429 / 502 絕不可捲入免費模型備援流程，僅呼叫上游 1 次且原樣回報
	for _, status := range []int{http.StatusTooManyRequests, http.StatusBadGateway} {
		t.Run("付費模型遇錯誤不重試不切免費模型", func(t *testing.T) {
			tempDir := t.TempDir()
			var hits atomic.Int32
			mockOR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":{"message":"Paid model upstream busy"}}`)
			}))
			defer mockOR.Close()

			router := setupAIHandlerTestRouter(t, tempDir, true)
			reqBody := `{"provider":"openrouter","baseUrl":"` + mockOR.URL + `/api/v1","apiKey":"sk-or-test","model":"anthropic/claude-3.5-sonnet","prompt":"test"}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/ws-1/ai/chat", strings.NewReader(reqBody))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if hits.Load() != 1 {
				t.Fatalf("付費模型遇 HTTP %d 僅應呼叫上游 1 次，實際 %d 次", status, hits.Load())
			}
			if rec.Code != status {
				t.Fatalf("預期回傳 HTTP %d，實際 %d", status, rec.Code)
			}
			if rec.Header().Get("X-AI-Upstream-Error") != "1" {
				t.Errorf("必須附帶 X-AI-Upstream-Error: 1")
			}
			if rec.Header().Get("X-AI-Fallback-From") != "" {
				t.Errorf("付費模型不應產生 X-AI-Fallback-From，實際: %q", rec.Header().Get("X-AI-Fallback-From"))
			}
		})
	}
}

func TestOpenRouterFree_ExecuteStructuredJSON_PrefersOpenRouterFreeFallback(t *testing.T) {
	tmpDir := t.TempDir()
	owner := model.User{
		ID:                 "usr-or-free-struct",
		Email:              "orfree@example.com",
		PasswordHash:       "hash",
		Workspaces:         []string{"ws-or-free"},
		DefaultWorkspaceID: "ws-or-free",
		CreatedAt:          time.Now().UnixMilli(),
	}

	var mu sync.Mutex
	var requestedModels []string
	mockOR := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		m, _ := payload["model"].(string)
		mu.Lock()
		requestedModels = append(requestedModels, m)
		mu.Unlock()

		if m == "google/gemma-3-27b-it:free" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"Rate limit exceeded"}}`)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"model": m,
			"choices": []map[string]interface{}{
				{"message": map[string]interface{}{"role": "assistant", "content": `{"summary":"ok"}`}},
			},
			"usage": map[string]interface{}{"total_tokens": 20},
		})
	}))
	defer mockOR.Close()

	seedHostFoundationUserAndWorkspace(t, tmpDir, owner, model.WorkspaceMeta{
		WorkspaceID: "ws-or-free",
		Name:        "OpenRouter Free Space",
		OwnerEmail:  owner.Email,
		Members:     []model.WorkspaceMember{{Email: owner.Email, Role: "owner"}},
		DocMeta:     map[string]model.DocSummary{},
		Settings: model.WorkspaceSettings{
			AIProvider: "openrouter",
			AIKey:      "sk-or-v1-free",
			AIBaseURL:  mockOR.URL + "/api/v1",
			AIModel:    "google/gemma-3-27b-it:free",
		},
	})

	aiH := &AIHandler{DataDir: tmpDir, AllowLocalhostForTest: true}
	authReq := makeAuthRequest(http.MethodPost, "/api/v1/workspaces/ws-or-free/ai", nil, owner.ID, "ws-or-free")

	// 1. 免費模型遇 429 應回退至 openrouter/free 而非付費 google/gemini-2.5-flash
	res, err := aiH.ExecuteStructuredJSON(context.Background(), authReq, "ws-or-free", StructuredAIRequest{
		UserPrompt: "提煉摘要",
	})
	if err != nil {
		t.Fatalf("ExecuteStructuredJSON 免費回退失敗: %v", err)
	}
	if res.Model != "openrouter/free" {
		t.Fatalf("免費模型應優先回退至 openrouter/free，實際: %q", res.Model)
	}

	// 2. toolcall:free 直接改導 openrouter/free
	mu.Lock()
	requestedModels = nil
	mu.Unlock()
	res2, err := aiH.ExecuteStructuredJSON(context.Background(), authReq, "ws-or-free", StructuredAIRequest{
		UserPrompt: "提煉摘要",
		Model:      "scaledown/toolcall:free",
	})
	if err != nil {
		t.Fatalf("toolcall:free 結構化改導失敗: %v", err)
	}
	if res2.Model != "openrouter/free" {
		t.Fatalf("toolcall:free 應直接改導 openrouter/free，實際: %q", res2.Model)
	}
	mu.Lock()
	gotModels := append([]string(nil), requestedModels...)
	mu.Unlock()
	if len(gotModels) != 1 || gotModels[0] != "openrouter/free" {
		t.Fatalf("toolcall:free 不應發往原模型，實際呼叫序: %v", gotModels)
	}
}

func TestOpenRouterFree_StreamingClientTimeoutsAndMainCORSExposedHeaders(t *testing.T) {
	// 1. 驗證 newSafeStreamingHTTPClient 將 ResponseHeaderTimeout 維持 60s 並將總逾時放寬至 5 分鐘
	aiH := &AIHandler{}
	client := aiH.newSafeStreamingHTTPClient(60 * time.Second)
	defer client.CloseIdleConnections()

	if client.Timeout != 5*time.Minute {
		t.Errorf("串流 Client.Timeout 應為 5m，實際: %v", client.Timeout)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.ResponseHeaderTimeout != 60*time.Second || tr.TLSHandshakeTimeout != 10*time.Second {
		t.Errorf("串流 Transport 逾時設定不符預期: %+v", tr)
	}

	// 2. 驗證 backend/cmd/server/main.go 的 CORS ExposedHeaders 包含所有必要 AI 標頭
	mainGoPath := filepath.Join("..", "..", "cmd", "server", "main.go")
	mainBytes, err := os.ReadFile(mainGoPath)
	if err != nil {
		t.Fatalf("無法讀取 %s: %v", mainGoPath, err)
	}
	mainSrc := string(mainBytes)
	for _, wantHeader := range []string{
		`"X-AI-Upstream-Error"`,
		`"X-AI-Resolved-Model"`,
		`"X-AI-Fallback-From"`,
	} {
		if !strings.Contains(mainSrc, wantHeader) {
			t.Errorf("backend/cmd/server/main.go 的 CORS ExposedHeaders 缺少 %s", wantHeader)
		}
	}
}
