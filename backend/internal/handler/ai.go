package handler

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"nraft.do/backend/internal/auth"
	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/netutil"
	"nraft.do/backend/internal/publish"
	"nraft.do/backend/internal/storage"
)

const (
	openRouterDefaultBaseURL = "https://openrouter.ai/api/v1"
	openAIDefaultBaseURL     = "https://api.openai.com/v1"
	geminiOpenAIBaseURL      = "https://generativelanguage.googleapis.com/v1beta/openai"

	AIKeySourceBYOK       = "byok"
	AIKeySourceManagedEnv = "managed_env"
	AIKeySourceNone       = "none"
)

type AIHandler struct {
	DataDir                   string
	R2Publisher               *publish.R2Publisher
	R2Queue                   *storage.WriteBehindQueue
	AllowLocalhostForTest     bool             // 僅供單元測試對接本地 httptest.Server 使用
	NowFunc                   func() time.Time // 可選：供測試注入時間驗證 14 天過期清理
	geminiNativeOriginForTest string           // 僅供 AllowLocalhostForTest 測試原生 Gemini 端點
	openRouterFreeCache       openRouterFreeModelCache
}

type AIChatHistoryMessage struct {
	Role    string   `json:"role"`
	Content string   `json:"content"`
	Images  []string `json:"images,omitempty"`
}

type AIChatRequest struct {
	Prompt          string                 `json:"prompt"`
	Images          []string               `json:"images,omitempty"`
	Action          string                 `json:"action"`
	DocText         string                 `json:"docText,omitempty"`
	DocTitle        string                 `json:"docTitle,omitempty"`
	ContextScope    string                 `json:"contextScope,omitempty"` // "doc" | "workspace"
	Provider        string                 `json:"provider,omitempty"`     // "openrouter" | "openai" | "gemini" | "custom"
	APIKey          string                 `json:"apiKey,omitempty"`
	BaseURL         string                 `json:"baseUrl,omitempty"`
	Model           string                 `json:"model,omitempty"`
	Temperature     *float64               `json:"temperature,omitempty"`
	MaxTokens       *int                   `json:"maxTokens,omitempty"`
	TopP            *float64               `json:"topP,omitempty"`
	ReasoningEffort string                 `json:"reasoningEffort,omitempty"`
	SystemPrompt    string                 `json:"systemPrompt,omitempty"`
	History         []AIChatHistoryMessage `json:"history,omitempty"`
}

type AIModelsRequest struct {
	Provider string `json:"provider,omitempty"`
	APIKey   string `json:"apiKey,omitempty"`
	BaseURL  string `json:"baseUrl,omitempty"`
}

type AIModelPricing struct {
	PromptPerMillion     string `json:"promptPerMillion"`
	CompletionPerMillion string `json:"completionPerMillion"`
	IsFree               bool   `json:"isFree"`
}

type AIModelOption struct {
	ID                  string                 `json:"id"`
	Name                string                 `json:"name"`
	Description         string                 `json:"description,omitempty"`
	ContextLength       int                    `json:"contextLength,omitempty"`
	MaxCompletionTokens int                    `json:"maxCompletionTokens,omitempty"`
	Modality            string                 `json:"modality,omitempty"`
	InputModalities     []string               `json:"inputModalities,omitempty"`
	OutputModalities    []string               `json:"outputModalities,omitempty"`
	SupportedParameters []string               `json:"supportedParameters,omitempty"`
	DefaultParameters   map[string]interface{} `json:"defaultParameters,omitempty"`
	Pricing             *AIModelPricing        `json:"pricing,omitempty"`
}

type resolvedAIConfig struct {
	Provider        string
	APIKey          string
	KeySource       string
	BaseURL         string
	Model           string
	Temperature     *float64
	MaxTokens       *int
	TopP            *float64
	ReasoningEffort string
	SystemPrompt    string
}

func (h *AIHandler) resolveAIConfig(r *http.Request, wsID string, req AIChatRequest) resolvedAIConfig {
	reqBaseURL := strings.TrimSpace(req.BaseURL)
	cfg := resolvedAIConfig{
		Provider:        strings.ToLower(strings.TrimSpace(req.Provider)),
		APIKey:          strings.TrimSpace(req.APIKey),
		KeySource:       AIKeySourceNone,
		BaseURL:         reqBaseURL,
		Model:           strings.TrimSpace(req.Model),
		Temperature:     req.Temperature,
		MaxTokens:       req.MaxTokens,
		TopP:            req.TopP,
		ReasoningEffort: strings.ToLower(strings.TrimSpace(req.ReasoningEffort)),
		SystemPrompt:    strings.TrimSpace(req.SystemPrompt),
	}
	if cfg.APIKey != "" {
		cfg.KeySource = AIKeySourceBYOK
	}

	userID := ""
	if r != nil {
		userID = strings.TrimSpace(auth.GetUserID(r))
	}

	if wsID != "" && isSafeDocID(wsID) {
		var wsRole string
		if userID != "" {
			if ctxRole, ok := r.Context().Value(WorkspaceRoleKey).(string); ok && ctxRole != "" {
				wsRole = ctxRole
			} else {
				wsRole, _, _ = getWorkspaceUserRoleCached(h.DataDir, userID, wsID)
			}
		}

		rUnlock := rLockWorkspace(h.DataDir, wsID)
		cachedMeta, readErr := readMetaCached(h.DataDir, wsID)
		rUnlock()

		// 僅允許工作區授權成員（或無擁有者之本地測試空間）讀取工作區 AI 設定與金鑰，防跨租戶盜刷 AIKey
		canReadWorkspaceSettings := false
		var meta model.WorkspaceMeta
		if readErr == nil && cachedMeta != nil {
			meta = cachedMeta.meta
			if userID != "" {
				canReadWorkspaceSettings = wsRole == "owner" || wsRole == "editor" || wsRole == "viewer"
			} else if strings.TrimSpace(meta.OwnerEmail) == "" || isOrphanLocalEmail(meta.OwnerEmail) {
				canReadWorkspaceSettings = true
			}
		}

		if canReadWorkspaceSettings {
			s := meta.Settings
			savedProvider := strings.ToLower(strings.TrimSpace(s.AIProvider))
			if savedProvider == "" {
				lowerSavedURL := strings.ToLower(strings.TrimSpace(s.AIBaseURL))
				switch {
				case strings.Contains(lowerSavedURL, "openrouter.ai") || strings.HasPrefix(strings.TrimSpace(s.AIKey), "sk-or-"):
					savedProvider = "openrouter"
				case strings.HasPrefix(strings.TrimSpace(s.AIKey), "AIza") || strings.Contains(lowerSavedURL, "googleapis.com"):
					savedProvider = "gemini"
				case lowerSavedURL != "":
					savedProvider = "openai"
				}
			}

			sameProvider := cfg.Provider == "" || savedProvider == "" || cfg.Provider == savedProvider
			sameBaseURL := cfg.BaseURL == "" || strings.EqualFold(strings.TrimRight(cfg.BaseURL, "/"), strings.TrimRight(strings.TrimSpace(s.AIBaseURL), "/"))

			if cfg.Provider == "" {
				cfg.Provider = savedProvider
			}
			if cfg.APIKey == "" && sameProvider && sameBaseURL {
				if wsKey := strings.TrimSpace(s.AIKey); wsKey != "" {
					cfg.APIKey = wsKey
					cfg.KeySource = AIKeySourceBYOK
				}
			}
			if cfg.BaseURL == "" && (cfg.Provider == "" || cfg.Provider == savedProvider) {
				cfg.BaseURL = strings.TrimSpace(s.AIBaseURL)
			}
			if cfg.Model == "" && sameProvider {
				cfg.Model = strings.TrimSpace(s.AIModel)
			}
			if cfg.Temperature == nil && s.AITemperature != nil {
				cfg.Temperature = s.AITemperature
			}
			if cfg.MaxTokens == nil && s.AIMaxTokens != nil {
				cfg.MaxTokens = s.AIMaxTokens
			}
			if cfg.TopP == nil && s.AITopP != nil {
				cfg.TopP = s.AITopP
			}
			if cfg.ReasoningEffort == "" {
				cfg.ReasoningEffort = strings.ToLower(strings.TrimSpace(s.AIReasoningEffort))
			}
			if cfg.SystemPrompt == "" {
				cfg.SystemPrompt = strings.TrimSpace(s.AISystemPrompt)
			}
		}
	}

	// 嚴格禁止未登入匿名請求（包含公開 /api/v1/ai/*）取用伺服器環境變數 AI_API_KEY / OPENROUTER_API_KEY；
	// 且僅當請求與解析後之 BaseURL 為空、精確等於 AI_BASE_URL 或官方預設端點時，才允許回退填入伺服器環境變數金鑰，防止透過自訂 baseUrl 竊取金鑰。
	allowEnvKeyFallback := isTrustedEnvKeyBaseURL(reqBaseURL) && isTrustedEnvKeyBaseURL(cfg.BaseURL)
	if cfg.APIKey == "" && userID != "" && allowEnvKeyFallback {
		if envKey := strings.TrimSpace(os.Getenv("AI_API_KEY")); envKey != "" {
			cfg.APIKey = envKey
			cfg.KeySource = AIKeySourceManagedEnv
		} else if orKey := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); orKey != "" {
			cfg.APIKey = orKey
			cfg.KeySource = AIKeySourceManagedEnv
			if cfg.Provider == "" {
				cfg.Provider = "openrouter"
			}
		}
	}
	if cfg.APIKey == "" {
		cfg.KeySource = AIKeySourceNone
	}
	if cfg.BaseURL == "" && userID != "" {
		cfg.BaseURL = strings.TrimSpace(os.Getenv("AI_BASE_URL"))
	}
	if cfg.Model == "" && userID != "" {
		cfg.Model = strings.TrimSpace(os.Getenv("AI_MODEL"))
	}

	// 自動推斷供應商類型（顯式指定或 OpenRouter URL / sk-or- 前綴優先鎖定為 OpenRouter）
	lowerURL := strings.ToLower(cfg.BaseURL)
	if cfg.Provider == "" {
		switch {
		case strings.Contains(lowerURL, "openrouter.ai") || strings.HasPrefix(cfg.APIKey, "sk-or-"):
			cfg.Provider = "openrouter"
		case strings.HasPrefix(cfg.APIKey, "AIza") || strings.Contains(lowerURL, "googleapis.com"):
			cfg.Provider = "gemini"
		case lowerURL == "" && strings.HasPrefix(strings.ToLower(cfg.Model), "gemini"):
			cfg.Provider = "gemini"
		case lowerURL != "" && !strings.Contains(lowerURL, "api.openai.com"):
			cfg.Provider = "custom"
		default:
			cfg.Provider = "openai"
		}
	}

	cfg.BaseURL = normalizeAIBaseURL(cfg.Provider, cfg.BaseURL)

	if cfg.Model == "" {
		switch cfg.Provider {
		case "openrouter":
			cfg.Model = "openai/gpt-4o-mini"
		case "gemini":
			cfg.Model = "gemini-2.5-flash"
		default:
			cfg.Model = "gpt-4o-mini"
		}
	} else if isNonTextGenerationModel(cfg.Model, "", nil) {
		if cfg.Provider == "openrouter" && isOpenRouterFreeModel(cfg.Model) {
			cfg.Model = "openrouter/free"
		} else {
			cfg.Model = fallbackTextModelForProvider(cfg.Provider)
		}
	}

	return cfg
}

// fallbackTextModelForProvider 回傳各供應商安全可用的文字／多模態對話模型，用於非文字模型自動回退
func fallbackTextModelForProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "openrouter":
		return "google/gemini-2.5-flash"
	case "gemini":
		return "gemini-2.5-flash"
	default:
		return "gpt-4o-mini"
	}
}

