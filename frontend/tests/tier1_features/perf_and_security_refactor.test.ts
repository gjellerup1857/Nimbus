import { describe, it, expect, vi, afterEach } from 'vitest';
import { h } from 'preact';
import { useRef } from 'preact/hooks';
import type { DocSummary, Document, WorkspaceMeta } from '../../src/types';
import { collectDescendantIdsInMeta } from '../../src/utils/docFilter';
import { renderInlineMarkdown, stripInlineMarkdown } from '../../src/utils/inlineMarkdown';
import { buildDocumentSvg } from '../../src/utils/docExport';
import { evaluateCell } from '../../src/utils/tableFormula';
import { findMatchesInSegment, buildSearchRegex } from '../../src/utils/docFindHighlight';
import { highlightCode } from '../../src/components/Editor/CodeBlockItem';
import { Header } from '../../src/components/Layout/Header';
import { formatFileSize, formatRelativeTime } from '../../src/utils/formatters';
import { registerNraftWebMCPTools, type WebMCPToolDefinition } from '../../src/utils/webmcp';
import { useClickOutside } from '../../src/hooks/useClickOutside';
import { useEscapeKey } from '../../src/hooks/useEscapeKey';
import { currentDoc } from '../../src/state/docs';
import { getAuthToken, token } from '../../src/state/auth';
import { createMockBlock, createMockDocument, mountComponent, waitNextTick } from '../test_helpers';

