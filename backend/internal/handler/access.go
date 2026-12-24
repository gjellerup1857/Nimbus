package handler

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"nraft.do/backend/internal/auth"
	"nraft.do/backend/internal/model"
	"nraft.do/backend/internal/publish"
	"nraft.do/backend/internal/storage"
)

type accessCtxKey string

const (
	WorkspaceRoleKey accessCtxKey = "workspaceRole"
	UserEmailKey     accessCtxKey = "userEmail"
)

// ==================== 零鎖 UserCache (atomic.Pointer + os.Stat 驗證) ====================

type userCacheEntry struct {
	user      model.User
	normEmail string
	rawKey    string
}

type userCacheSnapshot struct {
	modTimeUnixNano int64
	size            int64
	fileInfo        os.FileInfo
	exists          bool

	byID        map[string]userCacheEntry
	byEmail     map[string]userCacheEntry
	byWorkspace map[string]string // wsID -> 第一個非孤兒擁有者信箱
}

type userCacheSlot struct {
	snap     atomic.Pointer[userCacheSnapshot]
	reloadMu sync.Mutex
}

var globalUserCaches sync.Map // cleanDataDir -> *userCacheSlot

func getUserCacheSlot(dataDir string) *userCacheSlot {
	key := filepath.Clean(dataDir)
	if v, ok := globalUserCaches.Load(key); ok {
		return v.(*userCacheSlot)
	}
	slot := &userCacheSlot{}
	actual, _ := globalUserCaches.LoadOrStore(key, slot)
	return actual.(*userCacheSlot)
}

func buildUserCacheSnapshot(users map[string]model.User, fi os.FileInfo, exists bool) *userCacheSnapshot {
	snap := &userCacheSnapshot{
		exists:      exists,
		byID:        make(map[string]userCacheEntry, len(users)),
		byEmail:     make(map[string]userCacheEntry, len(users)),
		byWorkspace: make(map[string]string, len(users)),
	}
	if fi != nil {
		snap.fileInfo = fi
		snap.size = fi.Size()
		snap.modTimeUnixNano = fi.ModTime().UnixNano()
	}
	for rawKey, u := range users {
		normEmail := strings.ToLower(strings.TrimSpace(rawKey))
		if normEmail == "" {
			normEmail = strings.ToLower(strings.TrimSpace(u.Email))
		}
		uCopy := cloneCachedUser(u)
		entry := userCacheEntry{
			user:      uCopy,
			normEmail: normEmail,
			rawKey:    rawKey,
		}
		if uCopy.ID != "" {
			snap.byID[uCopy.ID] = entry
		}
		if normEmail != "" {
			snap.byEmail[normEmail] = entry
		}
		if normEmail != "" && !isOrphanLocalEmail(normEmail) {
			for _, wsID := range uCopy.Workspaces {
				if wsID == "" {
					continue
				}
				if existing, ok := snap.byWorkspace[wsID]; !ok || normEmail < existing {
					snap.byWorkspace[wsID] = normEmail
				}
			}
		}
	}
	return snap
}

func cloneCachedUser(u model.User) model.User {
	cp := u
	if u.Workspaces != nil {
		cp.Workspaces = append([]string(nil), u.Workspaces...)
	}
	if u.ClaimedPluginTrials != nil {
		m := make(map[string]int64, len(u.ClaimedPluginTrials))
		for k, v := range u.ClaimedPluginTrials {
			m[k] = v
		}
		cp.ClaimedPluginTrials = m
	}
	return cp
}

// getUserCacheSnapshot 透過 atomic.Pointer + 單次 os.Stat 零鎖取得最新 users.json 唯讀快照，
// 只要磁碟檔案 inode / size / mtime 未變更即零鎖、零檔案讀取、零 JSON 反序列化直接命中。
func getUserCacheSnapshot(dataDir string) (*userCacheSnapshot, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, fmt.Errorf("empty dataDir")
	}
	slot := getUserCacheSlot(dataDir)
	usersPath := filepath.Join(dataDir, "users.json")

	fi, statErr := os.Stat(usersPath)
	cur := slot.snap.Load()
	if statErr == nil {
		if cur != nil && cur.exists && cur.fileInfo != nil &&
			os.SameFile(fi, cur.fileInfo) &&
			fi.Size() == cur.size &&
			fi.ModTime().UnixNano() == cur.modTimeUnixNano {
			return cur, nil
		}
	} else if os.IsNotExist(statErr) {
		if cur != nil && !cur.exists {
			return cur, nil
		}
	}

	slot.reloadMu.Lock()
	defer slot.reloadMu.Unlock()

	fi, statErr = os.Stat(usersPath)
	cur = slot.snap.Load()
	if statErr == nil {
		if cur != nil && cur.exists && cur.fileInfo != nil &&
			os.SameFile(fi, cur.fileInfo) &&
			fi.Size() == cur.size &&
			fi.ModTime().UnixNano() == cur.modTimeUnixNano {
			return cur, nil
		}
	} else if os.IsNotExist(statErr) {
		emptySnap := buildUserCacheSnapshot(nil, nil, false)
		slot.snap.Store(emptySnap)
		return emptySnap, nil
	} else {
		return nil, statErr
	}

	unlockUsers := lockUsersFile(dataDir)
	fiAfter, statAfterErr := os.Stat(usersPath)
	users := make(map[string]model.User)
	var readErr error
	if statAfterErr == nil {
		readErr = storage.ReadJSON(usersPath, &users)
	}
	unlockUsers()

	if statAfterErr != nil {
		if os.IsNotExist(statAfterErr) {
			emptySnap := buildUserCacheSnapshot(nil, nil, false)
			slot.snap.Store(emptySnap)
			return emptySnap, nil
		}
		return nil, statAfterErr
	}
	if readErr != nil {
		return nil, readErr
	}

	newSnap := buildUserCacheSnapshot(users, fiAfter, true)
	slot.snap.Store(newSnap)
	return newSnap, nil
}

// invalidateUserCache 清除指定 dataDir 的使用者快取，強制下次讀取重新載入
func invalidateUserCache(dataDir string) {
	if strings.TrimSpace(dataDir) == "" {
		return
	}
	key := filepath.Clean(dataDir)
	if v, ok := globalUserCaches.Load(key); ok {
		v.(*userCacheSlot).snap.Store(nil)
	}
}

// ==================== Write-Through MetaCache (RWMutex + inode/mtime/size 驗證) ====================

type legacyCollabDocInfo struct {
	ownerLower string
	collabs    []model.DocCollaborator
	folderID   string
}

type cachedWorkspaceMeta struct {
	modTimeUnixNano int64
	size            int64
	fileInfo        os.FileInfo

	meta model.WorkspaceMeta // 唯讀快照，絕不可由外部原地修改

	ownerLower       string
	memberRoles      map[string]string   // lowerEmail -> normalized role
	explicitSharedBy map[string][]string // lowerEmail -> []docID (由 DocMeta 預計算)
	legacyDocIDs     []string            // 缺乏 CollaborationMode/Collaborators/Revision 的歷史摘要 docID

	legacyMu            sync.RWMutex
	legacyDocsDirMod    int64
	legacyDocsDirSize   int64
	legacyDocsLoaded    bool
	legacyDocsInfoByDoc map[string]legacyCollabDocInfo
}

type metaCacheStore struct {
	mu      sync.RWMutex
	entries map[string]*cachedWorkspaceMeta // "<cleanDataDir>::<wsID>" -> entry
}

var globalMetaCache = &metaCacheStore{
	entries: make(map[string]*cachedWorkspaceMeta),
}

func cloneDocSummary(s model.DocSummary) model.DocSummary {
	cp := s
	if s.Collaborators != nil {
		cp.Collaborators = append([]model.DocCollaborator(nil), s.Collaborators...)
	}
	if s.Tags != nil {
		cp.Tags = append([]string(nil), s.Tags...)
	}
	return cp
}