// isNonTextGenerationModel 判定模型是否為純音訊／音樂／生圖／生影片／向量嵌入／審核等不支援標準文字對話與結構化 JSON 輸出的模型
func isNonTextGenerationModel(modelID string, modality string, outputModalities []string) bool {
	if len(outputModalities) > 0 {
		hasText := false
		for _, m := range outputModalities {
			if strings.EqualFold(strings.TrimSpace(m), "text") {
				hasText = true
				break
			}
		}
		if !hasText {
			return true
		}
	}

	if idx := strings.Index(modality, "->"); idx >= 0 {
		outPart := strings.ToLower(strings.TrimSpace(modality[idx+2:]))
		if outPart != "" && !strings.Contains(outPart, "text") {
			return true
		}
	}

	lowerID := strings.ToLower(strings.TrimSpace(modelID))
	if lowerID == "" {
		return false
	}

	nonTextSubstrings := []string{
		"stable-diffusion",
		"dall-e",
		"text-embedding",
		"text-moderation",
		"gpt-image",
		"gpt-audio",
		"audio-preview",
	}
	for _, sub := range nonTextSubstrings {
		if strings.Contains(lowerID, sub) {
			return true
		}
	}

	tokens := strings.FieldsFunc(lowerID, func(r rune) bool {
		return r == '/' || r == '-' || r == '_' || r == '.' || r == ':'
	})
	for _, tok := range tokens {
		switch tok {
		case "lyria", "imagen", "veo", "whisper", "tts", "dalle", "midjourney", "flux",
			"sora", "kling", "suno", "udio", "music", "musicgen", "audiogen",
			"embedding", "embeddings", "embed", "rerank", "reranker", "moderation",
			"transcribe", "transcription", "speech", "sdxl", "realtime":
			return true
		}
	}

	return false
}

// isOpenRouterFreeModel 判定是否為 OpenRouter 免費路由器或 `:free` 免費模型
func isOpenRouterFreeModel(modelID string) bool {
	lower := strings.ToLower(strings.TrimSpace(modelID))
	return lower == "openrouter/free" || strings.HasSuffix(lower, ":free")
}

// isUnsupportedOpenRouterChatModel 強化過濾 OpenRouter 中無法執行一般文字對話的模型：
// 涵蓋既有非文字生成模型、`~` 實驗別名、工具專用／安全審核模型，以及僅支援工具呼叫參數卻缺乏任何文字生成參數之模型。
func isUnsupportedOpenRouterChatModel(id, name string, outputModalities []string, modality string, supportedParameters []string) bool {
	if isNonTextGenerationModel(id, modality, outputModalities) {
		return true
	}

	trimmedID := strings.TrimSpace(id)
	if strings.HasPrefix(trimmedID, "~") {
		return true
	}

	splitTokens := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(strings.TrimSpace(s)), func(r rune) bool {
			return r == '/' || r == '-' || r == '_' || r == '.' || r == ':' || r == ' ' || r == '(' || r == ')' || r == '[' || r == ']'
		})
	}
	for _, rawText := range []string{trimmedID, name} {
		for _, tok := range splitTokens(rawText) {
			switch tok {
			case "toolcall", "guard", "safeguard", "shieldgemma":
				return true
			}
		}
	}

	if len(supportedParameters) > 0 {
		hasTextGenParam := false
		hasToolParam := false
		hasOtherParam := false
		for _, p := range supportedParameters {
			param := strings.ToLower(strings.TrimSpace(p))
			if param == "" {
				continue
			}
			switch param {
			case "max_tokens", "max_completion_tokens", "temperature", "top_p", "stop", "frequency_penalty", "presence_penalty":
				hasTextGenParam = true
			case "tools", "tool_choice", "parallel_tool_calls":
				hasToolParam = true
			default:
				hasOtherParam = true
			}
		}
		if !hasTextGenParam && hasToolParam && !hasOtherParam {
			return true
		}
	}

	return false
}

const (
	openRouterFreeCacheTTL        = 5 * time.Minute
	openRouterFreeCacheMaxEntries = 32
	openRouterFreeMaxCandidates   = 4
	openRouterFreeMaxCachePicks   = 2
	openRouterFreeRefreshTimeout  = 5 * time.Second
)

type cachedOpenRouterFreeModel struct {
	ID            string
	SupportsImage bool
}

type openRouterFreeModelCacheEntry struct {
	models    []cachedOpenRouterFreeModel
	fetchedAt time.Time
}

type openRouterFreeModelCache struct {
	mu      sync.RWMutex
	entries map[string]openRouterFreeModelCacheEntry
}

func (h *AIHandler) nowTime() time.Time {
	if h != nil && h.NowFunc != nil {
		return h.NowFunc()
	}
	return time.Now()
}

func (h *AIHandler) storeOpenRouterFreeModelsCache(baseURL string, models []cachedOpenRouterFreeModel) {
	if h == nil {
		return
	}
	key := normalizeBaseURLForCompare(baseURL)
	if key == "" {
		return
	}
	now := h.nowTime()
	cp := make([]cachedOpenRouterFreeModel, len(models))
	copy(cp, models)

	h.openRouterFreeCache.mu.Lock()
	defer h.openRouterFreeCache.mu.Unlock()
	if h.openRouterFreeCache.entries == nil {
		h.openRouterFreeCache.entries = make(map[string]openRouterFreeModelCacheEntry)
	}
	if len(h.openRouterFreeCache.entries) >= openRouterFreeCacheMaxEntries {
		for k, entry := range h.openRouterFreeCache.entries {
			if now.Sub(entry.fetchedAt) >= openRouterFreeCacheTTL {
				delete(h.openRouterFreeCache.entries, k)
			}
		}
		if len(h.openRouterFreeCache.entries) >= openRouterFreeCacheMaxEntries {
			h.openRouterFreeCache.entries = make(map[string]openRouterFreeModelCacheEntry)
		}
	}
	h.openRouterFreeCache.entries[key] = openRouterFreeModelCacheEntry{
		models:    cp,
		fetchedAt: now,
	}
}

func (h *AIHandler) getOpenRouterFreeModelsCache(baseURL string) ([]cachedOpenRouterFreeModel, bool) {
	if h == nil {
		return nil, false
	}
	key := normalizeBaseURLForCompare(baseURL)
	if key == "" {
		return nil, false
	}
	now := h.nowTime()

	h.openRouterFreeCache.mu.RLock()
	defer h.openRouterFreeCache.mu.RUnlock()
	entry, ok := h.openRouterFreeCache.entries[key]
	if !ok || now.Sub(entry.fetchedAt) >= openRouterFreeCacheTTL {
		return nil, false
	}
	cp := make([]cachedOpenRouterFreeModel, len(entry.models))
	copy(cp, entry.models)
	return cp, true
}

func modelSupportsImageInput(modality string, inputModalities []string) bool {
	for _, m := range inputModalities {
		if strings.EqualFold(strings.TrimSpace(m), "image") {
			return true
		}
	}
	if idx := strings.Index(modality, "->"); idx >= 0 {
		inPart := strings.ToLower(strings.TrimSpace(modality[:idx]))
		if strings.Contains(inPart, "image") {
			return true
		}
	}
	return false
}

