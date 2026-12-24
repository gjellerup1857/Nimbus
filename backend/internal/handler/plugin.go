package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"nraft.do/backend/internal/auth"
	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/netutil"
	"nraft.do/backend/internal/publish"
	"nraft.do/backend/internal/storage"
)

const defaultPluginTrialCredits = 20

// PluginHandler 負責工作區插件市場狀態持久化、資格守門、R2 雲端同步與安全 Webhook 代理
type PluginHandler struct {
	DataDir              string
	R2Publisher          *publish.R2Publisher
	R2Queue              *storage.WriteBehindQueue
	AIHandler            *AIHandler
	AllowLoopbackForTest bool
}

func (h *PluginHandler) resolveWorkspaceID(r *http.Request) (string, string) {
	wsID := chi.URLParam(r, "ws")
	userID := auth.GetUserID(r)
	wsID = resolveWorkspaceAlias(h.DataDir, wsID, userID)
	return wsID, userID
}

// GetPlugins 取得工作區已安裝插件狀態與自訂插件清單 (GET /api/v1/workspaces/{ws}/plugins)
func (h *PluginHandler) GetPlugins(w http.ResponseWriter, r *http.Request) {
	wsID, userID := h.resolveWorkspaceID(r)
	if !isSafeDocID(wsID) {
		writeErr(w, http.StatusBadRequest, "Invalid workspace ID")
		return
	}

	unlock := rLockWorkspace(h.DataDir, wsID)
	defer unlock()

	meta, _ := readMetaCopyCached(h.DataDir, wsID)

	var wsRole string
	if userID != "" {
		wsRole, _, _ = getWorkspaceUserRoleLocked(h.DataDir, userID, wsID, &meta)
		if wsRole == "" {
			writeErr(w, http.StatusForbidden, "Forbidden: 您沒有此工作區的檢視權限")
			return
		}
	}

	installed := meta.Settings.InstalledPlugins
	if installed == nil {
		installed = make(map[string]model.InstalledPluginState)
	}
	custom := make([]model.CustomPluginManifest, 0, len(meta.Settings.CustomPlugins))
	for _, p := range meta.Settings.CustomPlugins {
		if wsRole == "viewer" {
			// 對唯讀成員嚴格遮罩外部 Webhook Secret，防止憑證外洩
			p.WebhookSecret = ""
		}
		custom = append(custom, p)
	}

	writeOK(w, map[string]interface{}{
		"installedPlugins": installed,
		"customPlugins":    custom,
	})
}

// UpdatePlugins 更新工作區已安裝插件與自訂插件清單並同步至 Cloudflare R2 (PUT /api/v1/workspaces/{ws}/plugins)
func (h *PluginHandler) UpdatePlugins(w http.ResponseWriter, r *http.Request) {
	wsID, userID := h.resolveWorkspaceID(r)
	if !isSafeDocID(wsID) {
		http.Error(w, `{"error":"Invalid workspace ID"}`, http.StatusBadRequest)
		return
	}

	bodyBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		http.Error(w, `{"error":"Invalid payload"}`, http.StatusBadRequest)
		return
	}

	var payload struct {
		InstalledPlugins map[string]model.InstalledPluginState `json:"installedPlugins"`
		CustomPlugins    []model.CustomPluginManifest          `json:"customPlugins"`
	}
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		http.Error(w, `{"error":"Invalid JSON format"}`, http.StatusBadRequest)
		return
	}

	var rawMap map[string]json.RawMessage
	_ = json.Unmarshal(bodyBytes, &rawMap)

	unlock := lockWorkspace(h.DataDir, wsID)

	metaPath := filepath.Join(h.DataDir, "workspaces", wsID, "meta.json")
	var meta model.WorkspaceMeta
	_ = storage.ReadJSON(metaPath, &meta)
	if meta.WorkspaceID == "" {
		meta.WorkspaceID = wsID
	}
	if meta.DocMeta == nil {
		meta.DocMeta = make(map[string]model.DocSummary)
	}

	if userID != "" {
		wsRole, userEmail, _ := getWorkspaceUserRoleLocked(h.DataDir, userID, wsID, &meta)
		if wsRole != "owner" && wsRole != "editor" {
			unlock()
			http.Error(w, `{"error":"Forbidden: 您沒有修改此工作區插件設定的權限"}`, http.StatusForbidden)
			return
		}
		if meta.OwnerEmail == "" && userEmail != "" {
			meta.OwnerEmail = userEmail
		}
	}

	if _, hasInstalled := rawMap["installedPlugins"]; hasInstalled {
		if payload.InstalledPlugins == nil {
			meta.Settings.InstalledPlugins = make(map[string]model.InstalledPluginState)
		} else {
			meta.Settings.InstalledPlugins = payload.InstalledPlugins
		}
	}
	if _, hasCustom := rawMap["customPlugins"]; hasCustom {
		if payload.CustomPlugins == nil {
			meta.Settings.CustomPlugins = make([]model.CustomPluginManifest, 0)
		} else {
			meta.Settings.CustomPlugins = payload.CustomPlugins
		}
	}

	if meta.Settings.InstalledPlugins == nil {
		meta.Settings.InstalledPlugins = make(map[string]model.InstalledPluginState)
	}
	if meta.Settings.CustomPlugins == nil {
		meta.Settings.CustomPlugins = make([]model.CustomPluginManifest, 0)
	}

	meta.UpdatedAt = time.Now().UnixMilli()
	_ = writeWorkspaceMetaAtomic(h.DataDir, wsID, meta)

	ownerEmail := meta.OwnerEmail
	if isOrphanLocalEmail(ownerEmail) {
		ownerEmail = ResolveWorkspaceOwnerEmail(h.DataDir, wsID)
	}
	installedCopy := meta.Settings.InstalledPlugins
	customCopy := meta.Settings.CustomPlugins
	unlock()

	// 鎖外透過背景 Write-Behind 佇列同步最新工作區元資料至 Cloudflare R2
	if h.R2Publisher != nil && ownerEmail != "" {
		dispatchWorkspaceMetaR2Sync(h.R2Queue, h.R2Publisher, h.DataDir, wsID, ownerEmail)
	}

	writeOK(w, map[string]interface{}{
		"installedPlugins": installedCopy,
		"customPlugins":    customCopy,
	})
}