// cloneWorkspaceMeta 產生 WorkspaceMeta 的完整深拷貝，避免呼叫端修改回傳值污染快取或引發資料競態
func cloneWorkspaceMeta(src model.WorkspaceMeta) model.WorkspaceMeta {
	cp := src
	if src.Members != nil {
		cp.Members = append([]model.WorkspaceMember(nil), src.Members...)
	}
	if src.Folders != nil {
		cp.Folders = append([]model.Folder(nil), src.Folders...)
	}
	if src.DocMeta != nil {
		dm := make(map[string]model.DocSummary, len(src.DocMeta))
		for k, v := range src.DocMeta {
			dm[k] = cloneDocSummary(v)
		}
		cp.DocMeta = dm
	}
	if src.Settings.InstalledPlugins != nil {
		ip := make(map[string]model.InstalledPluginState, len(src.Settings.InstalledPlugins))
		for k, v := range src.Settings.InstalledPlugins {
			ip[k] = v
		}
		cp.Settings.InstalledPlugins = ip
	}
	if src.Settings.CustomPlugins != nil {
		cp.Settings.CustomPlugins = append([]model.CustomPluginManifest(nil), src.Settings.CustomPlugins...)
	}
	if src.ActiveInviteTokens != nil {
		m := make(map[string]string, len(src.ActiveInviteTokens))
		for k, v := range src.ActiveInviteTokens {
			m[k] = v
		}
		cp.ActiveInviteTokens = m
	}
	if src.RevokedInviteTokens != nil {
		m := make(map[string]int64, len(src.RevokedInviteTokens))
		for k, v := range src.RevokedInviteTokens {
			m[k] = v
		}
		cp.RevokedInviteTokens = m
	}
	if src.MemberRevokedAfter != nil {
		m := make(map[string]int64, len(src.MemberRevokedAfter))
		for k, v := range src.MemberRevokedAfter {
			m[k] = v
		}
		cp.MemberRevokedAfter = m
	}
	return cp
}

func buildCachedWorkspaceMeta(meta model.WorkspaceMeta, fi os.FileInfo) *cachedWorkspaceMeta {
	safeMeta := cloneWorkspaceMeta(meta)
	entry := &cachedWorkspaceMeta{
		meta:             safeMeta,
		ownerLower:       strings.ToLower(strings.TrimSpace(safeMeta.OwnerEmail)),
		memberRoles:      make(map[string]string, len(safeMeta.Members)),
		explicitSharedBy: make(map[string][]string),
	}
	if fi != nil {
		entry.fileInfo = fi
		entry.size = fi.Size()
		entry.modTimeUnixNano = fi.ModTime().UnixNano()
	}

	for _, m := range safeMeta.Members {
		em := strings.ToLower(strings.TrimSpace(m.Email))
		if em == "" {
			continue
		}
		role := m.Role
		if role != "owner" && role != "editor" && role != "viewer" {
			role = "editor"
		}
		if _, exists := entry.memberRoles[em]; !exists {
			entry.memberRoles[em] = role
		}
	}

	for docID, summary := range safeMeta.DocMeta {
		seenForDoc := make(map[string]struct{}, len(summary.Collaborators)+1)
		if ownerEm := strings.ToLower(strings.TrimSpace(summary.OwnerEmail)); ownerEm != "" {
			seenForDoc[ownerEm] = struct{}{}
			entry.explicitSharedBy[ownerEm] = append(entry.explicitSharedBy[ownerEm], docID)
		}
		for _, c := range summary.Collaborators {
			ce := strings.ToLower(strings.TrimSpace(c.Email))
			if ce == "" {
				continue
			}
			if _, dup := seenForDoc[ce]; !dup {
				seenForDoc[ce] = struct{}{}
				entry.explicitSharedBy[ce] = append(entry.explicitSharedBy[ce], docID)
			}
		}
		if summary.CollaborationMode == "" && len(summary.Collaborators) == 0 && summary.Revision == 0 {
			entry.legacyDocIDs = append(entry.legacyDocIDs, docID)
		}
	}

	return entry
}

// readMetaCached 從 Write-Through MetaCache 取得唯讀快取條目（單次 os.Stat 驗證 inode/size/mtime）
func readMetaCached(dataDir, wsID string) (*cachedWorkspaceMeta, error) {
	if strings.TrimSpace(dataDir) == "" || !isSafeDocID(wsID) {
		return nil, fmt.Errorf("invalid dataDir or workspaceId")
	}
	metaPath := filepath.Join(dataDir, "workspaces", wsID, "meta.json")
	fi, statErr := os.Stat(metaPath)
	if statErr != nil {
		return nil, statErr
	}

	key := workspaceLockKey(dataDir, wsID)
	globalMetaCache.mu.RLock()
	cached, ok := globalMetaCache.entries[key]
	globalMetaCache.mu.RUnlock()
	if ok && cached != nil && cached.fileInfo != nil &&
		os.SameFile(fi, cached.fileInfo) &&
		fi.Size() == cached.size &&
		fi.ModTime().UnixNano() == cached.modTimeUnixNano {
		return cached, nil
	}

	var meta model.WorkspaceMeta
	if err := storage.ReadJSON(metaPath, &meta); err != nil {
		return nil, err
	}
	if fi2, err2 := os.Stat(metaPath); err2 == nil {
		fi = fi2
	}
	entry := buildCachedWorkspaceMeta(meta, fi)

	globalMetaCache.mu.Lock()
	globalMetaCache.entries[key] = entry
	globalMetaCache.mu.Unlock()
	return entry, nil
}

// readMetaCopyCached 回傳指定工作區 meta.json 的安全深拷貝副本（命中快取時零磁碟讀取與 JSON 解析）
func readMetaCopyCached(dataDir, wsID string) (model.WorkspaceMeta, error) {
	entry, err := readMetaCached(dataDir, wsID)
	if err != nil {
		return model.WorkspaceMeta{}, err
	}
	return cloneWorkspaceMeta(entry.meta), nil
}

// writeWorkspaceMetaAtomic 原子寫入 meta.json 並立即 Write-Through 更新 MetaCache
func writeWorkspaceMetaAtomic(dataDir, wsID string, meta model.WorkspaceMeta) error {
	metaPath := filepath.Join(dataDir, "workspaces", wsID, "meta.json")
	if err := storage.WriteJSONAtomic(metaPath, meta); err != nil {
		return err
	}
	if fi, err := os.Stat(metaPath); err == nil {
		entry := buildCachedWorkspaceMeta(meta, fi)
		key := workspaceLockKey(dataDir, wsID)
		globalMetaCache.mu.Lock()
		globalMetaCache.entries[key] = entry
		globalMetaCache.mu.Unlock()
	} else {
		invalidateWorkspaceMetaCache(dataDir, wsID)
	}
	return nil
}

// invalidateWorkspaceMetaCache 移除指定工作區的 MetaCache 條目
func invalidateWorkspaceMetaCache(dataDir, wsID string) {
	key := workspaceLockKey(dataDir, wsID)
	globalMetaCache.mu.Lock()
	delete(globalMetaCache.entries, key)
	globalMetaCache.mu.Unlock()
}

// ensureLegacyCollabCache 僅在工作區含有缺少協作者欄位的舊版摘要時，依 docs/ 目錄 mtime 快取補讀結果
func (c *cachedWorkspaceMeta) ensureLegacyCollabCache(dataDir, wsID string) map[string]legacyCollabDocInfo {
	if len(c.legacyDocIDs) == 0 {
		return nil
	}
	docsDir := filepath.Join(dataDir, "workspaces", wsID, "docs")
	fi, statErr := os.Stat(docsDir)
	if statErr != nil {
		return nil
	}
	modNano := fi.ModTime().UnixNano()
	sz := fi.Size()

	c.legacyMu.RLock()
	if c.legacyDocsLoaded && c.legacyDocsDirMod == modNano && c.legacyDocsDirSize == sz {
		info := c.legacyDocsInfoByDoc
		c.legacyMu.RUnlock()
		return info
	}
	c.legacyMu.RUnlock()

	loaded := make(map[string]legacyCollabDocInfo, len(c.legacyDocIDs))
	for _, docID := range c.legacyDocIDs {
		if !isSafeDocID(docID) {
			continue
		}
		var doc model.Document
		if storage.ReadJSON(filepath.Join(docsDir, docID+".json"), &doc) == nil {
			loaded[docID] = legacyCollabDocInfo{
				ownerLower: strings.ToLower(strings.TrimSpace(doc.OwnerEmail)),
				collabs:    append([]model.DocCollaborator(nil), doc.Collaborators...),
				folderID:   doc.FolderID,
			}
		}
	}

	c.legacyMu.Lock()
	c.legacyDocsDirMod = modNano
	c.legacyDocsDirSize = sz
	c.legacyDocsLoaded = true
	c.legacyDocsInfoByDoc = loaded
	c.legacyMu.Unlock()
	return loaded
}