// getOrRefreshOpenRouterFreeModels 優先讀取 5 分鐘 TTL 快取；若過期才發送一次 5 秒短逾時 GET /models 更新。
// 若端點未實作 /models 或短逾時失敗，則優雅降級回傳 nil，不阻塞主備援管線。
func (h *AIHandler) getOrRefreshOpenRouterFreeModels(ctx context.Context, r *http.Request, cfg resolvedAIConfig) []cachedOpenRouterFreeModel {
	if cached, ok := h.getOpenRouterFreeModelsCache(cfg.BaseURL); ok {
		return cached
	}

	if _, err := h.validateExternalAIBaseURL(cfg.BaseURL); err != nil {
		return nil
	}

	refreshCtx, cancel := context.WithTimeout(ctx, openRouterFreeRefreshTimeout)
	defer cancel()

	modelsURL := strings.TrimRight(cfg.BaseURL, "/") + "/models"
	apiReq, err := http.NewRequestWithContext(refreshCtx, http.MethodGet, modelsURL, nil)
	if err != nil {
		return nil
	}
	if cfg.APIKey != "" {
		apiReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	}
	apiReq.Header.Set("Accept", "application/json")
	setOpenRouterHeaders(apiReq, r)

	client := h.newSafeHTTPClient(openRouterFreeRefreshTimeout)
	defer client.CloseIdleConnections()

	resp, err := client.Do(apiReq)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 12*1024*1024))
	if err != nil {
		return nil
	}

	var parsed struct {
		Data []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Architecture *struct {
				Modality         string   `json:"modality"`
				InputModalities  []string `json:"input_modalities"`
				OutputModalities []string `json:"output_modalities"`
			} `json:"architecture"`
			SupportedParameters []string `json:"supported_parameters"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil
	}

	freeModels := make([]cachedOpenRouterFreeModel, 0, 16)
	seen := make(map[string]bool)
	for _, item := range parsed.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" || !isOpenRouterFreeModel(id) || strings.EqualFold(id, "openrouter/free") {
			continue
		}
		lowerID := strings.ToLower(id)
		if seen[lowerID] {
			continue
		}
		var modality string
		var inMods, outMods []string
		if item.Architecture != nil {
			modality = item.Architecture.Modality
			inMods = item.Architecture.InputModalities
			outMods = item.Architecture.OutputModalities
		}
		if isUnsupportedOpenRouterChatModel(id, item.Name, outMods, modality, item.SupportedParameters) {
			continue
		}
		seen[lowerID] = true
		freeModels = append(freeModels, cachedOpenRouterFreeModel{
			ID:            id,
			SupportsImage: modelSupportsImageInput(modality, inMods),
		})
	}

	h.storeOpenRouterFreeModelsCache(cfg.BaseURL, freeModels)
	return freeModels
}

func selectCachedOpenRouterFreeCandidates(cached []cachedOpenRouterFreeModel, exclude map[string]bool, needsImage bool, maxCount int) []string {
	if maxCount <= 0 || len(cached) == 0 {
		return nil
	}
	picked := make([]string, 0, maxCount)
	seen := make(map[string]bool, len(exclude)+maxCount)
	for k, v := range exclude {
		if v {
			seen[strings.ToLower(strings.TrimSpace(k))] = true
		}
	}
	tryAdd := func(id string) bool {
		lower := strings.ToLower(strings.TrimSpace(id))
		if lower == "" || lower == "openrouter/free" || seen[lower] {
			return false
		}
		seen[lower] = true
		picked = append(picked, id)
		return len(picked) >= maxCount
	}

	if needsImage {
		// 優先精選已知支援圖片之免費視覺模型
		preferredVision := []string{
			"google/gemma-4-31b-it:free",
			"nvidia/nemotron-3.5-super-vl:free",
		}
		for _, pref := range preferredVision {
			for _, m := range cached {
				if m.SupportsImage && strings.EqualFold(m.ID, pref) {
					if tryAdd(m.ID) {
						return picked
					}
				}
			}
		}
		for _, m := range cached {
			if m.SupportsImage {
				if tryAdd(m.ID) {
					return picked
				}
			}
		}
	}

	for _, m := range cached {
		if tryAdd(m.ID) {
			return picked
		}
	}
	return picked
}

// HasWorkspaceBYOK 安全檢查指定工作區是否已設定 BYOK 金鑰（嚴格限工作區成員，絕不含伺服器環境變數回退）
func (h *AIHandler) HasWorkspaceBYOK(r *http.Request, wsID string) bool {
	if h == nil || wsID == "" || !isSafeDocID(wsID) {
		return false
	}

	userID := ""
	if r != nil {
		userID = strings.TrimSpace(auth.GetUserID(r))
	}

	var wsRole string
	if userID != "" {
		if r != nil {
			if ctxRole, ok := r.Context().Value(WorkspaceRoleKey).(string); ok && ctxRole != "" {
				wsRole = ctxRole
			}
		}
		if wsRole == "" {
			wsRole, _, _ = getWorkspaceUserRoleCached(h.DataDir, userID, wsID)
		}
	}

	rUnlock := rLockWorkspace(h.DataDir, wsID)
	cachedMeta, readErr := readMetaCached(h.DataDir, wsID)
	rUnlock()
	if readErr != nil || cachedMeta == nil {
		return false
	}
	meta := cachedMeta.meta

	if userID != "" {
		if wsRole != "owner" && wsRole != "editor" && wsRole != "viewer" {
			return false
		}
	} else if strings.TrimSpace(meta.OwnerEmail) != "" && !isOrphanLocalEmail(meta.OwnerEmail) {
		return false
	}

	return strings.TrimSpace(meta.Settings.AIKey) != ""
}

func normalizeAIBaseURL(provider, raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	trimmed = strings.TrimSuffix(trimmed, "/chat/completions")
	trimmed = strings.TrimSuffix(trimmed, "/models")
	trimmed = strings.TrimRight(trimmed, "/")

	switch provider {
	case "openrouter":
		if trimmed == "" || strings.EqualFold(trimmed, "https://openrouter.ai") || strings.EqualFold(trimmed, "https://openrouter.ai/api") {
			return openRouterDefaultBaseURL
		}
		return trimmed
	case "gemini":
		if trimmed == "" || strings.Contains(strings.ToLower(trimmed), "api.openai.com") {
			return geminiOpenAIBaseURL
		}
		if strings.Contains(strings.ToLower(trimmed), "generativelanguage.googleapis.com") && !strings.Contains(strings.ToLower(trimmed), "/openai") {
			return geminiOpenAIBaseURL
		}
		return trimmed
	default:
		if trimmed == "" {
			return openAIDefaultBaseURL
		}
		return trimmed
	}
}

func normalizeBaseURLForCompare(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	trimmed = strings.TrimSuffix(trimmed, "/chat/completions")
	trimmed = strings.TrimSuffix(trimmed, "/models")
	trimmed = strings.TrimRight(trimmed, "/")
	return strings.ToLower(trimmed)
}

// isTrustedEnvKeyBaseURL 判斷 BaseURL 是否允許回退取用伺服器環境變數 AI_API_KEY / OPENROUTER_API_KEY
func isTrustedEnvKeyBaseURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return true
	}
	norm := normalizeBaseURLForCompare(trimmed)
	if envBase := strings.TrimSpace(os.Getenv("AI_BASE_URL")); envBase != "" {
		if norm == normalizeBaseURLForCompare(envBase) {
			return true
		}
	}
	switch norm {
	case openAIDefaultBaseURL,
		openRouterDefaultBaseURL,
		"https://openrouter.ai/api",
		"https://openrouter.ai",
		"https://generativelanguage.googleapis.com",
		"https://generativelanguage.googleapis.com/v1beta",
		geminiOpenAIBaseURL:
		return true
	default:
		return false
	}
}

// isTrustedOfficialAIBaseURL 判斷 URL 是否嚴格屬於官方受信任 AI 網域白名單（防匿名公開代理濫用）
func isTrustedOfficialAIBaseURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed == nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.User != nil {
		return false
	}
	port := parsed.Port()
	if port != "" && port != "443" {
		return false
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "api.openai.com", "openrouter.ai", "generativelanguage.googleapis.com":
		return true
	default:
		return false
	}
}

func isLoopbackURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed == nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return isLoopbackIP(ip)
	}
	return false
}

func isLoopbackIP(ip net.IP) bool {
	return netutil.IsLoopbackIP(ip)
}

// isNonPublicIP 委託共用 netutil.IsNonPublicIP 嚴格封鎖所有非公網 IP（含 IPv4-mapped IPv6、CGNAT 100.64.0.0/10、保留與文件網段）
func isNonPublicIP(ip net.IP) bool {
	return netutil.IsNonPublicIP(ip)
}

func isForbiddenIP(ip net.IP) bool {
	return netutil.IsNonPublicIP(ip)
}

func (h *AIHandler) aiValidateOptions() netutil.ValidateOptions {
	allowLocal := h.AllowLocalhostForTest || os.Getenv("ALLOW_LOCAL_AI_URL") == "true"
	return netutil.ValidateOptions{
		AllowHTTP:         allowLocal,
		RequireHTTPS:      !allowLocal,
		AllowLocalhost:    allowLocal,
		BlockPrivateHosts: true,
	}
}

type aiTransportCacheKey struct {
	headerTimeout time.Duration
	allowLocal    bool
}

var sharedAITransports sync.Map // aiTransportCacheKey -> *http.Transport

func getSharedAISafeTransport(headerTimeout time.Duration, allowLocal bool) *http.Transport {
	if !allowLocal && headerTimeout <= 0 {
		return netutil.SafeTransport()
	}
	key := aiTransportCacheKey{
		headerTimeout: headerTimeout,
		allowLocal:    allowLocal,
	}
	if v, ok := sharedAITransports.Load(key); ok {
		return v.(*http.Transport)
	}
	tr := netutil.NewSafeTransport(netutil.DefaultDialTimeout, headerTimeout, allowLocal)
	actual, _ := sharedAITransports.LoadOrStore(key, tr)
	return actual.(*http.Transport)
}

// validateExternalAIBaseURL 委託 netutil.ValidateExternalURL 驗證外部 AI API URL，阻斷 SSRF 且絕不洩漏解析後的內網 IP
func (h *AIHandler) validateExternalAIBaseURL(rawURL string) (*url.URL, error) {
	opts := h.aiValidateOptions()
	parsed, err := netutil.ValidateExternalURL(rawURL, opts)
	if err != nil {
		if errors.Is(err, netutil.ErrInvalidURL) {
			return nil, fmt.Errorf("無效的 API Base URL")
		}
		return nil, fmt.Errorf("API Base URL 不受允許：%w", netutil.ErrBlockedAddress)
	}
	return parsed, nil
}

func (h *AIHandler) newSafeHTTPClient(timeout time.Duration) *http.Client {
	return h.newSafeHTTPClientWithTimeouts(timeout, timeout)
}

// newSafeStreamingHTTPClient 建立專供 SSE 串流使用的安全 HTTP Client：
// 僅針對回應標頭套用 headerTimeout（預設 60 秒），整段連線總逾時放寬至 5 分鐘，
// 避免免費推理模型長時間思考與分段輸出遭 60 秒整段逾時腰斬，同時複用安全 Keep-Alive 連線池與完整 SSRF 防護。
func (h *AIHandler) newSafeStreamingHTTPClient(headerTimeout time.Duration) *http.Client {
	if headerTimeout <= 0 {
		headerTimeout = 60 * time.Second
	}
	totalTimeout := 5 * time.Minute
	if headerTimeout > totalTimeout {
		totalTimeout = headerTimeout
	}
	return h.newSafeHTTPClientWithTimeouts(headerTimeout, totalTimeout)
}

func (h *AIHandler) newSafeHTTPClientWithTimeouts(headerTimeout, totalTimeout time.Duration) *http.Client {
	opts := h.aiValidateOptions()
	tr := getSharedAISafeTransport(headerTimeout, opts.AllowLocalhost)
	return &http.Client{
		Timeout:       totalTimeout,
		Transport:     tr,
		CheckRedirect: netutil.DefaultCheckRedirect(opts, 3),
	}
}

func setOpenRouterHeaders(req *http.Request, r *http.Request) {
	referer := "https://nraft.do"
	if r != nil {
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			referer = origin
		}
	}
	req.Header.Set("HTTP-Referer", referer)
	req.Header.Set("X-Title", "Nimbus")
}

const (
	openRouterPrivacyHint    = "（請前往 OpenRouter 隱私設定 https://openrouter.ai/settings/privacy 開啟「Free model publication」後重試）"
	maxUpstreamErrorMsgRunes = 360
)

func isOpenRouterDataPolicyError(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "data policy") ||
		strings.Contains(lower, "free model publication") ||
		strings.Contains(lower, "zero data retention")
}

func truncateRunesWithEllipsis(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func finalizeUpstreamErrorMessage(msg string) string {
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" {
		return ""
	}
	if isOpenRouterDataPolicyError(trimmed) && !strings.Contains(trimmed, "openrouter.ai/settings/privacy") {
		hintRunes := len([]rune(openRouterPrivacyHint))
		maxBase := maxUpstreamErrorMsgRunes - hintRunes
		if maxBase < 40 {
			maxBase = 40
		}
		return truncateRunesWithEllipsis(trimmed, maxBase) + openRouterPrivacyHint
	}
	return truncateRunesWithEllipsis(trimmed, maxUpstreamErrorMsgRunes)
}

func extractNestedErrorDetailFromMap(m map[string]interface{}) string {
	if m == nil {
		return ""
	}
	if errVal, ok := m["error"]; ok && errVal != nil {
		switch ev := errVal.(type) {
		case string:
			if s := strings.TrimSpace(ev); s != "" {
				return s
			}
		case map[string]interface{}:
			for _, k := range []string{"message", "detail", "msg"} {
				if s, ok := ev[k].(string); ok && strings.TrimSpace(s) != "" {
					return strings.TrimSpace(s)
				}
			}
		}
	}
	for _, k := range []string{"message", "detail", "msg"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func extractNestedRawError(rawVal interface{}) string {
	switch rv := rawVal.(type) {
	case string:
		trimmed := strings.TrimSpace(rv)
		if trimmed == "" {
			return ""
		}
		if strings.HasPrefix(trimmed, "{") {
			var nested map[string]interface{}
			if json.Unmarshal([]byte(trimmed), &nested) == nil {
				if detail := extractNestedErrorDetailFromMap(nested); detail != "" {
					return detail
				}
			}
		}
		return trimmed
	case map[string]interface{}:
		return extractNestedErrorDetailFromMap(rv)
	default:
		return ""
	}
}

func extractUpstreamErrorMessage(statusCode int, body []byte) string {
	var errPayload struct {
		Error interface{} `json:"error"`
		Msg   string      `json:"message"`
	}
	if json.Unmarshal(body, &errPayload) == nil {
		switch v := errPayload.Error.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				return finalizeUpstreamErrorMessage(v)
			}
		case map[string]interface{}:
			baseMsg := ""
			if msg, ok := v["message"].(string); ok && strings.TrimSpace(msg) != "" {
				baseMsg = strings.TrimSpace(msg)
			}
			providerName := ""
			rawDetail := ""
			if meta, ok := v["metadata"].(map[string]interface{}); ok && meta != nil {
				if pn, ok := meta["provider_name"].(string); ok {
					providerName = strings.TrimSpace(pn)
				}
				if rawVal, exists := meta["raw"]; exists && rawVal != nil {
					rawDetail = extractNestedRawError(rawVal)
				}
			}
			if baseMsg != "" {
				combined := baseMsg
				lowerBase := strings.ToLower(baseMsg)
				if rawDetail != "" && !strings.EqualFold(rawDetail, baseMsg) && !strings.Contains(lowerBase, strings.ToLower(rawDetail)) {
					if providerName != "" {
						combined = fmt.Sprintf("%s — [%s] %s", baseMsg, providerName, rawDetail)
					} else {
						combined = fmt.Sprintf("%s — %s", baseMsg, rawDetail)
					}
				} else if providerName != "" && !strings.Contains(lowerBase, strings.ToLower(providerName)) {
					combined = fmt.Sprintf("%s [%s]", baseMsg, providerName)
				}
				return finalizeUpstreamErrorMessage(combined)
			}
			if rawDetail != "" {
				if providerName != "" {
					return finalizeUpstreamErrorMessage(fmt.Sprintf("[%s] %s", providerName, rawDetail))
				}
				return finalizeUpstreamErrorMessage(rawDetail)
			}
		}
		if strings.TrimSpace(errPayload.Msg) != "" {
			return finalizeUpstreamErrorMessage(errPayload.Msg)
		}
	}
	raw := strings.TrimSpace(string(body))
	if raw != "" {
		return finalizeUpstreamErrorMessage(raw)
	}
	return http.StatusText(statusCode)
}

func extractEmbeddedErrorStatus(body []byte) int {
	var parsed struct {
		Error interface{} `json:"error"`
		Code  interface{} `json:"code"`
	}
	parseCode := func(v interface{}) int {
		switch c := v.(type) {
		case float64:
			ci := int(c)
			if ci >= 400 && ci <= 599 {
				return ci
			}
		case int:
			if c >= 400 && c <= 599 {
				return c
			}
		case string:
			if ci, err := strconv.Atoi(strings.TrimSpace(c)); err == nil && ci >= 400 && ci <= 599 {
				return ci
			}
		}
		return 0
	}
	if json.Unmarshal(body, &parsed) == nil {
		if m, ok := parsed.Error.(map[string]interface{}); ok {
			if code := parseCode(m["code"]); code != 0 {
				return code
			}
			if code := parseCode(m["status"]); code != 0 {
				return code
			}
		}
		if code := parseCode(parsed.Code); code != 0 {
			return code
		}
	}
	lower := strings.ToLower(string(body))
	switch {
	case strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests"):
		return http.StatusTooManyRequests
	case isOpenRouterDataPolicyError(lower):
		return http.StatusNotFound
	case strings.Contains(lower, "invalid api key") || strings.Contains(lower, "unauthorized"):
		return http.StatusUnauthorized
	case strings.Contains(lower, "insufficient credits") || strings.Contains(lower, "payment required"):
		return http.StatusPaymentRequired
	default:
		return http.StatusBadGateway
	}
}

func isFatalOpenRouterError(statusCode int, errMsg string) bool {
	switch statusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired:
		return true
	case http.StatusNotFound:
		return isOpenRouterDataPolicyError(errMsg)
	default:
		return false
	}
}

func isOpenRouterSystemRoleUnsupported(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	return strings.Contains(lower, "developer instruction") ||
		strings.Contains(lower, "system instruction") ||
		strings.Contains(lower, "system role") ||
		strings.Contains(lower, "does not support system")
}

func isOpenRouterParamUnsupported(errMsg string) bool {
	lower := strings.ToLower(errMsg)
	hints := []string{
		"unsupported parameter",
		"unrecognized",
		"reasoning_effort",
		"reasoning",
		"top_p",
		"temperature",
		"max_tokens",
	}
	for _, h := range hints {
		if strings.Contains(lower, h) {
			return true
		}
	}
	return false
}

func isOpenRouterToolOnlyError(lowerErr string) bool {
	return strings.Contains(lowerErr, "toolcall") ||
		strings.Contains(lowerErr, "tool_choice") ||
		(strings.Contains(lowerErr, "tools") && (strings.Contains(lowerErr, "require") || strings.Contains(lowerErr, "must") || strings.Contains(lowerErr, "missing") || strings.Contains(lowerErr, "empty")))
}

func writeAIErrorJSON(w http.ResponseWriter, status int, msg string, upstream bool) {
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	w.Header().Set("Content-Type", "application/json")
	if upstream {
		w.Header().Set("X-AI-Upstream-Error", "1")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error":          msg,
		"upstreamStatus": status,
	})
}

func formatPricePerMillion(perTokenStr string) (string, bool) {
	trimmed := strings.TrimSpace(perTokenStr)
	if trimmed == "" {
		return "", false
	}
	val, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || val < 0 {
		return "", false
	}
	if val == 0 {
		return "$0", true
	}
	perMillion := val * 1_000_000
	if perMillion >= 10 {
		return fmt.Sprintf("$%.2f", perMillion), false
	}
	if perMillion >= 0.01 {
		return fmt.Sprintf("$%.3g", perMillion), false
	}
	return fmt.Sprintf("$%.4f", perMillion), false
}

// FetchModels 即時獲取指定供應商（特別是 OpenRouter）當前可用模型與支援參數欄位
func (h *AIHandler) FetchModels(w http.ResponseWriter, r *http.Request) {
	wsID := chi.URLParam(r, "ws")

	var req AIModelsRequest
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil && err != io.EOF {
			writeAIErrorJSON(w, http.StatusBadRequest, "無效的模型查詢請求格式", false)
			return
		}
	}

	reqBaseURL := strings.TrimSpace(req.BaseURL)
	userID := strings.TrimSpace(auth.GetUserID(r))
	if userID == "" && reqBaseURL != "" {
		if _, err := h.validateExternalAIBaseURL(reqBaseURL); err != nil {
			writeAIErrorJSON(w, http.StatusBadRequest, err.Error(), false)
			return
		}
		if !isTrustedOfficialAIBaseURL(reqBaseURL) && !(h.AllowLocalhostForTest && isLoopbackURL(reqBaseURL)) {
			writeAIErrorJSON(w, http.StatusUnauthorized, "匿名公開 AI 端點禁止自訂外部 Base URL，請先登入後使用", false)
			return
		}
	}

	resolved := h.resolveAIConfig(r, wsID, AIChatRequest{
		Provider: req.Provider,
		APIKey:   req.APIKey,
		BaseURL:  req.BaseURL,
	})

	if _, err := h.validateExternalAIBaseURL(resolved.BaseURL); err != nil {
		writeAIErrorJSON(w, http.StatusBadRequest, err.Error(), false)
		return
	}

	modelsURL := strings.TrimRight(resolved.BaseURL, "/") + "/models"
	client := h.newSafeHTTPClient(15 * time.Second)
	defer client.CloseIdleConnections()

	apiReq, err := http.NewRequestWithContext(r.Context(), "GET", modelsURL, nil)
	if err != nil {
		writeAIErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("建立模型查詢請求失敗: %v", err), false)
		return
	}
	if resolved.APIKey != "" {
		apiReq.Header.Set("Authorization", "Bearer "+resolved.APIKey)
	}
	apiReq.Header.Set("Accept", "application/json")
	if resolved.Provider == "openrouter" {
		setOpenRouterHeaders(apiReq, r)
	}

	resp, err := client.Do(apiReq)
	if err != nil {
		writeAIErrorJSON(w, http.StatusBadGateway, fmt.Sprintf("無法連線至 %s 取得可用模型: %v", resolved.BaseURL, err), true)
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 12*1024*1024))
	if err != nil {
		writeAIErrorJSON(w, http.StatusBadGateway, "讀取模型列表回應失敗", true)
		return
	}

	if resp.StatusCode != http.StatusOK {
		upstreamMsg := extractUpstreamErrorMessage(resp.StatusCode, body)
		writeAIErrorJSON(w, resp.StatusCode, fmt.Sprintf("獲取模型失敗 (HTTP %d): %s", resp.StatusCode, upstreamMsg), true)
		return
	}

	var parsed struct {
		Data []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Description   string `json:"description"`
			ContextLength int    `json:"context_length"`
			Architecture  *struct {
				Modality         string   `json:"modality"`
				InputModalities  []string `json:"input_modalities"`
				OutputModalities []string `json:"output_modalities"`
			} `json:"architecture"`
			Pricing *struct {
				Prompt     string `json:"prompt"`
				Completion string `json:"completion"`
			} `json:"pricing"`
			TopProvider *struct {
				ContextLength       int `json:"context_length"`
				MaxCompletionTokens int `json:"max_completion_tokens"`
			} `json:"top_provider"`
			SupportedParameters []string               `json:"supported_parameters"`
			DefaultParameters   map[string]interface{} `json:"default_parameters"`
		} `json:"data"`
	}

	if err := json.Unmarshal(body, &parsed); err != nil {
		writeAIErrorJSON(w, http.StatusBadGateway, "無法解析供應商回傳的模型格式", true)
		return
	}

	models := make([]AIModelOption, 0, len(parsed.Data))
	freeCacheModels := make([]cachedOpenRouterFreeModel, 0, 16)
	seenFreeCache := make(map[string]bool)
	for _, item := range parsed.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		var itemModality string
		var itemInModalities []string
		var itemOutModalities []string
		if item.Architecture != nil {
			itemModality = item.Architecture.Modality
			itemInModalities = item.Architecture.InputModalities
			itemOutModalities = item.Architecture.OutputModalities
		}
		// 過濾純音樂（如 google/lyria-4）、生圖、生影片、向量嵌入、實驗別名、審核及僅工具呼叫模型，避免聊天與結構化 AI 誤選報錯
		if resolved.Provider == "openrouter" {
			if isUnsupportedOpenRouterChatModel(id, item.Name, itemOutModalities, itemModality, item.SupportedParameters) {
				continue
			}
		} else if isNonTextGenerationModel(id, itemModality, itemOutModalities) {
			continue
		}
		displayName := strings.TrimSpace(item.Name)
		if displayName == "" {
			displayName = id
		}
		ctxLen := item.ContextLength
		if ctxLen == 0 && item.TopProvider != nil {
			ctxLen = item.TopProvider.ContextLength
		}
		maxOut := 0
		if item.TopProvider != nil {
			maxOut = item.TopProvider.MaxCompletionTokens
		}

		opt := AIModelOption{
			ID:                  id,
			Name:                displayName,
			Description:         strings.TrimSpace(item.Description),
			ContextLength:       ctxLen,
			MaxCompletionTokens: maxOut,
			SupportedParameters: item.SupportedParameters,
			DefaultParameters:   item.DefaultParameters,
		}
		if item.Architecture != nil {
			opt.Modality = item.Architecture.Modality
			opt.InputModalities = item.Architecture.InputModalities
			opt.OutputModalities = item.Architecture.OutputModalities
		}
		isFreeID := isOpenRouterFreeModel(id)
		if item.Pricing != nil {
			pStr, pFree := formatPricePerMillion(item.Pricing.Prompt)
			cStr, cFree := formatPricePerMillion(item.Pricing.Completion)
			if pStr != "" || cStr != "" {
				opt.Pricing = &AIModelPricing{
					PromptPerMillion:     pStr,
					CompletionPerMillion: cStr,
					IsFree:               (pFree && cFree) || isFreeID,
				}
			}
		} else if isFreeID {
			opt.Pricing = &AIModelPricing{
				PromptPerMillion:     "$0",
				CompletionPerMillion: "$0",
				IsFree:               true,
			}
		}

		models = append(models, opt)

		if resolved.Provider == "openrouter" && isFreeID && !strings.EqualFold(id, "openrouter/free") {
			lowerID := strings.ToLower(id)
			if !seenFreeCache[lowerID] {
				seenFreeCache[lowerID] = true
				freeCacheModels = append(freeCacheModels, cachedOpenRouterFreeModel{
					ID:            id,
					SupportsImage: modelSupportsImageInput(itemModality, itemInModalities),
				})
			}
		}
	}

	if resolved.Provider == "openrouter" {
		h.storeOpenRouterFreeModelsCache(resolved.BaseURL, freeCacheModels)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"code": 0,
		"data": map[string]interface{}{
			"provider": resolved.Provider,
			"baseUrl":  resolved.BaseURL,
			"count":    len(models),
			"models":   models,
		},
	})
}

const (
	aiMaxSubDocDepth                = 4
	aiMaxSubDocsPerDoc              = 30
	aiMaxContextRunes               = 120000
	aiOpenRouterFreeMaxContextRunes = 48000
	aiDocTextTruncatedNotice        = "\n\n...[文件上下文過長，已自動節錄前段重點以符合模型上下文限制]"
)

func truncateAIDocTextForModel(docText, provider, modelID string) string {
	if docText == "" {
		return ""
	}
	limit := aiMaxContextRunes
	if strings.EqualFold(strings.TrimSpace(provider), "openrouter") && isOpenRouterFreeModel(modelID) {
		limit = aiOpenRouterFreeMaxContextRunes
	}
	runes := []rune(docText)
	if len(runes) <= limit {
		return docText
	}
	return string(runes[:limit]) + aiDocTextTruncatedNotice
}

func extractAITableLines(meta map[string]interface{}) []string {
	if meta == nil {
		return nil
	}
	var lines []string
	var headers []interface{}
	if h, ok := meta["tableHeaders"].([]interface{}); ok && len(h) > 0 {
		headers = h
	} else if td, ok := meta["tableData"].([]interface{}); ok && len(td) > 0 {
		if row0, ok := td[0].([]interface{}); ok {
			headers = row0
		}
	}
	if len(headers) > 0 {
		cols := make([]string, 0, len(headers))
		hasVal := false
		for _, hVal := range headers {
			s := strings.TrimSpace(fmt.Sprint(hVal))
			if s != "" && s != "<nil>" {
				hasVal = true
			}
			cols = append(cols, s)
		}
		if hasVal {
			lines = append(lines, strings.Join(cols, " | "))
		}
	}

	var rows []interface{}
	if r, ok := meta["tableRows"].([]interface{}); ok && len(r) > 0 {
		rows = r
	} else if td, ok := meta["tableData"].([]interface{}); ok && len(td) > 1 {
		rows = td[1:]
	} else if r, ok := meta["rows"].([]interface{}); ok && len(r) > 0 {
		rows = r
	}
	for _, rVal := range rows {
		if rowSlice, ok := rVal.([]interface{}); ok {
			cells := make([]string, 0, len(rowSlice))
			hasVal := false
			for _, cVal := range rowSlice {
				s := strings.TrimSpace(fmt.Sprint(cVal))
				if s != "" && s != "<nil>" {
					hasVal = true
				}
				cells = append(cells, s)
			}
			if hasVal {
				lines = append(lines, strings.Join(cells, " | "))
			}
		}
	}
	return lines
}

func (h *AIHandler) extractDocTextWithActiveSubDocs(
	wsID string,
	doc model.Document,
	rawDocMeta map[string]model.DocSummary,
	visibleDocMeta map[string]model.DocSummary,
	isWorkspaceMember bool,
	depth int,
	visited map[string]bool,
	subDocBudget *int,
) string {
	var bodyLines []string
	for _, b := range doc.Blocks {
		if b.Type == "table" {
			bodyLines = append(bodyLines, extractAITableLines(b.Meta)...)
			continue
		}
		if b.Type == "kanban" {
			bodyLines = append(bodyLines, extractKanbanTextLines(b)...)
			continue
		}

		grp := ""
		if b.Meta != nil {
			grp, _ = b.Meta["group"].(string)
		}
		isCardOrPage := isSubDocCarrierBlock(b)
		if isCardOrPage {
			subID := ""
			cardTitle := ""
			cardExcerpt := ""
			if b.Meta != nil {
				subID, _ = b.Meta["subDocId"].(string)
				subID = strings.TrimSpace(subID)
				cardTitle, _ = b.Meta["cardTitle"].(string)
				cardExcerpt, _ = b.Meta["cardExcerpt"].(string)
			}

			var subDoc model.Document
			hasActiveSubDoc := false
			subAllowedForTitle := false
			if isSafeDocID(subID) && subID != doc.ID && !visited[subID] && depth < aiMaxSubDocDepth && *subDocBudget > 0 {
				rawSummary, rawSummaryExists := rawDocMeta[subID]
				if !rawSummaryExists || rawSummary.DeletedAt == 0 {
					subPath := filepath.Join(h.DataDir, "workspaces", wsID, "docs", subID+".json")
					if storage.ReadJSON(subPath, &subDoc) == nil && subDoc.DeletedAt == 0 {
						// 權限防護：非工作區成員（單篇外部協作者）僅能讀取已明確授權文件，或直屬於當前授權父樹的子頁，
						// 嚴格禁止藉由任意 subDocId 偷窺工作區內其他未授權頂層文件或他人文件之子頁。
						canAccessSub := isWorkspaceMember
						if !canAccessSub {
							if _, visible := visibleDocMeta[subID]; visible {
								canAccessSub = true
							} else {
								subParent := strings.TrimSpace(subDoc.ParentDocID)
								if subParent == "" && rawSummaryExists {
									subParent = strings.TrimSpace(rawSummary.ParentDocID)
								}
								if subParent == doc.ID || (subParent == "" && (subDoc.IsSubDoc || (rawSummaryExists && rawSummary.IsSubDoc))) {
									canAccessSub = true
								}
							}
						}
						if canAccessSub {
							hasActiveSubDoc = true
							subAllowedForTitle = true
						}
					}
				}
			}

			resolvedTitle := ""
			if hasActiveSubDoc && !isPlaceholderCardTitle(subDoc.Title) {
				resolvedTitle = strings.TrimSpace(subDoc.Title)
			} else if isSafeDocID(subID) && (isWorkspaceMember || subAllowedForTitle) {
				if summary, ok := rawDocMeta[subID]; ok && summary.DeletedAt == 0 && !isPlaceholderCardTitle(summary.Title) {
					resolvedTitle = strings.TrimSpace(summary.Title)
				}
			}
			if resolvedTitle == "" && !isPlaceholderCardTitle(cardTitle) {
				resolvedTitle = strings.TrimSpace(cardTitle)
			}
			if resolvedTitle == "" && !isPlaceholderCardTitle(b.Content) {
				resolvedTitle = strings.TrimSpace(b.Content)
			}

			label := "卡片"
			if b.Type == "todo" {
				label = "任務詳情"
			} else if b.Type == "page" || grp == "page" {
				label = "子頁面"
			}

			subBody := ""
			if hasActiveSubDoc {
				visited[subID] = true
				*subDocBudget--
				subBody = h.extractDocTextWithActiveSubDocs(wsID, subDoc, rawDocMeta, visibleDocMeta, isWorkspaceMember, depth+1, visited, subDocBudget)
			}

			if subBody != "" {
				headerTitle := resolvedTitle
				if headerTitle == "" {
					headerTitle = label
				}
				bodyLines = append(bodyLines, fmt.Sprintf("[%s] %s", label, headerTitle))
				for _, subLine := range strings.Split(subBody, "\n") {
					if strings.TrimSpace(subLine) != "" {
						bodyLines = append(bodyLines, "  > "+subLine)
					}
				}
			} else if resolvedTitle != "" {
				excerptPart := ""
				if !isPlaceholderCardExcerpt(cardExcerpt) {
					excerptPart = fmt.Sprintf(" (%s)", strings.TrimSpace(cardExcerpt))
				}
				bodyLines = append(bodyLines, fmt.Sprintf("[%s] %s%s", label, resolvedTitle, excerptPart))
			}
			continue
		}

		content := strings.TrimSpace(b.Content)
		if content != "" {
			bodyLines = append(bodyLines, content)
		}
	}
	return strings.Join(bodyLines, "\n")
}

// buildWorkspaceAIContext 在通過權限過濾的前提下，僅從頂層活躍文件建立知識庫上下文，
// 並將每篇頂層文件內嵌的活躍卡片／子頁面內文附掛於對應母文件下（不增加頂層文件篇數）。
func (h *AIHandler) buildWorkspaceAIContext(r *http.Request, wsID string) (string, int, string, bool) {
	if !isSafeDocID(wsID) {
		return "", 0, "", false
	}

	userID := auth.GetUserID(r)
	var wsRole, userEmail string
	if userID != "" {
		wsRole, userEmail, _ = GetWorkspaceUserRole(h.DataDir, userID, wsID)
	}

	rUnlock := rLockWorkspace(h.DataDir, wsID)
	defer rUnlock()

	metaPath := filepath.Join(h.DataDir, "workspaces", wsID, "meta.json")
	var rawMeta model.WorkspaceMeta
	if err := storage.ReadJSON(metaPath, &rawMeta); err != nil {
		return "", 0, "", false
	}

	visibleMeta := rawMeta
	isWorkspaceMember := true
	if userID != "" {
		filtered, allowed := FilterMetaForUser(h.DataDir, wsID, wsRole, userEmail, rawMeta)
		if !allowed {
			return "", 0, "", false
		}
		visibleMeta = filtered
		isWorkspaceMember = wsRole == "owner" || wsRole == "editor" || wsRole == "viewer"
	} else if strings.TrimSpace(rawMeta.OwnerEmail) != "" && !isOrphanLocalEmail(rawMeta.OwnerEmail) {
		// 具有真實擁有者的工作區禁止匿名回退掃描
		return "", 0, "", false
	}

	// 1. 讀取所有可見且活躍的文件實體，同時收集被引用的 subDocId 集合以過濾未標記舊子頁
	loadedDocs := make(map[string]model.Document)
	referencedSubIDs := make(map[string]bool)
	for docID, summary := range visibleMeta.DocMeta {
		if !isSafeDocID(docID) || summary.DeletedAt > 0 || summary.IsTask {
			continue
		}
		docPath := filepath.Join(h.DataDir, "workspaces", wsID, "docs", docID+".json")
		var d model.Document
		if err := storage.ReadJSON(docPath, &d); err != nil {
			continue
		}
		if d.DeletedAt > 0 || d.IsTask {
			continue
		}
		loadedDocs[docID] = d
		for _, subID := range extractBlockSubDocIDs(d) {
			referencedSubIDs[subID] = true
		}
	}

	// 2. 篩選出頂層活躍文件（排除軟刪除、任務、isSubDoc / parentDocId 及被引用之 subDocId）
	var topDocs []model.Document
	for docID, summary := range visibleMeta.DocMeta {
		if summary.DeletedAt > 0 || summary.IsTask || summary.IsSubDoc || strings.TrimSpace(summary.ParentDocID) != "" {
			continue
		}
		if referencedSubIDs[docID] {
			continue
		}
		d, ok := loadedDocs[docID]
		if !ok {
			continue
		}
		if d.DeletedAt > 0 || d.IsTask || d.IsSubDoc || strings.TrimSpace(d.ParentDocID) != "" {
			continue
		}
		topDocs = append(topDocs, d)
	}

	if len(topDocs) == 0 {
		return "", 0, strings.TrimSpace(visibleMeta.Name), true
	}

	sort.Slice(topDocs, func(i, j int) bool {
		if topDocs[i].UpdatedAt != topDocs[j].UpdatedAt {
			return topDocs[i].UpdatedAt > topDocs[j].UpdatedAt
		}
		return topDocs[i].ID < topDocs[j].ID
	})

	docSections := make([]string, 0, len(topDocs))
	for _, d := range topDocs {
		visited := map[string]bool{d.ID: true}
		budget := aiMaxSubDocsPerDoc
		body := h.extractDocTextWithActiveSubDocs(wsID, d, rawMeta.DocMeta, visibleMeta.DocMeta, isWorkspaceMember, 0, visited, &budget)
		title := strings.TrimSpace(d.Title)
		if title == "" {
			title = "未命名文件"
		}
		if strings.TrimSpace(body) != "" {
			docSections = append(docSections, fmt.Sprintf("【文件《%s》】：\n%s", title, body))
		} else {
			docSections = append(docSections, fmt.Sprintf("【文件《%s》】：\n（目前沒有內容）", title))
		}
	}

	joined := strings.Join(docSections, "\n\n")
	runes := []rune(joined)
	if len(runes) > aiMaxContextRunes {
		joined = string(runes[:aiMaxContextRunes]) + "\n\n（…上下文超過長度上限，已自動截斷其餘內容…）"
	}

	return joined, len(topDocs), strings.TrimSpace(visibleMeta.Name), true
}

func (h *AIHandler) StreamChat(w http.ResponseWriter, r *http.Request) {
	wsID := chi.URLParam(r, "ws")

	var req AIChatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 24*1024*1024)).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid payload"}`, http.StatusBadRequest)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, `{"error":"Streaming not supported by server"}`, http.StatusInternalServerError)
		return
	}

	currentImages, imgErr := sanitizeAIImages(req.Images, aiMaxImagesPerMessage)
	if imgErr != nil {
		writeAIErrorJSON(w, http.StatusBadRequest, imgErr.Error(), false)
		return
	}

	historyTurns, histErr := normalizeAIHistoryTurns(req.History, aiMaxTotalRequestImages-len(currentImages))
	if histErr != nil {
		writeAIErrorJSON(w, http.StatusBadRequest, histErr.Error(), false)
		return
	}

	// 0. 嚴格收緊工作區上下文回退條件：
	//    僅在明確請求 workspace 上下文（或舊版未指定具體單篇標題的全域請求）且 DocText 為空時，
	//    才透過 FilterMetaForUser 權限過濾與頂層活躍文件規則組裝上下文，避免空白單篇文件誤掃全工作區。
	scope := strings.ToLower(strings.TrimSpace(req.ContextScope))
	trimmedTitle := strings.TrimSpace(req.DocTitle)
	allowWorkspaceFallback := wsID != "" &&
		strings.TrimSpace(req.DocText) == "" &&
		(scope == "workspace" || (scope == "" && (trimmedTitle == "" || trimmedTitle == "全域知識庫")))

	if allowWorkspaceFallback {
		if ctxText, topCount, wsName, allowed := h.buildWorkspaceAIContext(r, wsID); allowed && topCount > 0 {
			req.DocText = ctxText
			if trimmedTitle == "" || trimmedTitle == "全域知識庫" {
				if wsName != "" {
					req.DocTitle = fmt.Sprintf("%s (%d 篇文件)", wsName, topCount)
				} else {
					req.DocTitle = fmt.Sprintf("知識庫 (%d 篇文件)", topCount)
				}
			}
		}
	}

	reqBaseURL := strings.TrimSpace(req.BaseURL)
	userID := strings.TrimSpace(auth.GetUserID(r))
	if userID == "" && reqBaseURL != "" {
		if _, err := h.validateExternalAIBaseURL(reqBaseURL); err != nil {
			writeAIErrorJSON(w, http.StatusBadRequest, err.Error(), false)
			return
		}
		if !isTrustedOfficialAIBaseURL(reqBaseURL) && !(h.AllowLocalhostForTest && isLoopbackURL(reqBaseURL)) {
			writeAIErrorJSON(w, http.StatusUnauthorized, "匿名公開 AI 端點禁止自訂外部 Base URL，請先登入後使用", false)
			return
		}
	}

	// 1. 解析完整 AI 配置（優先順序：請求自帶 > 授權工作區設定 > 已認證環境變數）
	cfg := h.resolveAIConfig(r, wsID, req)

	// 若未配置任何外部 API Key，啟用內建離線智慧分析模式
	if cfg.APIKey == "" {
		streamBuiltinNraftAI(w, flusher, req)
		return
	}

	if _, err := h.validateExternalAIBaseURL(cfg.BaseURL); err != nil {
		writeAIErrorJSON(w, http.StatusBadRequest, err.Error(), false)
		return
	}

	// 2. 構建 System Prompt、多輪對話歷史與當前使用者提問
	actionSystemPrompt := "你是 Nimbus 智慧筆記雲的專屬 AI 助理 Glow，擅長寫作、整理與知識分析。請一律使用繁體中文清晰回答，善用 Markdown 標題與清單結構。"
	switch req.Action {
	case "summarize":
		actionSystemPrompt = "你是專業的文字摘要助理。請將使用者提供的內容精確提煉為結構化核心要點與關鍵結論，條理分明。"
	case "rewrite":
		actionSystemPrompt = "你是專業的文字重構編輯。請優化使用者的文句表達，使其邏輯清晰、文字精煉專業，並保持原意。"
	case "continue":
		actionSystemPrompt = "你是文章續寫助理。請根據現有文章脈絡自然向下延伸內容，保持語調與格式一致。"
	case "grammar":
		actionSystemPrompt = "你是專業校對編輯。請修正文中的錯別字、語病與標點符號，並提升專業可讀性。"
	case "action_items":
		actionSystemPrompt = "你是專案管理助理。請從文件中提取具體可執行的待辦事項，使用 `- [ ]` Markdown 清單格式輸出。"
	case "brainstorm":
		actionSystemPrompt = "你是創意策略顧問。請根據目前文件主題發散出 5 個具深度與創意的延伸構想與執行方向。"
	case "translate":
		actionSystemPrompt = "你是專業翻譯員。請根據使用者指示將內容精準翻譯為地道流暢的目標語言。"
	case "qa":
		actionSystemPrompt = "請根據目前文件內容與使用者的提問給予精準切題、結構清晰的解答。"
	}
	systemPrompt := actionSystemPrompt
	if cfg.SystemPrompt != "" {
		systemPrompt = cfg.SystemPrompt + "\n\n【當前任務指令】\n" + actionSystemPrompt
	}

	effectivePrompt := strings.TrimSpace(req.Prompt)
	if effectivePrompt == "" && len(currentImages) > 0 {
		effectivePrompt = "請仔細觀察並分析我上傳的圖片內容，以繁體中文清楚說明重點。"
	} else {
		effectivePrompt = req.Prompt
	}

	safeDocText := truncateAIDocTextForModel(req.DocText, cfg.Provider, cfg.Model)
	userContent := effectivePrompt
	if strings.TrimSpace(safeDocText) != "" {
		userContent = fmt.Sprintf("【文件標題】：%s\n【文件內容】：\n%s\n\n【使用者指示】：\n%s", req.DocTitle, safeDocText, effectivePrompt)
	}

	// 合併歷史與當次提問：若 history 最後一則是 user，與當次 userContent 安全合併以避免連續 user 觸發嚴格對話模板錯誤
	conversationTurns := make([]normalizedAIChatTurn, 0, len(historyTurns)+1)
	for _, turn := range historyTurns {
		cp := turn
		if len(turn.Images) > 0 {
			cp.Images = append([]parsedAIImage(nil), turn.Images...)
		}
		conversationTurns = append(conversationTurns, cp)
	}
	if len(conversationTurns) > 0 && conversationTurns[len(conversationTurns)-1].Role == "user" {
		last := &conversationTurns[len(conversationTurns)-1]
		if strings.TrimSpace(userContent) != "" {
			if strings.TrimSpace(last.Text) != "" {
				last.Text = last.Text + "\n\n" + userContent
			} else {
				last.Text = userContent
			}
		}
		if len(currentImages) > 0 {
			combinedImgs := append(last.Images, currentImages...)
			if len(combinedImgs) > aiMaxImagesPerMessage {
				combinedImgs = combinedImgs[len(combinedImgs)-aiMaxImagesPerMessage:]
			}
			last.Images = combinedImgs
		}
	} else {
		conversationTurns = append(conversationTurns, normalizedAIChatTurn{
			Role:   "user",
			Text:   userContent,
			Images: currentImages,
		})
	}

	client := h.newSafeStreamingHTTPClient(60 * time.Second)
	defer client.CloseIdleConnections()

	// Gemini 原生 Key (非 OpenRouter) 嘗試 Gemini 原生串流端點：
	// 若為預設 Google 端點則嘗試候選快速模型；若為用戶自訂合法代理 baseUrl，尊重該 baseUrl（若代理僅支援 OpenAI 相容協議則自動回退至下方 /chat/completions）。
	isDefaultGeminiOrigin := strings.Contains(strings.ToLower(cfg.BaseURL), "generativelanguage.googleapis.com")
	hasTestNativeOrigin := h.AllowLocalhostForTest && strings.TrimSpace(h.geminiNativeOriginForTest) != ""
	if cfg.Provider == "gemini" && strings.HasPrefix(cfg.APIKey, "AIza") {
		cleanModel := strings.TrimPrefix(cfg.Model, "models/")
		candidateModels := []string{}
		if cleanModel != "" {
			candidateModels = append(candidateModels, cleanModel)
		}
		if isDefaultGeminiOrigin || hasTestNativeOrigin {
			for _, fastM := range []string{"gemini-2.5-flash", "gemini-2.0-flash"} {
				if !strings.EqualFold(cleanModel, fastM) {
					candidateModels = append(candidateModels, fastM)
				}
			}
		}
		for _, tryModel := range candidateModels {
			if h.streamGeminiNativeSSE(w, r, flusher, client, cfg.BaseURL, cfg.APIKey, tryModel, systemPrompt, conversationTurns) {
				return
			}
		}
	}

	targetURL := strings.TrimRight(cfg.BaseURL, "/") + "/chat/completions"

	// 僅對 OpenRouter 免費模型啟動免費韌性管線（同模型 400 自癒 + 跨免費模型備援 + SSE 首包預讀驗證）；
	// 付費模型與其他供應商維持嚴格單次呼叫與真實錯誤透傳。
	if cfg.Provider == "openrouter" && isOpenRouterFreeModel(cfg.Model) {
		h.streamOpenRouterFreeChatWithResilience(w, r, flusher, client, targetURL, cfg, systemPrompt, conversationTurns)
		return
	}

	messages := buildOpenAIChatMessages(systemPrompt, conversationTurns, false)
	payload, _ := buildChatCompletionPayload(cfg, cfg.Model, messages, false)
	payloadBytes, _ := json.Marshal(payload)
	apiReq, err := http.NewRequestWithContext(r.Context(), "POST", targetURL, bytes.NewReader(payloadBytes))
	if err != nil {
		writeAIErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("建立 AI API 請求失敗: %v", err), false)
		return
	}
	apiReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	apiReq.Header.Set("Content-Type", "application/json")
	if cfg.Provider == "openrouter" {
		setOpenRouterHeaders(apiReq, r)
	}

	resp, err := client.Do(apiReq)
	if err != nil {
		writeAIErrorJSON(w, http.StatusBadGateway, fmt.Sprintf("無法連線至 AI 供應商 (%s): %v", cfg.BaseURL, err), true)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
		errMsg := extractUpstreamErrorMessage(resp.StatusCode, errBody)
		writeAIErrorJSON(w, resp.StatusCode, fmt.Sprintf("AI API 呼叫失敗 (HTTP %d / %s): %s", resp.StatusCode, cfg.Model, errMsg), true)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-AI-Resolved-Model", cfg.Model)
	w.WriteHeader(http.StatusOK)

	const maxSSELineBytes = 2 * 1024 * 1024 // 單行 SSE 上限 2MB，防惡意無換行大封包耗盡記憶體
	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	for {
		line, readErr := readSSELineLimited(reader, maxSSELineBytes)
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			// 過濾 OpenRouter SSE keepalive 註解行 (例如 ": OPENROUTER PROCESSING") 避免干擾資料流
			if len(trimmed) > 0 && trimmed[0] != ':' {
				_, _ = w.Write(line)
				flusher.Flush()
			}
		}
		if readErr != nil {
			break
		}
	}
}