func (h *PluginHandler) webhookValidateOptions() netutil.ValidateOptions {
	return netutil.ValidateOptions{
		AllowHTTP:         true,
		RequireHTTPS:      false,
		AllowLocalhost:    h.AllowLoopbackForTest,
		BlockPrivateHosts: true,
	}
}

// ValidateWebhookURL 委託 netutil.ValidateExternalURL 執行嚴格 SSRF 防護檢核（絕不洩漏內網 IP）
func (h *PluginHandler) ValidateWebhookURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("Webhook URL 不得為空")
	}
	parsed, err := netutil.ValidateExternalURL(trimmed, h.webhookValidateOptions())
	if err != nil {
		if errors.Is(err, netutil.ErrInvalidURL) {
			return nil, fmt.Errorf("無效的 Webhook URL 格式")
		}
		return nil, fmt.Errorf("SSRF 防護：%w", netutil.ErrBlockedAddress)
	}
	return parsed, nil
}

func (h *PluginHandler) validateTargetIP(ip net.IP) error {
	if ip == nil {
		return fmt.Errorf("SSRF 防護：%w", netutil.ErrBlockedAddress)
	}
	if h.AllowLoopbackForTest && netutil.IsLoopbackIP(ip) {
		return nil
	}
	if netutil.IsNonPublicIP(ip) {
		return fmt.Errorf("SSRF 防護：%w", netutil.ErrBlockedAddress)
	}
	return nil
}