// hasAnyExplicitlySharedDoc 零拷貝快速檢查指定信箱於該工作區內是否有任何明確受邀的單篇共享文件
func (c *cachedWorkspaceMeta) hasAnyExplicitlySharedDoc(dataDir, wsID, userEmail string) bool {
	if c == nil || userEmail == "" {
		return false
	}
	normEmail := strings.ToLower(strings.TrimSpace(userEmail))
	if ids := c.explicitSharedBy[normEmail]; len(ids) > 0 {
		return true
	}
	if len(c.legacyDocIDs) == 0 {
		return false
	}
	legacyMap := c.ensureLegacyCollabCache(dataDir, wsID)
	for _, info := range legacyMap {
		if info.ownerLower == normEmail {
			return true
		}
		for _, col := range info.collabs {
			if strings.EqualFold(col.Email, normEmail) {
				return true
			}
		}
	}
	return false
}

// LookupUserTokenVersion 純唯讀查詢指定 userID 的工作階段版本號（走零鎖 UserCache，絕不建立孤兒帳號或寫入磁碟）
func LookupUserTokenVersion(dataDir, userID string) (int64, bool) {
	uid := strings.TrimSpace(userID)
	if dataDir == "" || uid == "" {
		return 0, false
	}
	snap, err := getUserCacheSnapshot(dataDir)
	if err != nil || snap == nil {
		return 0, false
	}
	if entry, ok := snap.byID[uid]; ok {
		return entry.user.TokenVersion, true
	}
	return 0, false
}

// NewTokenVersionChecker 建立綁定指定 dataDir 的 JWT 工作階段版本檢核器
func NewTokenVersionChecker(dataDir string) auth.TokenVersionChecker {
	return func(userID string) (int64, bool) {
		return LookupUserTokenVersion(dataDir, userID)
	}
}

// ValidateActiveToken 驗證 JWT 簽章、過期時間與單帳號工作階段撤銷狀態
func ValidateActiveToken(dataDir, tokenString string) (*model.AuthClaims, error) {
	return auth.ValidateTokenWithVersion(tokenString, NewTokenVersionChecker(dataDir))
}

// ResolveUserByID 根據 userID 純唯讀查找 User 與其正規化 Email（走零鎖 UserCache，絕不為未知 userID 自動向磁碟寫入孤兒帳號）
func ResolveUserByID(dataDir, userID string) (*model.User, string) {
	uid := strings.TrimSpace(userID)
	if dataDir == "" || uid == "" {
		return nil, ""
	}
	snap, err := getUserCacheSnapshot(dataDir)
	if err != nil || snap == nil {
		return nil, ""
	}
	if entry, ok := snap.byID[uid]; ok {
		uCopy := cloneCachedUser(entry.user)
		return &uCopy, entry.normEmail
	}
	return nil, ""
}

// ResolveWorkspaceOwnerEmail 取得指定工作區的真實擁有者信箱（優先走 MetaCache 與 UserCache，過濾 @nraft.local 孤兒信箱）
func ResolveWorkspaceOwnerEmail(dataDir, wsID string) string {
	var fallbackOrphan string
	if cached, err := readMetaCached(dataDir, wsID); err == nil && cached != nil {
		if cached.ownerLower != "" && !isOrphanLocalEmail(cached.ownerLower) {
			return cached.ownerLower
		}
		if cached.ownerLower != "" {
			fallbackOrphan = cached.ownerLower
		}
		for _, m := range cached.meta.Members {
			cleanMember := strings.ToLower(strings.TrimSpace(m.Email))
			if m.Role == "owner" && cleanMember != "" && !isOrphanLocalEmail(cleanMember) {
				return cleanMember
			}
		}
	}
	if snap, err := getUserCacheSnapshot(dataDir); err == nil && snap != nil {
		if em, ok := snap.byWorkspace[wsID]; ok && em != "" {
			return em
		}
	}
	return fallbackOrphan
}

// evaluateWorkspaceUserRoleReadOnly 零拷貝計算使用者在唯讀 cachedWorkspaceMeta 上的角色及是否需要修復 meta.json
func evaluateWorkspaceUserRoleReadOnly(user *model.User, userEmail, wsID string, cached *cachedWorkspaceMeta) (role string, needWrite bool) {
	if user == nil || userEmail == "" || cached == nil {
		return "", false
	}
	isInUserWorkspaces := false
	for _, w := range user.Workspaces {
		if w == wsID {
			isInUserWorkspaces = true
			break
		}
	}

	if (cached.ownerLower == "" || strings.HasSuffix(cached.ownerLower, "@nraft.local")) && isInUserWorkspaces {
		return "owner", true
	}
	if cached.ownerLower != "" && cached.ownerLower == userEmail {
		return "owner", false
	}
	if mRole, ok := cached.memberRoles[userEmail]; ok {
		return mRole, false
	}
	if isInUserWorkspaces {
		if cached.ownerLower == "" || cached.ownerLower == userEmail || strings.HasSuffix(cached.ownerLower, "@nraft.local") {
			return "owner", true
		}
	}
	return "", false
}

// evaluateWorkspaceUserRole 依 meta 與 user 判定角色及是否需要修復 meta.json（純計算，不寫檔）
func evaluateWorkspaceUserRole(user *model.User, userEmail, wsID string, meta *model.WorkspaceMeta) (role string, needWrite bool) {
	if user == nil || userEmail == "" || meta == nil {
		return "", false
	}

	isInUserWorkspaces := false
	for _, w := range user.Workspaces {
		if w == wsID {
			isInUserWorkspaces = true
			break
		}
	}

	// 1. 若該工作區尚無 OwnerEmail 或為 @nraft.local 孤兒信箱，僅當此 wsID 確實屬於當前用戶的 Workspaces 清單時，才綁定為 owner
	ownerLower := strings.ToLower(strings.TrimSpace(meta.OwnerEmail))
	if (ownerLower == "" || strings.HasSuffix(ownerLower, "@nraft.local")) && isInUserWorkspaces {
		if meta.WorkspaceID == "" {
			meta.WorkspaceID = wsID
		}
		if meta.Name == "" || meta.Name == "預設知識庫" || meta.Name == "My Space" {
			meta.Name = "個人空間"
		}
		meta.OwnerEmail = userEmail
		if meta.DocMeta == nil {
			meta.DocMeta = make(map[string]model.DocSummary)
		}
		return "owner", true
	}

	// 1.5 檢查是否為工作區 Owner
	if meta.OwnerEmail != "" && strings.EqualFold(meta.OwnerEmail, userEmail) {
		return "owner", false
	}

	// 2. 檢查工作區 Members 清單（必須明確受邀加入該空間）
	for _, m := range meta.Members {
		if strings.EqualFold(m.Email, userEmail) {
			if m.Role == "owner" || m.Role == "editor" || m.Role == "viewer" {
				return m.Role, false
			}
			return "editor", false
		}
	}

	// 3. 僅保留舊孤兒工作區遷移的 Owner 自動補齊邏輯；非 Owner 成員權限一律以 meta.json 的 Members 為唯一權威來源
	if isInUserWorkspaces {
		if ownerLower == "" || strings.EqualFold(meta.OwnerEmail, userEmail) || strings.HasSuffix(ownerLower, "@nraft.local") {
			meta.OwnerEmail = userEmail
			return "owner", true
		}
	}

	return "", false
}