func buildOpenAIChatMessages(systemPrompt string, turns []normalizedAIChatTurn, mergeSystemIntoUser bool) []map[string]interface{} {
	messages := make([]map[string]interface{}, 0, len(turns)+1)
	pendingSystem := strings.TrimSpace(systemPrompt)
	if !mergeSystemIntoUser {
		messages = append(messages, map[string]interface{}{
			"role":    "system",
			"content": systemPrompt,
		})
		pendingSystem = ""
	}
	for _, turn := range turns {
		text := turn.Text
		if pendingSystem != "" && turn.Role == "user" {
			if strings.TrimSpace(text) != "" {
				text = "【系統指示】\n" + pendingSystem + "\n\n" + text
			} else {
				text = "【系統指示】\n" + pendingSystem
			}
			pendingSystem = ""
		}
		messages = append(messages, map[string]interface{}{
			"role":    turn.Role,
			"content": buildOpenAICompatibleContent(text, turn.Images),
		})
	}
	if pendingSystem != "" {
		messages = append([]map[string]interface{}{
			{"role": "user", "content": "【系統指示】\n" + pendingSystem},
		}, messages...)
	}
	return messages
}

func buildChatCompletionPayload(cfg resolvedAIConfig, modelID string, messages []map[string]interface{}, stripOptionalParams bool) (map[string]interface{}, bool) {
	payload := map[string]interface{}{
		"model":    modelID,
		"messages": messages,
		"stream":   true,
	}
	hasOptionalParams := false
	if !stripOptionalParams {
		if cfg.Temperature != nil && *cfg.Temperature >= 0 && *cfg.Temperature <= 2 {
			payload["temperature"] = *cfg.Temperature
			hasOptionalParams = true
		}
		if cfg.MaxTokens != nil && *cfg.MaxTokens > 0 {
			payload["max_tokens"] = *cfg.MaxTokens
			hasOptionalParams = true
		}
		if cfg.TopP != nil && *cfg.TopP > 0 && *cfg.TopP <= 1 {
			payload["top_p"] = *cfg.TopP
			hasOptionalParams = true
		}
		if cfg.ReasoningEffort == "low" || cfg.ReasoningEffort == "medium" || cfg.ReasoningEffort == "high" {
			if cfg.Provider == "openrouter" {
				payload["reasoning"] = map[string]string{"effort": cfg.ReasoningEffort}
			} else {
				payload["reasoning_effort"] = cfg.ReasoningEffort
			}
			hasOptionalParams = true
		}
	}
	return payload, hasOptionalParams
}