// TriggerWebhook 代理觸發外部 Webhook 並防止 CORS 與 SSRF (POST /api/v1/workspaces/{ws}/plugins/webhook)
func (h *PluginHandler) TriggerWebhook(w http.ResponseWriter, r *http.Request) {
	wsID, userID := h.resolveWorkspaceID(r)
	if !isSafeDocID(wsID) {
		writeErr(w, http.StatusBadRequest, "Invalid workspace ID")
		return
	}

	if userID != "" {
		wsRole, _, _ := getWorkspaceUserRoleCached(h.DataDir, userID, wsID)
		if wsRole != "owner" && wsRole != "editor" {
			writeErr(w, http.StatusForbidden, "Forbidden: 僅限工作區編輯者或擁有者可觸發外部 Webhook")
			return
		}
	}

	var req struct {
		PluginID      string        `json:"pluginId"`
		WebhookURL    string        `json:"webhookUrl"`
		WebhookSecret string        `json:"webhookSecret,omitempty"`
		Title         string        `json:"title"`
		DocID         string        `json:"docId"`
		WorkspaceID   string        `json:"workspaceId"`
		Markdown      string        `json:"markdown"`
		Blocks        []model.Block `json:"blocks,omitempty"`
		TriggeredAt   int64         `json:"triggeredAt,omitempty"`
	}
	if err := decodeJSON(w, r, 4<<20, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "Invalid webhook request payload")
		return
	}

	validatedURL, err := h.ValidateWebhookURL(req.WebhookURL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.WorkspaceID == "" {
		req.WorkspaceID = wsID
	}
	if req.TriggeredAt == 0 {
		req.TriggeredAt = time.Now().UnixMilli()
	}

	outboundPayload := map[string]interface{}{
		"source":      "Nraft.do",
		"pluginId":    req.PluginID,
		"workspaceId": req.WorkspaceID,
		"docId":       req.DocID,
		"title":       req.Title,
		"markdown":    req.Markdown,
		"blocks":      req.Blocks,
		"triggeredAt": req.TriggeredAt,
	}
	payloadBytes, _ := json.Marshal(outboundPayload)

	noRedirect := func(redirectReq *http.Request, via []*http.Request) error {
		// 嚴格停用 POST Webhook 自動跟隨 3xx 重導向並移除敏感標頭，防止 X-Nraft-Webhook-Secret 與文件內容外洩
		redirectReq.Header.Del("X-Nraft-Webhook-Secret")
		redirectReq.Header.Del("Authorization")
		redirectReq.Header.Del("Cookie")
		return fmt.Errorf("安全防護：Webhook 請求禁止自動跟隨重導向")
	}
	client := netutil.NewSafeClientWithOptions(8*time.Second, 0, 0, h.webhookValidateOptions(), noRedirect)

	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, validatedURL.String(), bytes.NewReader(payloadBytes))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "無法建立 Webhook 請求")
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", "Nraft.do-Plugin-Webhook/1.0")
	if secret := strings.TrimSpace(req.WebhookSecret); secret != "" {
		httpReq.Header.Set("X-Nraft-Webhook-Secret", secret)
	}

	start := time.Now()
	resp, err := client.Do(httpReq)
	durationMs := time.Since(start).Milliseconds()
	if err != nil {
		if errors.Is(err, netutil.ErrBlockedAddress) {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("SSRF 防護：%s", netutil.ErrBlockedAddress.Error()))
			return
		}
		log.Printf("[PluginWebhook Error] ws=%s plugin=%s host=%s err=%v", wsID, req.PluginID, validatedURL.Host, err)
		writeErr(w, http.StatusBadGateway, "Webhook 目標連線失敗，請檢查目標服務狀態")
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	writeOK(w, map[string]interface{}{
		"statusCode": resp.StatusCode,
		"status":     resp.Status,
		"durationMs": durationMs,
	})
}

func (h *PluginHandler) hasWorkspaceBYOK(r *http.Request, wsID string, meta *model.WorkspaceMeta) bool {
	if h.AIHandler != nil {
		return h.AIHandler.HasWorkspaceBYOK(r, wsID)
	}
	if meta == nil {
		return false
	}
	return strings.TrimSpace(meta.Settings.AIKey) != ""
}

func isEntitlementActiveForWorkspace(status *model.PluginEntitlementStatus) bool {
	if status == nil {
		return false
	}
	switch status.PlanTier {
	case "pro_managed", "byok_license":
		return true
	case "trial":
		return status.ManagedCreditsLeft > 0
	default:
		return false
	}
}

func normalizeEntitlementStatus(status *model.PluginEntitlementStatus, pluginID, wsID string, trialClaimed, hasBYOK bool) *model.PluginEntitlementStatus {
	var out model.PluginEntitlementStatus
	if status != nil {
		out = *status
	}
	if out.PluginID == "" {
		out.PluginID = pluginID
	}
	if out.WorkspaceID == "" {
		out.WorkspaceID = wsID
	}
	if out.PlanTier == "" {
		out.PlanTier = "none"
	}
	out.TrialClaimedByUser = out.TrialClaimedByUser || trialClaimed
	out.HasBYOK = hasBYOK
	return &out
}