describe('前端演算法效能加速、安全防禦與共用原語回歸測試', () => {
  let unmountFn: (() => void) | null = null;

  afterEach(() => {
    if (unmountFn) {
      unmountFn();
      unmountFn = null;
    }
    currentDoc.value = null;
    token.value = null;
    try {
      localStorage.removeItem('nraft_token');
    } catch {
      // ignore
    }
    vi.restoreAllMocks();
  });

  it('TC-PERF-01: collectDescendantIdsInMeta 在 2,000 篇深層樹狀文件中精準完整收集子孫且耗時 < 20ms', () => {
    const docMeta: Record<string, DocSummary> = {};
    const now = Date.now();
    docMeta['doc-root'] = {
      id: 'doc-root',
      title: '根文件',
      folderId: '',
      updatedAt: now,
    };

    // 建立 1,500 層深層鏈 + 500 個分支節點（總計 2,001 篇）
    for (let i = 1; i <= 1500; i++) {
      const id = `doc-${i}`;
      docMeta[id] = {
        id,
        title: `深層子頁 ${i}`,
        folderId: '',
        parentDocId: i === 1 ? 'doc-root' : `doc-${i - 1}`,
        isSubDoc: true,
        updatedAt: now,
      };
    }
    for (let j = 1501; j <= 2000; j++) {
      const id = `doc-${j}`;
      docMeta[id] = {
        id,
        title: `分支子頁 ${j}`,
        folderId: '',
        parentDocId: `doc-${(j % 200) + 1}`,
        isSubDoc: true,
        updatedAt: now,
      };
    }

    // 加入一個獨立雜訊節點（不應被收集）
    docMeta['doc-unrelated'] = {
      id: 'doc-unrelated',
      title: '無關文件',
      folderId: '',
      updatedAt: now,
    };

    const t0 = performance.now();
    const descendants = collectDescendantIdsInMeta('doc-root', docMeta);
    const elapsedMs = performance.now() - t0;

    expect(descendants.length).toBe(2000);
    expect(new Set(descendants).size).toBe(2000);
    expect(descendants).toContain('doc-1');
    expect(descendants).toContain('doc-1500');
    expect(descendants).toContain('doc-2000');
    expect(descendants).not.toContain('doc-root');
    expect(descendants).not.toContain('doc-unrelated');
    expect(elapsedMs).toBeLessThan(20);
  });

  it('TC-PERF-02: renderInlineMarkdown 與 stripInlineMarkdown 純文字快路徑、LRU 快取與 XSS / ReDoS 防護 (< 20ms)', () => {
    // 1. 純文字快路徑仍執行 HTML 轉義防 XSS
    expect(renderInlineMarkdown('純文字段落內容 123')).toBe('純文字段落內容 123');
    expect(renderInlineMarkdown('<img src=x onerror=alert(1)>')).toBe('&lt;img src=x onerror=alert(1)&gt;');
    expect(stripInlineMarkdown('  純文字標題  ')).toBe('純文字標題');

    // 2. LRU 快取命中與容量邊界（寫入 > 1,050 筆不報錯且回傳一致）
    const sampleMd = '[安全連結](https://nraft.do) 與 **粗體** 與 ==[hl:blue]螢光==';
    const firstRender = renderInlineMarkdown(sampleMd);
    expect(firstRender).toContain('<a class="nraft-inline-link" href="https://nraft.do"');
    expect(firstRender).toContain('<strong class="nraft-inline-bold">粗體</strong>');
    expect(firstRender).toContain('data-hl="blue"');
    expect(renderInlineMarkdown(sampleMd)).toBe(firstRender);

    for (let i = 0; i < 1050; i++) {
      expect(renderInlineMarkdown(`**項目 ${i}**`)).toBe(`<strong class="nraft-inline-bold">項目 ${i}</strong>`);
    }

    // 3. XSS 連結與控制字元佔位符注入防護
    const evilLink = renderInlineMarkdown('[點擊](javascript:alert(1)) 與 \u0000PH_0\u0000');
    expect(evilLink).not.toContain('<a ');
    expect(evilLink).not.toContain('href=');
    expect(evilLink).not.toContain('\u0000');

    // 4. ReDoS 惡意巢狀重複輸入必須安全且於 20ms 內完成
    const redosPayloads = [
      '**==~~'.repeat(180),
      `${'[u]'.repeat(100)}安全內文${'[/u]'.repeat(100)}`,
      `${'==[hl:blue]'.repeat(100)}標記${'=='.repeat(100)}`,
      `${'[c:#ff0000]'.repeat(100)}紅字${'[/c]'.repeat(100)}`,
    ];

    const t0 = performance.now();
    for (const payload of redosPayloads) {
      const out = renderInlineMarkdown(payload);
      expect(typeof out).toBe('string');
      expect(out).not.toContain('<script>');
    }
    const elapsedMs = performance.now() - t0;
    expect(elapsedMs).toBeLessThan(20);
  });

  it('TC-SEC-01: docExport buildDocumentSvg 嚴格封鎖 data:image/svg+xml;base64 注入並放行合法點陣 PNG', () => {
    const evilSvgDataUri = 'data:image/svg+xml;base64,PHN2ZyBvbmxvYWQ9YWxlcnQoMSk+PC9zdmc+';
    const safePngDataUri = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=';

    const doc = createMockDocument({
      title: 'SVG 圖片匯出安全測試',
      blocks: [
        createMockBlock({ id: 'img-evil', type: 'image', content: evilSvgDataUri, meta: { alt: '惡意SVG' } }),
        createMockBlock({ id: 'img-ext', type: 'image', content: 'https://cdn.example.com/photo.png', meta: { alt: '外部圖片' } }),
        createMockBlock({ id: 'img-safe', type: 'image', content: safePngDataUri, meta: { alt: '安全PNG' } }),
      ],
    });

    const { svg } = buildDocumentSvg(doc);
    expect(svg).not.toContain('data:image/svg+xml');
    expect(svg).toContain('[圖片] 外部圖片');
    expect(svg).toContain(`href="${safePngDataUri}"`);
    expect((svg.match(/<image\s/g) || []).length).toBe(1);
  });

  it('TC-SEC-02: Header 對不安全 publicUrl 進行 isSafeInlineUrl 過濾並強制 rel="noopener noreferrer"', async () => {
    currentDoc.value = createMockDocument({
      id: 'doc-evil-pub',
      title: '惡意公開網址',
      isPublic: true,
      publicUrl: 'javascript:alert(1)',
    });

    const m1 = mountComponent(h(Header, { onPublish: vi.fn() }));
    unmountFn = m1.unmount;
    await waitNextTick();
    expect(m1.container.querySelector('.nraft-header__public-link')).toBeNull();
    m1.unmount();
    unmountFn = null;

    currentDoc.value = createMockDocument({
      id: 'doc-safe-pub',
      title: '安全公開網址',
      isPublic: true,
      publicUrl: 'https://pub.nraft.do/notes/safe-doc',
    });

    const m2 = mountComponent(h(Header, { onPublish: vi.fn() }));
    unmountFn = m2.unmount;
    await waitNextTick();
    const link = m2.container.querySelector('.nraft-header__public-link') as HTMLAnchorElement | null;
    expect(link).not.toBeNull();
    expect(link!.getAttribute('href')).toBe('https://pub.nraft.do/notes/safe-doc');
    expect(link!.getAttribute('rel')).toBe('noopener noreferrer');
  });

  it('TC-PERF-03: CodeBlockItem highlightCode 快取正則並對 >50,000 字元超長程式碼安全降級純文字轉義', () => {
    const normalHtml = highlightCode('const x = calc(10); // comment', 'typescript');
    expect(normalHtml).toContain('<span class="tok-keyword">const</span>');
    expect(normalHtml).toContain('<span class="tok-function">calc</span>');
    expect(normalHtml).toContain('<span class="tok-comment">// comment</span>');

    const hugeCode = `${'<script>const a = 1;</script>\n'.repeat(2000)}`; // > 50,000 chars
    expect(hugeCode.length).toBeGreaterThan(50_000);
    const t0 = performance.now();
    const hugeOut = highlightCode(hugeCode, 'typescript');
    const elapsedMs = performance.now() - t0;

    expect(hugeOut).not.toContain('<script>');
    expect(hugeOut).not.toContain('<span class="tok-keyword">');
    expect(hugeOut).toContain('&lt;script&gt;');
    expect(elapsedMs).toBeLessThan(20);
  });

  it('TC-PERF-04: tableFormula 模組頂層正則複用與 docFindHighlight 複用 RegExp 正確無狀態污染', () => {
    const grid = [
      ['10', '20'],
      ['30', '=SUM(A1:B1)+A2'],
    ];
    expect(evaluateCell('=SUM(A1:B1)+SUM(A2:A2)', grid)).toBe('60');
    expect(evaluateCell('=B2*2', grid)).toBe('120');

    const regex = buildSearchRegex('測試', 'text', false, true)!;
    const h1 = findMatchesInSegment('這是測試一與測試二', regex, true);
    const h2 = findMatchesInSegment('再次測試', regex, true);
    expect(h1.length).toBe(2);
    expect(h2.length).toBe(1);
    expect(h2[0].matchedText).toBe('測試');
  });

  it('TC-WEBMCP-01: webmcp.ts 無 navigator.modelContext 時安全降級，模擬環境下註冊嚴格 JSON Schema 工具並可完整清理', async () => {
    const originalDescriptor = Object.getOwnPropertyDescriptor(navigator, 'modelContext');
    try {
      // 1. 無 navigator.modelContext 時不報錯
      Object.defineProperty(navigator, 'modelContext', {
        configurable: true,
        value: undefined,
      });
      const noopCleanup = registerNraftWebMCPTools();
      expect(typeof noopCleanup).toBe('function');
      expect(() => noopCleanup()).not.toThrow();

      // 2. 模擬支援 navigator.modelContext 的瀏覽器
      const registeredTools = new Map<string, WebMCPToolDefinition>();
      const unregisterSpy = vi.fn((name: string) => {
        registeredTools.delete(name);
      });
      const registerSpy = vi.fn((tool: WebMCPToolDefinition) => {
        registeredTools.set(tool.name, tool);
      });

      Object.defineProperty(navigator, 'modelContext', {
        configurable: true,
        value: {
          registerTool: registerSpy,
          unregisterTool: unregisterSpy,
        },
      });

      let authed = false;
      const sampleMeta: WorkspaceMeta = {
        workspaceId: 'ws-webmcp',
        folders: [{ id: 'f1', name: '產品規格', parentId: '', order: 1 }],
        docMeta: {
          'd-1': { id: 'd-1', title: '系統架構設計', folderId: 'f1', tags: ['架構'], updatedAt: 1700000000000 },
          'd-2': { id: 'd-2', title: '子頁卡片', folderId: 'f1', parentDocId: 'd-1', isSubDoc: true, updatedAt: 1700000000000 },
        },
      };
      const sampleDoc = createMockDocument({
        id: 'd-1',
        title: '系統架構設計',
        isPublic: false,
        blocks: [
          createMockBlock({ id: 'h-1', type: 'heading', content: '**一、總覽**', meta: { level: 1 } }),
          createMockBlock({ id: 'p-1', type: 'paragraph', content: '內文' }),
        ],
      });

      const cleanup = registerNraftWebMCPTools({
        getWorkspaceId: () => 'ws-webmcp',
        getWorkspaceMeta: () => sampleMeta,
        getCurrentDoc: () => sampleDoc,
        isAuthenticated: () => authed,
      });

      expect(registeredTools.size).toBeGreaterThanOrEqual(2);
      expect(registeredTools.size).toBeLessThanOrEqual(4);

      for (const tool of registeredTools.values()) {
        expect(tool.inputSchema.type).toBe('object');
        expect(typeof tool.inputSchema.properties).toBe('object');
        expect(Array.isArray(tool.inputSchema.required)).toBe(true);
        expect(tool.inputSchema.additionalProperties).toBe(false);
        expect(tool.annotations?.readOnlyHint).toBe(true);
      }

      // 未登入時不得洩露私密搜尋結果與文件數量
      const guestOverview = await registeredTools.get('get_workspace_overview')!.execute({});
      expect(guestOverview.authenticated).toBe(false);
      expect(guestOverview.activeDocCount).toBe(0);

      const guestSearch = await registeredTools.get('search_notes')!.execute({ query: '架構' });
      expect(guestSearch.authenticated).toBe(false);
      expect(guestSearch.total).toBe(0);

      // 已登入後可正確查詢概覽、搜尋與文件大綱
      authed = true;
      const authOverview = await registeredTools.get('get_workspace_overview')!.execute({});
      expect(authOverview.authenticated).toBe(true);
      expect(authOverview.activeDocCount).toBe(1);
      expect(authOverview.folderCount).toBe(1);

      const authSearch = await registeredTools.get('search_notes')!.execute({ query: '架構', limit: 5 });
      expect(authSearch.total).toBe(1);
      expect((authSearch.results as Array<{ id: string }>)[0].id).toBe('d-1');

      const outline = await registeredTools.get('get_current_document_outline')!.execute({});
      expect(outline.hasDocument).toBe(true);
      expect((outline.outline as Array<{ text: string }>)[0].text).toBe('一、總覽');

      // 清理後工具全部反註冊且重複呼叫冪等
      const countBeforeCleanup = registeredTools.size;
      cleanup();
      cleanup();
      expect(unregisterSpy).toHaveBeenCalledTimes(countBeforeCleanup);
      expect(registeredTools.size).toBe(0);
    } finally {
      if (originalDescriptor) {
        Object.defineProperty(navigator, 'modelContext', originalDescriptor);
      } else {
        delete (navigator as unknown as Record<string, unknown>).modelContext;
      }
    }
  });

  it('TC-PRIMITIVES-01: useClickOutside、useEscapeKey、formatFileSize、formatRelativeTime 與 getAuthToken 行為正確', async () => {
    // 1. formatFileSize & formatRelativeTime
    expect(formatFileSize(0)).toBe('0 B');
    expect(formatFileSize(null)).toBe('0 B');
    expect(formatFileSize(512)).toBe('512 B');
    expect(formatFileSize(1536)).toBe('1.5 KB');
    expect(formatFileSize(2 * 1024 * 1024)).toBe('2.0 MB');
    expect(formatFileSize(3 * 1024 * 1024 * 1024)).toBe('3.00 GB');

    const baseNow = new Date('2026-06-15T12:00:00Z').getTime();
    expect(formatRelativeTime(baseNow - 20_000, baseNow)).toBe('剛剛');
    expect(formatRelativeTime(baseNow - 5 * 60_000, baseNow)).toBe('5 分鐘前');
    expect(formatRelativeTime(baseNow - 3 * 3_600_000, baseNow)).toBe('3 小時前');
    expect(formatRelativeTime(baseNow - 2 * 86_400_000, baseNow)).toBe('2 天前');
    expect(formatRelativeTime('2025-12-01T00:00:00Z', baseNow)).toBe('2025/12/01');

    // 2. getAuthToken
    expect(getAuthToken()).toBeNull();
    token.value = 'sig-token-123';
    expect(getAuthToken()).toBe('sig-token-123');
    localStorage.setItem('nraft_token', 'storage-token-456');
    expect(getAuthToken()).toBe('storage-token-456');

    // 3. useClickOutside & useEscapeKey
    const onOutside = vi.fn();
    const onEscape = vi.fn();

    function TestPopup({ enabled }: { enabled: boolean }) {
      const boxRef = useRef<HTMLDivElement>(null);
      useClickOutside(boxRef, onOutside, enabled);
      useEscapeKey(onEscape, enabled);
      return h('div', { ref: boxRef, 'data-testid': 'popup-box' }, '彈窗內容');
    }

    const { container, unmount } = mountComponent(h(TestPopup, { enabled: true }));
    unmountFn = unmount;
    await waitNextTick();

    const box = container.querySelector('[data-testid="popup-box"]') as HTMLElement;
    box.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    expect(onOutside).not.toHaveBeenCalled();

    document.body.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    expect(onOutside).toHaveBeenCalledTimes(1);

    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    expect(onEscape).not.toHaveBeenCalled();

    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    expect(onEscape).toHaveBeenCalledTimes(1);
  });
});