func peekFirstMeaningfulSSEEvent(reader *bufio.Reader, maxLineBytes int) (firstLine []byte, firstReadErr error, embeddedErrStatus int, embeddedErrMsg string, isEmptyStream bool) {
	for {
		line, readErr := readSSELineLimited(reader, maxLineBytes)
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			// 忽略空白行與 SSE keepalive 註解行（例如 ": OPENROUTER PROCESSING"）
			if len(trimmed) > 0 && trimmed[0] != ':' {
				if bytes.HasPrefix(trimmed, []byte("data:")) {
					payloadStr := strings.TrimSpace(string(bytes.TrimPrefix(trimmed, []byte("data:"))))
					if payloadStr == "" {
						if readErr != nil {
							return nil, readErr, http.StatusBadGateway, "上游免費模型回傳空串流", true
						}
						continue
					}
					if payloadStr == "[DONE]" {
						return nil, nil, http.StatusBadGateway, "上游免費模型未產生任何內容即結束串流 ([DONE])", true
					}
					if strings.HasPrefix(payloadStr, "{") && hasTopLevelJSONError([]byte(payloadStr)) {
						errStatus := extractEmbeddedErrorStatus([]byte(payloadStr))
						errMsg := extractUpstreamErrorMessage(errStatus, []byte(payloadStr))
						return nil, nil, errStatus, errMsg, false
					}
					return line, readErr, 0, "", false
				}
				// 部分代理可能在 HTTP 200 下直接回傳未包 data: 前綴的純 JSON 錯誤物件
				if bytes.HasPrefix(trimmed, []byte("{")) && hasTopLevelJSONError(trimmed) {
					errStatus := extractEmbeddedErrorStatus(trimmed)
					errMsg := extractUpstreamErrorMessage(errStatus, trimmed)
					return nil, nil, errStatus, errMsg, false
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				return nil, readErr, http.StatusBadGateway, "上游免費模型回傳空串流 (EOF)", true
			}
			return nil, readErr, http.StatusBadGateway, fmt.Sprintf("讀取上游串流首包失敗: %v", readErr), true
		}
	}
}