// GetPluginEntitlement 查詢指定插件在工作區的授權狀態、剩餘託管點數與 BYOK 資格
// (GET /api/v1/workspaces/{ws}/plugins/{pluginId}/entitlement)
func (h *PluginHandler) GetPluginEntitlement(w http.ResponseWriter, r *http.Request) {
	wsID, userID := h.resolveWorkspaceID(r)
	pluginID := strings.TrimSpace(chi.URLParam(r, "pluginId"))
	if !isSafeDocID(wsID) || !isSafeDocID(pluginID) {
		http.Error(w, `{"error":"Invalid workspace or plugin ID"}`, http.StatusBadRequest)
		return
	}

	rUnlock := rLockWorkspace(h.DataDir, wsID)
	metaPath := filepath.Join(h.DataDir, "workspaces", wsID, "meta.json")
	var meta model.WorkspaceMeta
	_ = storage.ReadJSON(metaPath, &meta)
	var wsRole string
	if userID != "" {
		wsRole, _, _ = getWorkspaceUserRoleLocked(h.DataDir, userID, wsID, &meta)
	}
	rUnlock()

	if userID != "" {
		if wsRole != "owner" && wsRole != "editor" && wsRole != "viewer" {
			http.Error(w, `{"error":"Forbidden: 您沒有此工作區的檢視權限"}`, http.StatusForbidden)
			return
		}
	} else if strings.TrimSpace(meta.OwnerEmail) != "" && !isOrphanLocalEmail(meta.OwnerEmail) {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	var currentUser *model.User
	if userID != "" {
		currentUser, _ = ResolveUserByID(h.DataDir, userID)
	}
	trialClaimed := currentUser != nil && currentUser.ClaimedPluginTrials[pluginID] > 0
	hasBYOK := h.hasWorkspaceBYOK(r, wsID, &meta)

	provider := GetPluginEntitlementProvider(pluginID)
	var status *model.PluginEntitlementStatus
	if provider == nil {
		status = &model.PluginEntitlementStatus{
			PluginID:           pluginID,
			WorkspaceID:        wsID,
			PlanTier:           "none",
			ManagedCreditsLeft: 0,
			CreditsUsedTotal:   0,
			TrialClaimedByUser: trialClaimed,
			HasBYOK:            hasBYOK,
			CanActivate:        true,
		}
	} else {
		rawStatus, err := provider.GetEntitlement(h.DataDir, wsID, currentUser, hasBYOK)
		if err != nil {
			log.Printf("[PluginEntitlement Error] GetEntitlement ws=%s plugin=%s err=%v", wsID, pluginID, err)
			http.Error(w, `{"error":"查詢插件授權狀態失敗"}`, http.StatusInternalServerError)
			return
		}
		status = normalizeEntitlementStatus(rawStatus, pluginID, wsID, trialClaimed, hasBYOK)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"code": 0,
		"data": status,
	})
}

