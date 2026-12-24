/**
 * Nraft.do WebMCP 安全漸進增強工具註冊模組
 * 嚴格偵測 navigator.modelContext.registerTool 能力，不支援時零副作用安全降級（no-op）。
 * 僅註冊最多 4 個唯讀、低風險、具嚴格 JSON Schema 驗證之工作區查詢工具。
 */
import type { DocSummary, Document, WorkspaceMeta } from '../types';
import { getAuthToken, currentWorkspaceId } from '../state/auth';
import { currentDoc, workspaceMeta } from '../state/docs';
import { getActiveTopLevelDocs } from './docFilter';
import { stripInlineMarkdown } from './inlineMarkdown';

export interface WebMCPJsonSchemaProperty {
  type: 'string' | 'number' | 'integer' | 'boolean' | 'array' | 'object';
  description: string;
  minimum?: number;
  maximum?: number;
  minLength?: number;
  maxLength?: number;
}

export interface WebMCPToolInputSchema {
  type: 'object';
  properties: Record<string, WebMCPJsonSchemaProperty>;
  required: string[];
  additionalProperties: false;
}

export interface WebMCPToolDefinition {
  name: string;
  description: string;
  inputSchema: WebMCPToolInputSchema;
  annotations?: {
    readOnlyHint?: boolean;
  };
  execute: (input: Record<string, unknown>) => Promise<Record<string, unknown>> | Record<string, unknown>;
}

export interface WebMCPModelContextLike {
  registerTool: (tool: WebMCPToolDefinition) => unknown;
  unregisterTool?: (name: string) => unknown;
}

export interface RegisterNraftWebMCPOptions {
  getWorkspaceId?: () => string;
  getWorkspaceMeta?: () => WorkspaceMeta | null;
  getCurrentDoc?: () => Document | null;
  isAuthenticated?: () => boolean;
}

let activeCleanup: (() => void) | null = null;

function resolveModelContext(): WebMCPModelContextLike | null {
  if (typeof navigator === 'undefined' || !('modelContext' in navigator)) {
    return null;
  }
  const mc = (navigator as Navigator & { modelContext?: Partial<WebMCPModelContextLike> }).modelContext;
  if (!mc || typeof mc.registerTool !== 'function') {
    return null;
  }
  return mc as WebMCPModelContextLike;
}

/**
 * 註冊 Nraft.do WebMCP 唯讀工具集，並回傳冪等的 cleanup 反註冊函式。
 * 若當前環境不支援 WebMCP（無 navigator.modelContext.registerTool），安全回傳空 cleanup 函式。
 */