func hasTopLevelJSONError(raw []byte) bool {
	var obj map[string]interface{}
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return false
	}
	errVal, exists := obj["error"]
	if !exists || errVal == nil {
		return false
	}
	switch v := errVal.(type) {
	case string:
		return strings.TrimSpace(v) != ""
	case bool:
		return v
	case map[string]interface{}:
		return len(v) > 0
	default:
		return true
	}
}

func (h *AIHandler) streamOpenRouterFreeChatWithResilience(
	w http.ResponseWriter,
	r *http.Request,
	flusher http.Flusher,
	client *http.Client,
	targetURL string,
	cfg resolvedAIConfig,
	systemPrompt string,
	conversationTurns []normalizedAIChatTurn,
) {
	const maxSSELineBytes = 2 * 1024 * 1024
	originalModel := strings.TrimSpace(cfg.Model)

	hasAnyImages := false
	for _, t := range conversationTurns {
		if len(t.Images) > 0 {
			hasAnyImages = true
			break
		}
	}

	candidates := make([]string, 0, openRouterFreeMaxCandidates)
	scheduled := make(map[string]bool, openRouterFreeMaxCandidates)
	appendCandidate := func(id string) {
		trimmed := strings.TrimSpace(id)
		lower := strings.ToLower(trimmed)
		if trimmed == "" || scheduled[lower] || len(candidates) >= openRouterFreeMaxCandidates {
			return
		}
		scheduled[lower] = true
		candidates = append(candidates, trimmed)
	}

	if isUnsupportedOpenRouterChatModel(originalModel, "", nil, "", nil) {
		log.Printf("[AI OpenRouter Free] 偵測到不支援對話的免費模型 %q，直接改導至 openrouter/free", originalModel)
		appendCandidate("openrouter/free")
	} else {
		appendCandidate(originalModel)
		appendCandidate("openrouter/free")
	}

	cacheExpanded := false
	expandCacheCandidates := func() {
		if cacheExpanded || len(candidates) >= openRouterFreeMaxCandidates {
			return
		}
		cacheExpanded = true
		remaining := openRouterFreeMaxCandidates - len(candidates)
		if remaining > openRouterFreeMaxCachePicks {
			remaining = openRouterFreeMaxCachePicks
		}
		cached := h.getOrRefreshOpenRouterFreeModels(r.Context(), r, cfg)
		for _, id := range selectCachedOpenRouterFreeCandidates(cached, scheduled, hasAnyImages, remaining) {
			appendCandidate(id)
		}
	}

	var attemptedSummaries []string
	lastStatus := http.StatusBadGateway
	lastErrMsg := "OpenRouter 免費模型暫時無法回應"
	lastModel := originalModel

	for idx := 0; ; idx++ {
		if idx >= len(candidates) {
			expandCacheCandidates()
			if idx >= len(candidates) {
				break
			}
		}

		activeModel := candidates[idx]
		lastModel = activeModel
		mergedSystem := false
		strippedParams := false
		modelFailedStatus := 0
		modelFailedMsg := ""

		for {
			if r.Context().Err() != nil {
				return
			}

			messages := buildOpenAIChatMessages(systemPrompt, conversationTurns, mergedSystem)
			payload, hasOptionalParams := buildChatCompletionPayload(cfg, activeModel, messages, strippedParams)
			payloadBytes, _ := json.Marshal(payload)

			apiReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL, bytes.NewReader(payloadBytes))
			if err != nil {
				writeAIErrorJSON(w, http.StatusBadRequest, fmt.Sprintf("建立 AI API 請求失敗: %v", err), false)
				return
			}
			apiReq.Header.Set("Authorization", "Bearer "+cfg.APIKey)
			apiReq.Header.Set("Content-Type", "application/json")
			setOpenRouterHeaders(apiReq, r)

			resp, err := client.Do(apiReq)
			if err != nil {
				if r.Context().Err() != nil {
					return
				}
				modelFailedStatus = http.StatusBadGateway
				if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					modelFailedStatus = http.StatusGatewayTimeout
				}
				modelFailedMsg = fmt.Sprintf("無法連線至 AI 供應商 (%s): %v", cfg.BaseURL, err)
				break
			}

			if resp.StatusCode != http.StatusOK {
				errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
				_ = resp.Body.Close()
				statusCode := resp.StatusCode
				errMsg := extractUpstreamErrorMessage(statusCode, errBody)

				// 明確不可靠換模型解決之錯誤（401 / 403 / 402 / data-policy 404）立即中止並原實回報
				if isFatalOpenRouterError(statusCode, errMsg) {
					writeAIErrorJSON(w, statusCode, fmt.Sprintf("AI API 呼叫失敗 (HTTP %d / %s): %s", statusCode, activeModel, errMsg), true)
					return
				}

				// 同模型 HTTP 400 自癒重試：system role 不支援或可選參數不支援
				if statusCode == http.StatusBadRequest {
					if !mergedSystem && strings.TrimSpace(systemPrompt) != "" && isOpenRouterSystemRoleUnsupported(errMsg) {
						log.Printf("[AI OpenRouter Free] 模型 %q 不支援 system role，併入首則 user 訊息同模型重試", activeModel)
						mergedSystem = true
						continue
					}
					if !strippedParams && hasOptionalParams && isOpenRouterParamUnsupported(errMsg) {
						log.Printf("[AI OpenRouter Free] 模型 %q 不支援部分可選參數，移除可選參數後同模型重試", activeModel)
						strippedParams = true
						continue
					}
				}

				modelFailedStatus = statusCode
				modelFailedMsg = errMsg
				break
			}

			// HTTP 200：先預讀第一條有意義的 SSE 事件再決定是否寫出 200 標頭
			reader := bufio.NewReaderSize(resp.Body, 64*1024)
			firstLine, firstReadErr, embeddedStatus, embeddedMsg, isEmpty := peekFirstMeaningfulSSEEvent(reader, maxSSELineBytes)
			if isEmpty || embeddedStatus != 0 {
				_ = resp.Body.Close()
				statusCode := embeddedStatus
				if statusCode == 0 {
					statusCode = http.StatusBadGateway
				}
				errMsg := embeddedMsg
				if errMsg == "" {
					errMsg = "上游免費模型回傳異常空串流"
				}

				if isFatalOpenRouterError(statusCode, errMsg) {
					writeAIErrorJSON(w, statusCode, fmt.Sprintf("AI API 呼叫失敗 (HTTP %d / %s): %s", statusCode, activeModel, errMsg), true)
					return
				}
				if statusCode == http.StatusBadRequest {
					if !mergedSystem && strings.TrimSpace(systemPrompt) != "" && isOpenRouterSystemRoleUnsupported(errMsg) {
						log.Printf("[AI OpenRouter Free] 模型 %q (SSE 內嵌 400) 不支援 system role，併入首則 user 訊息同模型重試", activeModel)
						mergedSystem = true
						continue
					}
					if !strippedParams && hasOptionalParams && isOpenRouterParamUnsupported(errMsg) {
						log.Printf("[AI OpenRouter Free] 模型 %q (SSE 內嵌 400) 不支援可選參數，移除後同模型重試", activeModel)
						strippedParams = true
						continue
					}
				}

				modelFailedStatus = statusCode
				modelFailedMsg = errMsg
				break
			}

			// 確認收到有效首包：立即送出 200 SSE 標頭、實際解析模型與備援標記並透傳串流
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			w.Header().Set("X-AI-Resolved-Model", activeModel)
			if !strings.EqualFold(activeModel, originalModel) {
				w.Header().Set("X-AI-Fallback-From", originalModel)
			}
			w.WriteHeader(http.StatusOK)

			if len(firstLine) > 0 {
				if firstLine[len(firstLine)-1] != '\n' {
					firstLine = append(firstLine, '\n')
				}
				_, _ = w.Write(firstLine)
				flusher.Flush()
			}

			if firstReadErr == nil {
				for {
					line, readErr := readSSELineLimited(reader, maxSSELineBytes)
					if len(line) > 0 {
						trimmed := bytes.TrimSpace(line)
						if len(trimmed) > 0 && trimmed[0] != ':' {
							_, _ = w.Write(line)
							flusher.Flush()
						}
					}
					if readErr != nil {
						break
					}
				}
			}
			_ = resp.Body.Close()
			return
		}

		if modelFailedStatus != 0 {
			lastStatus = modelFailedStatus
			lastErrMsg = modelFailedMsg
			attemptedSummaries = append(attemptedSummaries, fmt.Sprintf("%s (HTTP %d)", activeModel, modelFailedStatus))
			log.Printf("[AI OpenRouter Free] 模型 %q 失敗 (HTTP %d): %s，準備嘗試下一個免費備援模型", activeModel, modelFailedStatus, modelFailedMsg)
		}
	}

	if len(attemptedSummaries) <= 1 {
		writeAIErrorJSON(w, lastStatus, fmt.Sprintf("AI API 呼叫失敗 (HTTP %d / %s): %s", lastStatus, lastModel, lastErrMsg), true)
		return
	}
	writeAIErrorJSON(
		w,
		lastStatus,
		fmt.Sprintf("OpenRouter 免費模型備援均失敗 (HTTP %d，已嘗試：%s): %s", lastStatus, strings.Join(attemptedSummaries, " → "), lastErrMsg),
		true,
	)
}