// getWorkspaceUserRoleLocked 供已持有指定工作區寫鎖的呼叫端安全判定角色（絕不重入工作區鎖）
func getWorkspaceUserRoleLocked(dataDir, userID, wsID string, meta *model.WorkspaceMeta) (string, string, bool) {
	user, userEmail := ResolveUserByID(dataDir, userID)
	if user == nil || userEmail == "" {
		return "", "", false
	}
	role, needWrite := evaluateWorkspaceUserRole(user, userEmail, wsID, meta)
	return role, userEmail, needWrite
}

// getWorkspaceUserRoleCached 為熱路徑專用的零拷貝角色解析（命中 UserCache + MetaCache 時免除磁碟讀檔與 DocMeta 複製）
func getWorkspaceUserRoleCached(dataDir, userID, wsID string) (string, string, *cachedWorkspaceMeta) {
	user, userEmail := ResolveUserByID(dataDir, userID)
	if user == nil || userEmail == "" {
		cached, _ := readMetaCached(dataDir, wsID)
		return "", "", cached
	}

	// 快路徑：優先透過 MetaCache 檢查角色（零磁碟讀檔與 JSON 解析）
	cached, err := readMetaCached(dataDir, wsID)
	if err == nil && cached != nil {
		role, needWrite := evaluateWorkspaceUserRoleReadOnly(user, userEmail, wsID, cached)
		if !needWrite {
			return role, userEmail, cached
		}
	}

	// 慢路徑：meta.json 尚不存在或確實需要補寫 OwnerEmail 時，升級寫鎖重讀並原子寫入（Write-Through MetaCache）
	wUnlock := lockWorkspace(dataDir, wsID)
	metaPath := filepath.Join(dataDir, "workspaces", wsID, "meta.json")
	var freshMeta model.WorkspaceMeta
	_ = storage.ReadJSON(metaPath, &freshMeta)
	role, needWrite := evaluateWorkspaceUserRole(user, userEmail, wsID, &freshMeta)
	if needWrite {
		_ = writeWorkspaceMetaAtomic(dataDir, wsID, freshMeta)
	}
	wUnlock()

	refreshed, _ := readMetaCached(dataDir, wsID)
	return role, userEmail, refreshed
}

// GetWorkspaceUserRole 判定使用者對目標工作區的角色 ("owner" | "editor" | "viewer" | "")
// 優先命中 UserCache 與 MetaCache 避免重複讀取磁碟與 JSON 反序列化，僅在需補寫 Owner 時升級工作區寫鎖。
func GetWorkspaceUserRole(dataDir, userID, wsID string) (string, string, model.WorkspaceMeta) {
	role, userEmail, cached := getWorkspaceUserRoleCached(dataDir, userID, wsID)
	if cached != nil {
		return role, userEmail, cloneWorkspaceMeta(cached.meta)
	}
	return role, userEmail, model.WorkspaceMeta{}
}

// GetDocUserRole 判定使用者對單篇文章的存取權限 ("owner" | "editor" | "viewer" | "")
func GetDocUserRole(wsRole, userEmail string, doc model.Document) string {
	if wsRole == "owner" {
		return "owner"
	}
	if wsRole == "editor" {
		return "editor"
	}
	if doc.OwnerEmail != "" && userEmail != "" && strings.EqualFold(doc.OwnerEmail, userEmail) {
		return "owner"
	}

	// 檢查單篇文章的 Collaborators 列表
	var docCollabRole string
	if userEmail != "" {
		for _, c := range doc.Collaborators {
			if strings.EqualFold(c.Email, userEmail) {
				if c.Role == "viewer" {
					docCollabRole = "viewer"
				} else {
					docCollabRole = "editor"
				}
				break
			}
		}
	}

	if docCollabRole == "editor" {
		return "editor"
	}
	if doc.CollaborationMode == "link_edit" {
		return "editor"
	}
	if wsRole == "viewer" || docCollabRole == "viewer" {
		return "viewer"
	}
	if doc.CollaborationMode == "link_view" || doc.IsPublic {
		return "viewer"
	}

	return ""
}

// sanitizeWorkspaceMetaForRole 依角色安全剝除伺服器內部管理欄位與敏感憑證（以淺拷貝處理，絕不 mutate 呼叫方資料）
func sanitizeWorkspaceMetaForRole(meta model.WorkspaceMeta, wsRole string) model.WorkspaceMeta {
	sanitized := meta
	// 一律清空伺服器內部邀請與撤銷追蹤欄位，絕不對外回應洩漏
	sanitized.ActiveInviteTokens = nil
	sanitized.RevokedInviteTokens = nil
	sanitized.MemberRevokedAfter = nil

	switch wsRole {
	case "":
		// 單篇外部協作者禁止窺視工作區設定與全體成員清單
		sanitized.Settings = model.WorkspaceSettings{}
		sanitized.Members = nil
	case "viewer":
		// 唯讀成員禁止讀取 AI API Key、Cloudflare API Token 與自訂插件 WebhookSecret
		settingsCopy := sanitized.Settings
		settingsCopy.AIKey = ""
		settingsCopy.CFAPIToken = ""
		if len(settingsCopy.CustomPlugins) > 0 {
			pluginsCopy := make([]model.CustomPluginManifest, len(settingsCopy.CustomPlugins))
			copy(pluginsCopy, settingsCopy.CustomPlugins)
			for i := range pluginsCopy {
				pluginsCopy[i].WebhookSecret = ""
			}
			settingsCopy.CustomPlugins = pluginsCopy
		}
		sanitized.Settings = settingsCopy
	}
	return sanitized
}

// FilterMetaForUser 針對非工作區全權成員（如僅受邀單篇文章的外部協作者）過濾可見的文章與資料夾，
// 並一律剝除敏感憑證與內部邀請管理欄位。優先直接讀取 meta.DocMeta 內的 OwnerEmail/Collaborators，
// 僅針對缺少協作者欄位的舊版摘要才回退讀取磁碟 docs/*.json，徹底消滅 O(N) 磁碟掃描。
func FilterMetaForUser(dataDir, wsID, wsRole, userEmail string, meta model.WorkspaceMeta) (model.WorkspaceMeta, bool) {
	if wsRole == "owner" || wsRole == "editor" || wsRole == "viewer" {
		return sanitizeWorkspaceMetaForRole(meta, wsRole), true
	}
	normEmail := strings.ToLower(strings.TrimSpace(userEmail))
	if normEmail == "" {
		return model.WorkspaceMeta{}, false
	}

	allowedDocs := make(map[string]model.DocSummary)
	allowedFolderIDs := make(map[string]bool)

	var legacyMap map[string]legacyCollabDocInfo
	legacyMapLoaded := false

	for docID, summary := range meta.DocMeta {
		isExplicitlyShared := false
		folderID := summary.FolderID

		if summary.OwnerEmail != "" && strings.EqualFold(summary.OwnerEmail, normEmail) {
			isExplicitlyShared = true
		} else {
			for _, c := range summary.Collaborators {
				if strings.EqualFold(c.Email, normEmail) {
					isExplicitlyShared = true
					break
				}
			}
		}

		// 僅當舊版/手寫測試摘要未包含協作者元資料時，退回檢查磁碟（並複用 MetaCache 增量快取）
		if !isExplicitlyShared && summary.CollaborationMode == "" && len(summary.Collaborators) == 0 && summary.Revision == 0 && dataDir != "" && wsID != "" {
			if !legacyMapLoaded {
				legacyMapLoaded = true
				if cached, err := readMetaCached(dataDir, wsID); err == nil && cached != nil {
					legacyMap = cached.ensureLegacyCollabCache(dataDir, wsID)
				}
			}
			if info, ok := legacyMap[docID]; ok {
				if info.ownerLower == normEmail {
					isExplicitlyShared = true
				} else {
					for _, c := range info.collabs {
						if strings.EqualFold(c.Email, normEmail) {
							isExplicitlyShared = true
							break
						}
					}
				}
				if folderID == "" && info.folderID != "" {
					folderID = info.folderID
				}
			} else if legacyMap == nil {
				docPath := filepath.Join(dataDir, "workspaces", wsID, "docs", docID+".json")
				var doc model.Document
				if err := storage.ReadJSON(docPath, &doc); err == nil {
					if doc.OwnerEmail != "" && strings.EqualFold(doc.OwnerEmail, normEmail) {
						isExplicitlyShared = true
					} else {
						for _, c := range doc.Collaborators {
							if strings.EqualFold(c.Email, normEmail) {
								isExplicitlyShared = true
								break
							}
						}
					}
					if folderID == "" && doc.FolderID != "" {
						folderID = doc.FolderID
					}
				}
			}
		}

		if isExplicitlyShared {
			allowedDocs[docID] = summary
			if folderID != "" {
				allowedFolderIDs[folderID] = true
			}
		}
	}

	if len(allowedDocs) == 0 {
		return model.WorkspaceMeta{}, false
	}

	allowedFolderIDs["folder-root"] = true
	var filteredFolders []model.Folder
	for _, f := range meta.Folders {
		if allowedFolderIDs[f.ID] {
			filteredFolders = append(filteredFolders, f)
		}
	}

	filteredMeta := sanitizeWorkspaceMetaForRole(meta, "")
	filteredMeta.DocMeta = allowedDocs
	filteredMeta.Folders = filteredFolders
	return filteredMeta, true
}