export function registerNraftWebMCPTools(options: RegisterNraftWebMCPOptions = {}): () => void {
  const modelContext = resolveModelContext();
  if (!modelContext) {
    return () => {};
  }

  // 防重複註冊：先清理上一輪已註冊的工具
  if (activeCleanup) {
    activeCleanup();
    activeCleanup = null;
  }

  const getWsId = options.getWorkspaceId ?? (() => currentWorkspaceId.value || 'default');
  const getMeta = options.getWorkspaceMeta ?? (() => workspaceMeta.value);
  const getDoc = options.getCurrentDoc ?? (() => currentDoc.value);
  const checkAuth = options.isAuthenticated ?? (() => Boolean(getAuthToken()));

  const registeredNames: string[] = [];
  const toolDisposers: Array<() => void> = [];

  const tools: WebMCPToolDefinition[] = [
    {
      name: 'get_workspace_overview',
      description:
        '取得目前 Nraft.do 工作區的安全概覽（登入狀態、工作區識別、頂層活躍文件數、資料夾數與目前開啟文件標題）。',
      inputSchema: {
        type: 'object',
        properties: {},
        required: [],
        additionalProperties: false,
      },
      annotations: { readOnlyHint: true },
      execute: () => {
        const authenticated = checkAuth();
        const activeDoc = getDoc();
        if (!authenticated) {
          return {
            authenticated: false,
            workspaceId: null,
            activeDocCount: 0,
            folderCount: 0,
            currentDocument: activeDoc
              ? { id: activeDoc.id, title: activeDoc.title || '未命名頁面', isPublic: Boolean(activeDoc.isPublic) }
              : null,
          };
        }
        const meta = getMeta();
        const activeDocs = getActiveTopLevelDocs(meta?.docMeta);
        const folders = Array.isArray(meta?.folders)
          ? meta!.folders.filter((f) => !(f.deletedAt && f.deletedAt > 0))
          : [];
        return {
          authenticated: true,
          workspaceId: getWsId(),
          activeDocCount: activeDocs.length,
          folderCount: folders.length,
          currentDocument: activeDoc
            ? { id: activeDoc.id, title: activeDoc.title || '未命名頁面', isPublic: Boolean(activeDoc.isPublic) }
            : null,
        };
      },
    },
    {
      name: 'search_notes',
      description: '依關鍵字在目前 Nraft.do 工作區的活躍筆記標題與標籤中搜尋並回傳安全摘要清單。',
      inputSchema: {
        type: 'object',
        properties: {
          query: {
            type: 'string',
            description: '要搜尋的筆記關鍵字（標題或標籤）',
            minLength: 1,
            maxLength: 120,
          },
          limit: {
            type: 'integer',
            description: '回傳筆數上限（1 至 20，預設 10）',
            minimum: 1,
            maximum: 20,
          },
        },
        required: ['query'],
        additionalProperties: false,
      },
      annotations: { readOnlyHint: true },
      execute: (input) => {
        const rawQuery = typeof input?.query === 'string' ? input.query.trim() : '';
        const rawLimit = typeof input?.limit === 'number' && Number.isFinite(input.limit) ? Math.floor(input.limit) : 10;
        const limit = Math.max(1, Math.min(20, rawLimit));
        if (!rawQuery) {
          return { authenticated: checkAuth(), query: '', total: 0, results: [] };
        }
        if (!checkAuth()) {
          return {
            authenticated: false,
            query: rawQuery,
            total: 0,
            results: [],
            notice: '未登入狀態僅提供公開概覽查詢',
          };
        }
        const meta = getMeta();
        const activeDocs: DocSummary[] = getActiveTopLevelDocs(meta?.docMeta);
        const lowerQ = rawQuery.toLowerCase();
        const matched = activeDocs.filter((doc) => {
          const titleHit = (doc.title || '').toLowerCase().includes(lowerQ);
          const tagHit = Array.isArray(doc.tags) && doc.tags.some((t) => String(t).toLowerCase().includes(lowerQ));
          return titleHit || tagHit;
        });
        return {
          authenticated: true,
          query: rawQuery,
          total: matched.length,
          results: matched.slice(0, limit).map((d) => ({
            id: d.id,
            title: d.title || '未命名頁面',
            folderId: d.folderId || '',
            tags: Array.isArray(d.tags) ? d.tags : [],
            updatedAt: d.updatedAt,
          })),
        };
      },
    },
    {
      name: 'get_current_document_outline',
      description: '取得目前開啟的 Nraft.do 文件標題與章節大綱結構（僅回傳純文字標題與層級）。',
      inputSchema: {
        type: 'object',
        properties: {},
        required: [],
        additionalProperties: false,
      },
      annotations: { readOnlyHint: true },
      execute: () => {
        const activeDoc = getDoc();
        if (!activeDoc) {
          return { hasDocument: false, outline: [] };
        }
        if (!checkAuth() && !activeDoc.isPublic) {
          return { hasDocument: false, outline: [], notice: '未登入狀態無法讀取私密文件大綱' };
        }
        const headings = (activeDoc.blocks || [])
          .filter((b) => {
            if (!b) return false;
            const t = b.type as string;
            return t === 'heading' || t === 'h1' || t === 'h2' || t === 'h3';
          })
          .map((b) => {
            const text = stripInlineMarkdown(b.content || '').trim();
            const t = b.type as string;
            const level =
              typeof b.meta?.level === 'number'
                ? b.meta.level
                : t === 'h1'
                  ? 1
                  : t === 'h2'
                    ? 2
                    : t === 'h3'
                      ? 3
                      : 1;
            return { blockId: b.id, level, text };
          })
          .filter((h) => h.text.length > 0);
        return {
          hasDocument: true,
          docId: activeDoc.id,
          title: activeDoc.title || '未命名頁面',
          headingCount: headings.length,
          outline: headings,
        };
      },
    },
  ];

  for (const tool of tools) {
    try {
      const handle = modelContext.registerTool(tool);
      registeredNames.push(tool.name);
      if (typeof handle === 'function') {
        toolDisposers.push(handle as () => void);
      } else if (handle && typeof (handle as { unregister?: () => void }).unregister === 'function') {
        toolDisposers.push(() => (handle as { unregister: () => void }).unregister());
      } else if (handle && typeof (handle as { dispose?: () => void }).dispose === 'function') {
        toolDisposers.push(() => (handle as { dispose: () => void }).dispose());
      }
    } catch {
      // 單一工具註冊失敗時不影響主應用啟動
    }
  }

  let cleaned = false;
  const cleanup = () => {
    if (cleaned) return;
    cleaned = true;
    for (const dispose of toolDisposers) {
      try {
        dispose();
      } catch {
        // ignore cleanup errors
      }
    }
    if (typeof modelContext.unregisterTool === 'function') {
      for (const name of registeredNames) {
        try {
          modelContext.unregisterTool(name);
        } catch {
          // ignore cleanup errors
        }
      }
    }
    if (activeCleanup === cleanup) {
      activeCleanup = null;
    }
  };

  activeCleanup = cleanup;
  return cleanup;
}