// readSSELineLimited 帶單行位元組上限讀取一行 SSE 資料，避免上游傳送無換行超大封包引發 OOM
func readSSELineLimited(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(line)+len(frag) > maxBytes {
			return nil, fmt.Errorf("SSE line exceeds limit (%d bytes)", maxBytes)
		}
		line = append(line, frag...)
		if err != bufio.ErrBufferFull {
			return line, err
		}
	}
}

const (
	aiMaxImagesPerMessage   = 4
	aiMaxTotalRequestImages = 12
	aiMaxImageBase64Chars   = 7 * 1024 * 1024 // 約對應 5MB 原始二進位圖片
)

type parsedAIImage struct {
	MimeType   string
	Base64Data string
	DataURL    string
}

type normalizedAIChatTurn struct {
	Role   string
	Text   string
	Images []parsedAIImage
}

// parseSafeAIDataURLImage 嚴格校驗並標準化 Data URL Base64 圖片（阻斷 SSRF URL 與 SVG/HTML 等非預期內容）
func parseSafeAIDataURLImage(raw string) (parsedAIImage, error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, "data:") {
		return parsedAIImage{}, fmt.Errorf("僅支援安全的 Base64 Data URL 圖片格式")
	}
	commaIdx := strings.IndexByte(trimmed, ',')
	if commaIdx <= 5 {
		return parsedAIImage{}, fmt.Errorf("無效的圖片資料格式")
	}
	header := trimmed[5:commaIdx]
	payload := strings.TrimSpace(trimmed[commaIdx+1:])
	if payload == "" || len(payload) > aiMaxImageBase64Chars {
		return parsedAIImage{}, fmt.Errorf("圖片資料為空或超過單張大小上限")
	}

	parts := strings.Split(header, ";")
	mimeType := strings.ToLower(strings.TrimSpace(parts[0]))
	hasBase64 := false
	for _, p := range parts[1:] {
		if strings.EqualFold(strings.TrimSpace(p), "base64") {
			hasBase64 = true
			break
		}
	}
	if !hasBase64 {
		return parsedAIImage{}, fmt.Errorf("圖片必須為 Base64 編碼格式")
	}

	switch mimeType {
	case "image/jpg":
		mimeType = "image/jpeg"
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		return parsedAIImage{}, fmt.Errorf("不支援的圖片格式 (%s)，僅支援 PNG、JPEG、WebP 或 GIF", mimeType)
	}

	cleanB64 := strings.NewReplacer("\r", "", "\n", "", " ", "").Replace(payload)
	if _, err := base64.StdEncoding.DecodeString(cleanB64); err != nil {
		if _, rawErr := base64.RawStdEncoding.DecodeString(cleanB64); rawErr != nil {
			return parsedAIImage{}, fmt.Errorf("圖片 Base64 編碼無效")
		}
	}

	return parsedAIImage{
		MimeType:   mimeType,
		Base64Data: cleanB64,
		DataURL:    "data:" + mimeType + ";base64," + cleanB64,
	}, nil
}