// extractWorkspaceSubPath 取得 /workspaces/{ws} 之後的精準相對子路徑，避免以模糊子字串比對繞過權限檢查
func extractWorkspaceSubPath(urlPath, wsID string) string {
	marker := "/workspaces/" + wsID
	idx := strings.Index(urlPath, marker)
	if idx == -1 {
		return ""
	}
	sub := urlPath[idx+len(marker):]
	if sub == "" {
		return "/"
	}
	return sub
}

// WorkspaceAccessMiddleware 強制驗證使用者對工作區、資料夾與文章的檢視/編輯權限
func WorkspaceAccessMiddleware(dataDir string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			userID := auth.GetUserID(r)
			wsID := chi.URLParam(r, "ws")
			if userID == "" || wsID == "" {
				writeErr(w, http.StatusUnauthorized, "Unauthorized")
				return
			}
			if !isSafeDocID(wsID) {
				writeErr(w, http.StatusBadRequest, "Invalid workspace ID")
				return
			}

			wsRole, userEmail, cachedMeta := getWorkspaceUserRoleCached(dataDir, userID, wsID)
			docID := chi.URLParam(r, "id")
			method := r.Method
			isWrite := method == http.MethodPost || method == http.MethodPut || method == http.MethodDelete || method == http.MethodPatch
			subPath := extractWorkspaceSubPath(r.URL.Path, wsID)

			// 0. 工作區 AI 助理端點 (/ai/chat, /ai/models, /ai/conversations*)：嚴格限工作區成員（owner/editor/viewer）
			if subPath == "/ai" || strings.HasPrefix(subPath, "/ai/") {
				if wsRole != "owner" && wsRole != "editor" && wsRole != "viewer" {
					writeErr(w, http.StatusForbidden, "Forbidden: 您沒有此工作區的 AI 使用權限")
					return
				}
				ctx := context.WithValue(r.Context(), WorkspaceRoleKey, wsRole)
				ctx = context.WithValue(ctx, UserEmailKey, userEmail)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// 0.5 工作區成員管理操作 (POST /invite, DELETE /members/{email})：嚴格僅限工作區 owner
			if (subPath == "/invite" && method == http.MethodPost) || (strings.HasPrefix(subPath, "/members/") && method == http.MethodDelete) {
				if wsRole != "owner" {
					writeErr(w, http.StatusForbidden, "Forbidden: 僅限工作區擁有者可邀請或移除成員")
					return
				}
				ctx := context.WithValue(r.Context(), WorkspaceRoleKey, wsRole)
				ctx = context.WithValue(ctx, UserEmailKey, userEmail)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// 0.55 工作區刪除操作 (DELETE /api/v1/workspaces/{ws})：嚴格僅限工作區 owner
			if (subPath == "" || subPath == "/") && method == http.MethodDelete {
				if wsRole != "owner" {
					writeErr(w, http.StatusForbidden, "Forbidden: 僅限工作區擁有者可刪除工作區")
					return
				}
				ctx := context.WithValue(r.Context(), WorkspaceRoleKey, wsRole)
				ctx = context.WithValue(ctx, UserEmailKey, userEmail)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// 0.6 工作區設定更新 (PUT /settings)：僅限工作區 owner 或 editor，嚴格拒絕 viewer 與非成員
			if subPath == "/settings" {
				if isWrite {
					if wsRole != "owner" && wsRole != "editor" {
						writeErr(w, http.StatusForbidden, "Forbidden: 您沒有修改此工作區設定的權限")
						return
					}
				} else if wsRole != "owner" && wsRole != "editor" && wsRole != "viewer" {
					writeErr(w, http.StatusForbidden, "Forbidden: 您沒有檢視此工作區設定的權限")
					return
				}
				ctx := context.WithValue(r.Context(), WorkspaceRoleKey, wsRole)
				ctx = context.WithValue(ctx, UserEmailKey, userEmail)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// 0.65 工作區插件與啟用授權端點 (/plugins, /plugins/*)：
			// - POST /plugins/{pluginId}/activate 嚴格僅限工作區 owner
			// - 其他 /plugins 與 /plugins/* 寫入方法限 owner / editor
			// - 讀取方法（GET）限工作區成員（owner / editor / viewer），非成員一律 403
			if subPath == "/plugins" || strings.HasPrefix(subPath, "/plugins/") {
				cleanSubPath := strings.TrimRight(subPath, "/")
				if strings.HasPrefix(cleanSubPath, "/plugins/") && strings.HasSuffix(cleanSubPath, "/activate") && method == http.MethodPost {
					if wsRole != "owner" {
						writeErr(w, http.StatusForbidden, "Forbidden: 僅限工作區擁有者可啟用插件授權")
						return
					}
				} else if isWrite {
					if wsRole != "owner" && wsRole != "editor" {
						writeErr(w, http.StatusForbidden, "Forbidden: 您沒有修改此工作區插件或執行此操作的權限")
						return
					}
				} else if wsRole != "owner" && wsRole != "editor" && wsRole != "viewer" {
					writeErr(w, http.StatusForbidden, "Forbidden: 您沒有檢視此工作區插件的權限")
					return
				}
				ctx := context.WithValue(r.Context(), WorkspaceRoleKey, wsRole)
				ctx = context.WithValue(ctx, UserEmailKey, userEmail)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// 0.7 站內通知標記已讀 (POST /notifications/read)：允許任何具此工作區存取權限之成員（含 viewer 與受邀單篇協作者）標記自身通知為已讀
			if subPath == "/notifications/read" && method == http.MethodPost {
				if wsRole == "" && !cachedMeta.hasAnyExplicitlySharedDoc(dataDir, wsID, userEmail) {
					writeErr(w, http.StatusForbidden, "Forbidden: 您沒有此工作區的通知權限")
					return
				}
				ctx := context.WithValue(r.Context(), WorkspaceRoleKey, wsRole)
				ctx = context.WithValue(ctx, UserEmailKey, userEmail)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// 0.75 區塊評論發表／回覆 (POST /comments)：允許具檢視權限的成員（含 viewer 與受邀單篇檢視者）進入 handler，
			// 由 CreateComment 依目標 docId 嚴格檢核文件可見權限（絕不允許修改文件正文）
			if subPath == "/comments" && method == http.MethodPost {
				if wsRole == "" && !cachedMeta.hasAnyExplicitlySharedDoc(dataDir, wsID, userEmail) {
					writeErr(w, http.StatusForbidden, "Forbidden: 您沒有此工作區的評論權限")
					return
				}
				ctx := context.WithValue(r.Context(), WorkspaceRoleKey, wsRole)
				ctx = context.WithValue(ctx, UserEmailKey, userEmail)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// 1. 若為單篇文檔路由 (/docs/{id} 及其子動作 /move, /publish, /unpublish, /restore, /export)
			if docID != "" && strings.HasPrefix(subPath, "/docs/") {
				if !isSafeDocID(docID) {
					writeErr(w, http.StatusBadRequest, "Invalid document ID")
					return
				}
				docPath := filepath.Join(dataDir, "workspaces", wsID, "docs", docID+".json")
				var doc model.Document
				rUnlock := rLockWorkspace(dataDir, wsID)
				docExists := storage.ReadJSON(docPath, &doc) == nil
				rUnlock()

				isMoveOrRestore := strings.HasSuffix(subPath, "/move") || strings.HasSuffix(subPath, "/restore")
				isDeleteOrPublish := method == http.MethodDelete || strings.HasSuffix(subPath, "/publish") || strings.HasSuffix(subPath, "/unpublish")
				isDocOwner := docExists && doc.OwnerEmail != "" && userEmail != "" && strings.EqualFold(doc.OwnerEmail, userEmail)

				if isMoveOrRestore {
					// 移動與從垃圾桶還原嚴格限工作區 owner / editor，禁止單篇外部協作者或 link_edit 操作
					if wsRole != "owner" && wsRole != "editor" {
						writeErr(w, http.StatusForbidden, "Forbidden: 您沒有移動或還原此工作區文章的權限")
						return
					}
				} else if isDeleteOrPublish {
					// 刪除、發布、取消發布限工作區 owner / editor（或文檔真實擁有者本人），禁止單篇 editor / link_edit 刪除或發布擁有者文件
					if wsRole != "owner" && wsRole != "editor" && !isDocOwner {
						writeErr(w, http.StatusForbidden, "Forbidden: 您沒有刪除或發布此文章的權限")
						return
					}
				} else if docExists {
					effectiveRole := GetDocUserRole(wsRole, userEmail, doc)
					if effectiveRole == "" {
						writeErr(w, http.StatusForbidden, "Forbidden: 您沒有此文章的檢視或編輯權限")
						return
					}
					if isWrite && effectiveRole == "viewer" {
						writeErr(w, http.StatusForbidden, "Forbidden: 您僅有此文章的檢視權限，無法編輯或刪除")
						return
					}
				} else {
					// 建立新文章，必須擁有工作區的 owner 或 editor 權限
					if wsRole != "owner" && wsRole != "editor" {
						writeErr(w, http.StatusForbidden, "Forbidden: 您沒有在此工作區建立或編輯文章的權限")
						return
					}
				}

				ctx := context.WithValue(r.Context(), WorkspaceRoleKey, wsRole)
				ctx = context.WithValue(ctx, UserEmailKey, userEmail)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// 2. 若為工作區級別寫入操作 (建立/刪除資料夾、快速新增文件、清空垃圾桶、插件設定、附件上傳等)
			if isWrite {
				if wsRole != "owner" && wsRole != "editor" {
					writeErr(w, http.StatusForbidden, "Forbidden: 您沒有此工作區的編輯或管理權限")
					return
				}
				ctx := context.WithValue(r.Context(), WorkspaceRoleKey, wsRole)
				ctx = context.WithValue(ctx, UserEmailKey, userEmail)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			// 3. 若為工作區讀取操作 (GET /meta, /graph, /mindmap, /sync/recent, /members, /plugins, /attachments/{id})
			if wsRole == "" && !cachedMeta.hasAnyExplicitlySharedDoc(dataDir, wsID, userEmail) {
				writeErr(w, http.StatusForbidden, "Forbidden: 您沒有此工作區或資料夾的檢視權限")
				return
			}

			ctx := context.WithValue(r.Context(), WorkspaceRoleKey, wsRole)
			ctx = context.WithValue(ctx, UserEmailKey, userEmail)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func isOrphanLocalEmail(email string) bool {
	e := strings.ToLower(strings.TrimSpace(email))
	return e == "" || strings.HasSuffix(e, "@nraft.local")
}

func isSeededFakeTaskDoc(docID string) bool {
	return docID == "doc-task-inbox-1" || docID == "doc-task-inbox-2"
}

// EnsureDataAndR2Isolation 啟動時補齊歷史資料的用戶歸屬權限，清理孤兒檔案與假任務、對齊分裂腦 FolderID，
// 並以受限並發與差異化策略將各信箱用戶的獨立資料夾結構同步至 Cloudflare R2（使用全域工作區鎖防併發覆寫）
func EnsureDataAndR2Isolation(dataDir string, r2Pub *publish.R2Publisher) {
	usersPath := filepath.Join(dataDir, "users.json")
	users := make(map[string]model.User)
	unlockUsers := lockUsersFile(dataDir)
	err := storage.ReadJSON(usersPath, &users)
	unlockUsers()
	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// 若啟用 R2，先單次列舉現有 Keys，避免開機無條件全量重寫未變動檔案逼近逾時上限
	existingR2Keys := make(map[string]bool)
	r2DocKeyCounts := make(map[string]int) // "wsID::docID" -> R2 上出現次數
	r2KeysLoaded := false
	if r2Pub != nil {
		if keys, listErr := r2Pub.ListAllKeys(ctx, "users/"); listErr == nil {
			r2KeysLoaded = true
			for _, k := range keys {
				existingR2Keys[k] = true
				if strings.Contains(k, "/workspaces/") && strings.Contains(k, "/docs/") && strings.HasSuffix(k, ".json") {
					wsIdx := strings.Index(k, "/workspaces/")
					sub := k[wsIdx+len("/workspaces/"):]
					if slashIdx := strings.Index(sub, "/"); slashIdx != -1 {
						wsID := sub[:slashIdx]
						lastSlash := strings.LastIndex(k, "/")
						docID := strings.TrimSuffix(k[lastSlash+1:], ".json")
						r2DocKeyCounts[wsID+"::"+docID]++
					}
				}
			}
		} else {
			logR2SyncErr("ListAllKeys", "global", "users/", listErr)
		}
	}

	var r2Tasks []func()
	addR2Task := func(fn func()) {
		if r2Pub != nil {
			r2Tasks = append(r2Tasks, fn)
		}
	}

	orphanUserKeysToDelete := make([]string, 0)
	for rawEmail, u := range users {
		email := strings.ToLower(strings.TrimSpace(rawEmail))
		if email == "" {
			email = strings.ToLower(strings.TrimSpace(u.Email))
		}
		// 移除無任何工作區的 @nraft.local 臨時孤兒帳號記錄
		if strings.HasSuffix(email, "@nraft.local") && len(u.Workspaces) == 0 {
			orphanUserKeysToDelete = append(orphanUserKeysToDelete, rawEmail)
			continue
		}
		if email == "" || strings.HasSuffix(email, "@nraft.local") {
			continue
		}

		userKey := publish.SanitizeEmailKey(email)
		profileKey := fmt.Sprintf("users/%s/profile.json", userKey)
		if r2Pub != nil && (!r2KeysLoaded || !existingR2Keys[profileKey]) {
			emailCopy := email
			uCopy := u
			addR2Task(func() {
				logR2SyncErr("SyncUserProfile", "", emailCopy, r2Pub.SyncUserProfile(ctx, emailCopy, map[string]interface{}{
					"id":          uCopy.ID,
					"email":       emailCopy,
					"displayName": uCopy.DisplayName,
					"provider":    uCopy.Provider,
					"workspaces":  uCopy.Workspaces,
					"createdAt":   uCopy.CreatedAt,
				}))
			})
		}

		for _, wsID := range u.Workspaces {
			if wsID == "" {
				continue
			}
			// 使用全域工作區寫鎖保護單一工作區的本地讀改寫，完成後立刻釋放再背景執行 R2 I/O
			func(wsID, email string, u model.User) {
				unlockWs := lockWorkspace(dataDir, wsID)
				defer unlockWs()

				metaPath := filepath.Join(dataDir, "workspaces", wsID, "meta.json")
				var meta model.WorkspaceMeta
				metaChanged := false
				if err := storage.ReadJSON(metaPath, &meta); err != nil {
					displayName := u.DisplayName
					if displayName == "" {
						displayName = strings.Split(email, "@")[0]
					}
					meta = model.WorkspaceMeta{
						WorkspaceID: wsID,
						Name:        "個人空間",
						Type:        "personal",
						OwnerEmail:  email,
						Members: []model.WorkspaceMember{
							{
								Email:   email,
								Name:    displayName,
								Role:    "owner",
								AddedAt: time.Now().UnixMilli(),
							},
						},
						Folders: []model.Folder{},
						DocMeta: make(map[string]model.DocSummary),
					}
					metaChanged = true
				} else {
					if meta.WorkspaceID == "" {
						meta.WorkspaceID = wsID
						metaChanged = true
					}
					if isOrphanLocalEmail(meta.OwnerEmail) {
						meta.OwnerEmail = email
						metaChanged = true
					}
					if meta.Type == "" {
						meta.Type = "personal"
						metaChanged = true
					}
					if meta.Name == "預設知識庫" || meta.Name == "個人筆記空間" || meta.Name == "My Space" || strings.HasSuffix(meta.Name, " 的知識庫") {
						meta.Name = "個人空間"
						metaChanged = true
					}
					// 確保不包含任何殘留的「根目錄」資料夾
					var cleanFolders []model.Folder
					for _, f := range meta.Folders {
						if f.ID != "folder-root" && f.Name != "根目錄" {
							cleanFolders = append(cleanFolders, f)
						}
					}
					if len(cleanFolders) != len(meta.Folders) {
						meta.Folders = cleanFolders
						metaChanged = true
					}
					// 過濾掉 @nraft.local 孤兒成員並確保真實 Owner 在 Members 中
					var cleanMembers []model.WorkspaceMember
					hasOwnerMember := false
					for _, m := range meta.Members {
						if isOrphanLocalEmail(m.Email) {
							metaChanged = true
							continue
						}
						if strings.EqualFold(m.Email, meta.OwnerEmail) {
							hasOwnerMember = true
						}
						cleanMembers = append(cleanMembers, m)
					}
					meta.Members = cleanMembers
					if !hasOwnerMember {
						displayName := u.DisplayName
						if displayName == "" {
							displayName = strings.Split(meta.OwnerEmail, "@")[0]
						}
						meta.Members = append([]model.WorkspaceMember{
							{
								Email:   meta.OwnerEmail,
								Name:    displayName,
								Role:    "owner",
								AddedAt: time.Now().UnixMilli(),
							},
						}, meta.Members...)
						metaChanged = true
					}

					// 修正 meta.DocMeta 中的孤兒 OwnerEmail 並移除自動塞入的假任務
					if meta.DocMeta == nil {
						meta.DocMeta = make(map[string]model.DocSummary)
					}
					for docID, summary := range meta.DocMeta {
						if isSeededFakeTaskDoc(docID) {
							delete(meta.DocMeta, docID)
							_ = storage.DeleteFile(filepath.Join(dataDir, "workspaces", wsID, "docs", docID+".json"))
							_ = storage.DeleteFile(filepath.Join(dataDir, "workspaces", wsID, "public", docID+".html"))
							if r2Pub != nil {
								ownerCopy := meta.OwnerEmail
								dIDCopy := docID
								fldCopy := summary.FolderID
								addR2Task(func() {
									_ = r2Pub.DeleteSingleHTML(ctx, dIDCopy)
									deleteDocOldR2Keys(ctx, r2Pub, ownerCopy, wsID, dIDCopy, "", true, fldCopy, "root", "")
								})
							}
							metaChanged = true
							continue
						}
						updatedSummary := false
						if isOrphanLocalEmail(summary.OwnerEmail) {
							summary.OwnerEmail = meta.OwnerEmail
							updatedSummary = true
						}
						if summary.FolderID == "folder-root" || summary.FolderID == "root" {
							summary.FolderID = ""
							updatedSummary = true
						}
						if updatedSummary {
							meta.DocMeta[docID] = summary
							metaChanged = true
						}
					}
				}

				isOwnerForR2 := r2Pub != nil && strings.EqualFold(meta.OwnerEmail, email)
				cleanWs := publish.SanitizeSlug(wsID)
				ownerKey := publish.SanitizeEmailKey(email)

				// 清理 workspaces/{wsID}/docs/ 下不在 meta.DocMeta 中的孤兒文件檔，並修正合法文檔的 OwnerEmail 與分裂腦 FolderID
				docsDir := filepath.Join(dataDir, "workspaces", wsID, "docs")
				if entries, err := os.ReadDir(docsDir); err == nil {
					for _, entry := range entries {
						if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
							continue
						}
						docID := strings.TrimSuffix(entry.Name(), ".json")
						docPath := filepath.Join(docsDir, entry.Name())
						var doc model.Document
						if storage.ReadJSON(docPath, &doc) != nil {
							continue
						}

						summary, inMeta := meta.DocMeta[docID]
						if isSeededFakeTaskDoc(docID) || !inMeta {
							// 刪除不在 meta.DocMeta 的孤兒檔案（防止已刪除文件死灰復燃）
							_ = storage.DeleteFile(docPath)
							_ = storage.DeleteFile(filepath.Join(dataDir, "workspaces", wsID, "public", docID+".html"))
							if doc.PublicSlug != "" && doc.PublicSlug != docID {
								_ = storage.DeleteFile(filepath.Join(dataDir, "workspaces", wsID, "public", doc.PublicSlug+".html"))
							}
							if r2Pub != nil {
								ownerCopy := meta.OwnerEmail
								dIDCopy := docID
								slugCopy := doc.PublicSlug
								fldCopy := doc.FolderID
								addR2Task(func() {
									_ = r2Pub.DeleteSingleHTML(ctx, dIDCopy)
									if slugCopy != "" && slugCopy != dIDCopy {
										_ = r2Pub.DeleteSingleHTML(ctx, slugCopy)
									}
									deleteDocOldR2Keys(ctx, r2Pub, ownerCopy, wsID, dIDCopy, "", true, fldCopy, "root", "")
								})
							}
							continue
						}

						docUpdated := false
						oldRawFolder := doc.FolderID
						if isOrphanLocalEmail(doc.OwnerEmail) {
							doc.OwnerEmail = meta.OwnerEmail
							docUpdated = true
						}
						if doc.FolderID == "folder-root" || doc.FolderID == "root" {
							doc.FolderID = ""
							docUpdated = true
						}

						// 防禦性對齊 doc.FolderID 與 meta.DocMeta[docID].FolderID（消除所有方向 Split-Brain 與無效資料夾殘留）
						authoritativeFolder := resolveAuthoritativeDocFolderID(&meta, docID, doc.FolderID)
						if doc.FolderID != authoritativeFolder {
							doc.FolderID = authoritativeFolder
							docUpdated = true
						}
						if summary.FolderID != authoritativeFolder {
							summary.FolderID = authoritativeFolder
							meta.DocMeta[docID] = summary
							metaChanged = true
						}

						if docUpdated {
							_ = storage.WriteJSONAtomic(docPath, doc)
						}

						if isOwnerForR2 {
							targetSeg := r2DocFolderSegment(doc.FolderID)
							targetDocKey := fmt.Sprintf("users/%s/workspaces/%s/folders/%s/docs/%s.json", ownerKey, cleanWs, targetSeg, publish.SanitizeSlug(doc.ID))
							hasDuplicateInR2 := r2DocKeyCounts[wsID+"::"+doc.ID] > 1
							needSyncDoc := docUpdated || !r2KeysLoaded || !existingR2Keys[targetDocKey] || hasDuplicateInR2
							if needSyncDoc {
								docIDCopy := doc.ID
								oldFldCopy := oldRawFolder
								emailCopy := email
								wsIDCopy := wsID
								docPathCopy := docPath
								metaPathCopy := metaPath
								addR2Task(func() {
									// 上傳前以讀鎖重讀最新磁碟 doc 與 meta，防止以鎖前過期快照倒蓋剛發生的 MoveDoc/SaveDoc
									rUnlock := rLockWorkspace(dataDir, wsIDCopy)
									var latestMeta model.WorkspaceMeta
									metaErr := storage.ReadJSON(metaPathCopy, &latestMeta)
									var latestDoc model.Document
									docErr := storage.ReadJSON(docPathCopy, &latestDoc)
									rUnlock()
									if docErr != nil {
										return
									}
									if metaErr == nil {
										if _, stillExists := latestMeta.DocMeta[docIDCopy]; !stillExists {
											return
										}
										latestDoc.FolderID = resolveAuthoritativeDocFolderID(&latestMeta, docIDCopy, latestDoc.FolderID)
									} else {
										latestDoc.FolderID = normalizeFolderID(latestDoc.FolderID)
									}
									syncErr := r2Pub.SyncWorkspaceDoc(ctx, emailCopy, wsIDCopy, latestDoc.FolderID, docIDCopy, latestDoc)
									logR2SyncErr("SyncWorkspaceDoc", wsIDCopy, docIDCopy, syncErr)
									if syncErr == nil && r2DocFolderSegment(oldFldCopy) != r2DocFolderSegment(latestDoc.FolderID) {
										deleteDocOldR2Keys(ctx, r2Pub, emailCopy, wsIDCopy, docIDCopy, latestDoc.FolderID, false, oldFldCopy, "root")
									}
								})
							}
						}
					}
				}

				if metaChanged {
					meta.UpdatedAt = time.Now().UnixMilli()
					_ = writeWorkspaceMetaAtomic(dataDir, wsID, meta)
				}

				// 同步清理 graph.json 中不在 meta.DocMeta 或屬於任務／子頁／已刪除文件的無效節點與連線
				isValidGraphDoc := func(id string) bool {
					if isSeededFakeTaskDoc(id) {
						return false
					}
					s, exists := meta.DocMeta[id]
					if !exists {
						return false
					}
					return s.DeletedAt == 0 && !s.IsTask && !s.IsSubDoc && strings.TrimSpace(s.ParentDocID) == ""
				}
				graphPath := filepath.Join(dataDir, "workspaces", wsID, "graph.json")
				var graph model.GraphData
				if storage.ReadJSON(graphPath, &graph) == nil {
					graphModified := false
					var validNodes []model.GraphNode
					for _, n := range graph.Nodes {
						if isValidGraphDoc(n.ID) {
							if s, ok := meta.DocMeta[n.ID]; ok && n.FolderID != normalizeFolderID(s.FolderID) {
								n.FolderID = normalizeFolderID(s.FolderID)
								graphModified = true
							}
							validNodes = append(validNodes, n)
						} else {
							graphModified = true
						}
					}
					var validLinks []model.GraphLink
					for _, l := range graph.Links {
						if l.Source != l.Target && isValidGraphDoc(l.Source) && isValidGraphDoc(l.Target) {
							validLinks = append(validLinks, l)
						} else {
							graphModified = true
						}
					}
					if graph.Backlinks != nil {
						for k, list := range graph.Backlinks {
							if !isValidGraphDoc(k) {
								delete(graph.Backlinks, k)
								graphModified = true
								continue
							}
							var cleanList []string
							for _, src := range list {
								if src != k && isValidGraphDoc(src) {
									cleanList = append(cleanList, src)
								} else {
									graphModified = true
								}
							}
							graph.Backlinks[k] = cleanList
						}
					}
					if graphModified {
						graph.Nodes = validNodes
						graph.Links = validLinks
						_ = storage.WriteJSONAtomic(graphPath, graph)
					}
				}

				// 只由該工作區的 Owner 負責同步有變動或 R2 缺失的 meta.json 與 folder.json
				if isOwnerForR2 {
					metaKey := fmt.Sprintf("users/%s/workspaces/%s/meta.json", ownerKey, cleanWs)
					if metaChanged || !r2KeysLoaded || !existingR2Keys[metaKey] {
						emailCopy := email
						addR2Task(func() {
							// 執行上傳前以讀鎖重讀最新 meta.json，防止背景 goroutine 覆蓋剛發生的線上異動
							rUnlock := rLockWorkspace(dataDir, wsID)
							var latestMeta model.WorkspaceMeta
							readErr := storage.ReadJSON(metaPath, &latestMeta)
							rUnlock()
							if readErr == nil {
								logR2SyncErr("SyncWorkspaceMeta", wsID, "meta.json", r2Pub.SyncWorkspaceMeta(ctx, emailCopy, wsID, latestMeta))
							}
						})
					}
					for _, folder := range meta.Folders {
						folderKey := fmt.Sprintf("users/%s/workspaces/%s/folders/%s/folder.json", ownerKey, cleanWs, publish.SanitizeSlug(folder.ID))
						if !r2KeysLoaded || !existingR2Keys[folderKey] {
							folderIDCopy := folder.ID
							emailCopy := email
							wsIDCopy := wsID
							metaPathCopy := metaPath
							addR2Task(func() {
								rUnlock := rLockWorkspace(dataDir, wsIDCopy)
								var latestMeta model.WorkspaceMeta
								readErr := storage.ReadJSON(metaPathCopy, &latestMeta)
								rUnlock()
								if readErr != nil {
									return
								}
								for _, latestFolder := range latestMeta.Folders {
									if latestFolder.ID == folderIDCopy && latestFolder.DeletedAt == 0 {
										logR2SyncErr("SyncWorkspaceFolder", wsIDCopy, latestFolder.ID, r2Pub.SyncWorkspaceFolder(ctx, emailCopy, wsIDCopy, latestFolder.ID, latestFolder))
										return
									}
								}
							})
						}
					}
				}
			}(wsID, email, u)
		}
	}

	if len(orphanUserKeysToDelete) > 0 {
		_ = updateUsersLocked(dataDir, nil, func(latestUsers map[string]model.User) (bool, error) {
			changed := false
			for _, k := range orphanUserKeysToDelete {
				if u, exists := latestUsers[k]; exists && len(u.Workspaces) == 0 {
					delete(latestUsers, k)
					changed = true
				}
			}
			return changed, nil
		})
		invalidateUserCache(dataDir)
	}

	if r2Pub != nil {
		// 受限並發執行所有差異化 R2 同步任務（上限 8 個 worker）
		if len(r2Tasks) > 0 {
			workers := 8
			if len(r2Tasks) < workers {
				workers = len(r2Tasks)
			}
			taskCh := make(chan func(), len(r2Tasks))
			var wg sync.WaitGroup
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for fn := range taskCh {
						fn()
					}
				}()
			}
			for _, fn := range r2Tasks {
				taskCh <- fn
			}
			close(taskCh)
			wg.Wait()
		}

		// 以最新磁碟快照序列化上傳 system/users.json，避免過期快照倒蓋併發異動
		if latestUsers, readErr := readUsersSnapshot(dataDir); readErr == nil && len(latestUsers) > 0 {
			enqueueUsersR2Sync(dataDir, r2Pub, cloneUsersMap(latestUsers))
		}
		logR2SyncErr(
			"CleanupUnauthorizedR2Objects",
			"",
			"users/",
			r2Pub.CleanupUnauthorizedR2ObjectsWithLock(ctx, dataDir, func(wsID string) func() {
				return lockWorkspace(dataDir, wsID)
			}),
		)
		log.Printf("[Nraft.do] 🔒 多信箱用戶 R2 專屬資料夾與權限隔離結構同步完成 (差異化任務: %d)", len(r2Tasks))
	}
}