// ActivatePlugin 執行插件啟用前資格守門與帳號一次性試用發放（嚴格僅限工作區 owner）
// (POST /api/v1/workspaces/{ws}/plugins/{pluginId}/activate)
func (h *PluginHandler) ActivatePlugin(w http.ResponseWriter, r *http.Request) {
	wsID, userID := h.resolveWorkspaceID(r)
	pluginID := strings.TrimSpace(chi.URLParam(r, "pluginId"))
	if !isSafeDocID(wsID) || !isSafeDocID(pluginID) {
		http.Error(w, `{"error":"Invalid workspace or plugin ID"}`, http.StatusBadRequest)
		return
	}
	if userID == "" {
		http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}

	rUnlock := rLockWorkspace(h.DataDir, wsID)
	metaPath := filepath.Join(h.DataDir, "workspaces", wsID, "meta.json")
	var meta model.WorkspaceMeta
	_ = storage.ReadJSON(metaPath, &meta)
	wsRole, _, _ := getWorkspaceUserRoleLocked(h.DataDir, userID, wsID, &meta)
	rUnlock()

	if wsRole != "owner" {
		http.Error(w, `{"error":"Forbidden: 僅限工作區擁有者可啟用插件授權"}`, http.StatusForbidden)
		return
	}

	hasBYOK := h.hasWorkspaceBYOK(r, wsID, &meta)
	provider := GetPluginEntitlementProvider(pluginID)
	if provider == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": 0,
			"data": &model.PluginEntitlementStatus{
				PluginID:    pluginID,
				WorkspaceID: wsID,
				PlanTier:    "none",
				HasBYOK:     hasBYOK,
				CanActivate: true,
			},
		})
		return
	}

	currentUser, _ := ResolveUserByID(h.DataDir, userID)
	if currentUser == nil {
		http.Error(w, `{"error":"User not found"}`, http.StatusNotFound)
		return
	}

	initialStatus, err := provider.GetEntitlement(h.DataDir, wsID, currentUser, hasBYOK)
	if err != nil {
		log.Printf("[PluginActivate Error] GetEntitlement ws=%s plugin=%s err=%v", wsID, pluginID, err)
		http.Error(w, `{"error":"查詢插件授權狀態失敗"}`, http.StatusInternalServerError)
		return
	}

	trialClaimed := currentUser.ClaimedPluginTrials[pluginID] > 0
	if isEntitlementActiveForWorkspace(initialStatus) {
		respStatus := normalizeEntitlementStatus(initialStatus, pluginID, wsID, trialClaimed, hasBYOK)
		respStatus.CanActivate = true
		respStatus.ReasonCode = ""
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": 0,
			"data": respStatus,
		})
		return
	}

	// 透過 updateUsersLocked 原子檢查並搶佔該帳號對此插件的一次性試用資格（防跨工作區與併發重刷）
	nowMs := time.Now().UnixMilli()
	claimedNow := false
	alreadyClaimed := false
	err = updateUsersLocked(h.DataDir, h.R2Publisher, func(users map[string]model.User) (bool, error) {
		for emailKey, u := range users {
			if u.ID != userID {
				continue
			}
			if u.ClaimedPluginTrials != nil && u.ClaimedPluginTrials[pluginID] > 0 {
				alreadyClaimed = true
				return false, nil
			}
			if u.ClaimedPluginTrials == nil {
				u.ClaimedPluginTrials = make(map[string]int64)
			}
			u.ClaimedPluginTrials[pluginID] = nowMs
			users[emailKey] = u
			claimedNow = true
			return true, nil
		}
		return false, errWorkspaceUserNotFound
	})
	if errors.Is(err, errWorkspaceUserNotFound) {
		http.Error(w, `{"error":"User not found"}`, http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("[PluginActivate Error] updateUsersLocked ws=%s plugin=%s err=%v", wsID, pluginID, err)
		writeErr(w, http.StatusInternalServerError, "更新帳號試用領取紀錄失敗")
		return
	}
	if claimedNow {
		invalidateUserCache(h.DataDir)
	}

	if claimedNow {
		provisioned, provErr := provider.ProvisionWorkspaceTrial(h.DataDir, wsID, defaultPluginTrialCredits)
		if provErr != nil {
			log.Printf("[PluginActivate Error] ProvisionWorkspaceTrial ws=%s plugin=%s err=%v，執行試用旗標補償回滾", wsID, pluginID, provErr)
			_ = updateUsersLocked(h.DataDir, h.R2Publisher, func(users map[string]model.User) (bool, error) {
				for emailKey, u := range users {
					if u.ID != userID {
						continue
					}
					if u.ClaimedPluginTrials != nil && u.ClaimedPluginTrials[pluginID] == nowMs {
						delete(u.ClaimedPluginTrials, pluginID)
						users[emailKey] = u
						return true, nil
					}
					return false, nil
				}
				return false, nil
			})
			invalidateUserCache(h.DataDir)
			writeErr(w, http.StatusInternalServerError, "初始化工作區試用額度失敗，請稍後再試")
			return
		}

		respStatus := normalizeEntitlementStatus(provisioned, pluginID, wsID, true, hasBYOK)
		respStatus.CanActivate = true
		respStatus.ReasonCode = ""
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": 0,
			"data": respStatus,
		})
		return
	}

	// 帳號已於他處領過試用：先重查一次當前工作區狀態以容錯同工作區併發雙擊
	if alreadyClaimed {
		refreshedUser, _ := ResolveUserByID(h.DataDir, userID)
		if latestStatus, latestErr := provider.GetEntitlement(h.DataDir, wsID, refreshedUser, hasBYOK); latestErr == nil && isEntitlementActiveForWorkspace(latestStatus) {
			respStatus := normalizeEntitlementStatus(latestStatus, pluginID, wsID, true, hasBYOK)
			respStatus.CanActivate = true
			respStatus.ReasonCode = ""
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"code": 0,
				"data": respStatus,
			})
			return
		}
	}

	// 已領過試用且當前工作區無剩餘試用／付費方案：若有 BYOK 則放行啟用，否則回 402
	if hasBYOK {
		respStatus := normalizeEntitlementStatus(initialStatus, pluginID, wsID, true, true)
		respStatus.CanActivate = true
		respStatus.ReasonCode = ""
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"code": 0,
			"data": respStatus,
		})
		return
	}

	blockedStatus := normalizeEntitlementStatus(initialStatus, pluginID, wsID, true, false)
	blockedStatus.CanActivate = false
	blockedStatus.ReasonCode = "TRIAL_ALREADY_CLAIMED"

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": "此帳號已領取過免費試用額度，請升級工作區授權或於設定中填寫自有 AI 金鑰 (BYOK)",
		"code":  "TRIAL_ALREADY_CLAIMED",
		"data":  blockedStatus,
	})
}