func sanitizeAIImages(raw []string, maxCount int) ([]parsedAIImage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxCount {
		return nil, fmt.Errorf("單則訊息最多僅能附帶 %d 張圖片", maxCount)
	}
	res := make([]parsedAIImage, 0, len(raw))
	for _, item := range raw {
		if strings.TrimSpace(item) == "" {
			continue
		}
		parsed, err := parseSafeAIDataURLImage(item)
		if err != nil {
			return nil, err
		}
		res = append(res, parsed)
	}
	return res, nil
}

func normalizeAIHistoryTurns(history []AIChatHistoryMessage, maxTotalImages int) ([]normalizedAIChatTurn, error) {
	if len(history) == 0 {
		return nil, nil
	}
	if len(history) > 8 {
		history = history[len(history)-8:]
	}

	turns := make([]normalizedAIChatTurn, 0, len(history))
	for _, hMsg := range history {
		role := strings.ToLower(strings.TrimSpace(hMsg.Role))
		if role == "ai" {
			role = "assistant"
		}
		if role != "user" && role != "assistant" {
			continue
		}
		content := strings.TrimSpace(hMsg.Content)
		imgs, err := sanitizeAIImages(hMsg.Images, aiMaxImagesPerMessage)
		if err != nil {
			return nil, err
		}
		if content == "" && len(imgs) == 0 {
			continue
		}
		// 合併相鄰同角色訊息（如連續多個 user），杜絕嚴格交替對話模板報錯並維持圖片上限
		if len(turns) > 0 && turns[len(turns)-1].Role == role {
			last := &turns[len(turns)-1]
			if content != "" {
				if last.Text != "" {
					last.Text += "\n\n" + content
				} else {
					last.Text = content
				}
			}
			if len(imgs) > 0 {
				combinedImgs := append(last.Images, imgs...)
				if len(combinedImgs) > aiMaxImagesPerMessage {
					combinedImgs = combinedImgs[len(combinedImgs)-aiMaxImagesPerMessage:]
				}
				last.Images = combinedImgs
			}
			continue
		}
		turns = append(turns, normalizedAIChatTurn{
			Role:   role,
			Text:   content,
			Images: imgs,
		})
	}

	// 由最新歷史輪次往回保留圖片，確保整體請求不超過圖片總預算
	budget := maxTotalImages
	if budget < 0 {
		budget = 0
	}
	for i := len(turns) - 1; i >= 0; i-- {
		if len(turns[i].Images) == 0 {
			continue
		}
		if budget <= 0 {
			turns[i].Images = nil
			if turns[i].Text == "" {
				turns[i].Text = "（先前附帶的圖片）"
			}
			continue
		}
		if len(turns[i].Images) > budget {
			turns[i].Images = turns[i].Images[len(turns[i].Images)-budget:]
		}
		budget -= len(turns[i].Images)
	}

	return turns, nil
}

func buildOpenAICompatibleContent(text string, images []parsedAIImage) interface{} {
	if len(images) == 0 {
		return text
	}
	effectiveText := strings.TrimSpace(text)
	if effectiveText == "" {
		effectiveText = "（附帶圖片）"
	}
	parts := make([]map[string]interface{}, 0, 1+len(images))
	parts = append(parts, map[string]interface{}{
		"type": "text",
		"text": effectiveText,
	})
	for _, img := range images {
		parts = append(parts, map[string]interface{}{
			"type": "image_url",
			"image_url": map[string]string{
				"url": img.DataURL,
			},
		})
	}
	return parts
}

func buildGeminiNativePayload(systemPrompt string, turns []normalizedAIChatTurn, modelName string) map[string]interface{} {
	contents := make([]map[string]interface{}, 0, len(turns))
	for _, turn := range turns {
		geminiRole := "user"
		if turn.Role == "assistant" || turn.Role == "model" {
			geminiRole = "model"
		}
		parts := make([]map[string]interface{}, 0, 1+len(turn.Images))
		if strings.TrimSpace(turn.Text) != "" {
			parts = append(parts, map[string]interface{}{"text": turn.Text})
		} else if len(turn.Images) > 0 {
			parts = append(parts, map[string]interface{}{"text": "請分析附帶圖片"})
		}
		for _, img := range turn.Images {
			parts = append(parts, map[string]interface{}{
				"inlineData": map[string]string{
					"mimeType": img.MimeType,
					"data":     img.Base64Data,
				},
			})
		}
		if len(parts) > 0 {
			contents = append(contents, map[string]interface{}{
				"role":  geminiRole,
				"parts": parts,
			})
		}
	}

	nativePayload := map[string]interface{}{
		"contents": contents,
	}
	if strings.TrimSpace(systemPrompt) != "" {
		nativePayload["systemInstruction"] = map[string]interface{}{
			"parts": []map[string]string{
				{"text": systemPrompt},
			},
		}
	}
	if strings.Contains(strings.ToLower(modelName), "2.5-flash") {
		nativePayload["generationConfig"] = map[string]interface{}{
			"thinkingConfig": map[string]interface{}{
				"thinkingBudget": 0,
			},
		}
	}
	return nativePayload
}

// streamGeminiNativeSSE 呼叫 Google Gemini 原生 v1beta streamGenerateContent?alt=sse 極速即時串流 API
// 並將每一塊 Gemini SSE chunk 即時轉換為前端支援的 OpenAI SSE delta 格式推送；
// 嚴格轉義 modelName 與 apiKey 並驗證目標 URL 通過 SSRF 檢查。
func (h *AIHandler) streamGeminiNativeSSE(w http.ResponseWriter, r *http.Request, flusher http.Flusher, client *http.Client, baseURL, apiKey, modelName, systemPrompt string, turns []normalizedAIChatTurn) bool {
	cleanModel := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(modelName), "models/"))
	if cleanModel == "" || strings.Contains(cleanModel, "..") || strings.ContainsAny(cleanModel, "\r\n\x00") {
		return false
	}

	origin := "https://generativelanguage.googleapis.com"
	if h.AllowLocalhostForTest && strings.TrimSpace(h.geminiNativeOriginForTest) != "" {
		origin = strings.TrimRight(strings.TrimSpace(h.geminiNativeOriginForTest), "/")
	} else if parsedBase, err := url.Parse(strings.TrimSpace(baseURL)); err == nil && parsedBase != nil && parsedBase.Scheme != "" && parsedBase.Host != "" {
		// 尊重使用者自訂合法 baseUrl（保留其自訂路徑前綴，僅去除尾端 /v1beta/openai 或 /v1beta 或 /openai）
		cleanPath := strings.TrimRight(parsedBase.Path, "/")
		lowerPath := strings.ToLower(cleanPath)
		switch {
		case strings.HasSuffix(lowerPath, "/v1beta/openai"):
			cleanPath = cleanPath[:len(cleanPath)-len("/v1beta/openai")]
		case strings.HasSuffix(lowerPath, "/v1beta"):
			cleanPath = cleanPath[:len(cleanPath)-len("/v1beta")]
		case strings.HasSuffix(lowerPath, "/openai"):
			cleanPath = cleanPath[:len(cleanPath)-len("/openai")]
		}
		origin = parsedBase.Scheme + "://" + parsedBase.Host + strings.TrimRight(cleanPath, "/")
	}

	// 透過 HTTP Header x-goog-api-key 傳遞 Gemini API Key（僅於 URL 保留 ?alt=sse），杜絕金鑰殘留於 URL 與代理日誌
	sseURL := fmt.Sprintf(
		"%s/v1beta/models/%s:streamGenerateContent?alt=sse",
		origin,
		url.PathEscape(cleanModel),
	)
	if _, err := h.validateExternalAIBaseURL(sseURL); err != nil {
		return false
	}

	nativePayload := buildGeminiNativePayload(systemPrompt, turns, cleanModel)

	b, _ := json.Marshal(nativePayload)
	req, err := http.NewRequestWithContext(r.Context(), "POST", sseURL, bytes.NewReader(b))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", strings.TrimSpace(apiKey))

	resp, err := client.Do(req)
	if err != nil || resp == nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}

	headersSent := false
	wroteText := false
	scanner := bufio.NewScanner(resp.Body)
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 512*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		jsonStr := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if jsonStr == "" || jsonStr == "[DONE]" {
			continue
		}

		var chunk struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal([]byte(jsonStr), &chunk); err != nil {
			continue
		}

		for _, c := range chunk.Candidates {
			for _, p := range c.Content.Parts {
				if p.Text != "" {
					if !headersSent {
						w.Header().Set("Content-Type", "text/event-stream")
						w.Header().Set("Cache-Control", "no-cache")
						w.Header().Set("Connection", "keep-alive")
						headersSent = true
					}
					outChunk := map[string]interface{}{
						"choices": []map[string]interface{}{
							{
								"delta": map[string]string{
									"content": p.Text,
								},
							},
						},
					}
					outBytes, _ := json.Marshal(outChunk)
					fmt.Fprintf(w, "data: %s\n\n", string(outBytes))
					flusher.Flush()
					wroteText = true
				}
			}
		}
	}

	if wroteText {
		fmt.Fprintf(w, "data: [DONE]\n\n")
		flusher.Flush()
		return true
	}
	return false
}
