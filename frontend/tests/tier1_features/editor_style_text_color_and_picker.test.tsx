import { h } from 'preact';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import {
  createMockBlock,
  createMockDocument,
  mountComponent,
  waitNextTick,
} from '../test_helpers';
import {
  normalizeCssColorToHex,
  sanitizeCssColorValue,
} from '../../src/utils/inlineMarkdown';
import {
  InspectorPanel,
  TEXT_COLOR_OPTIONS,
  normalizeHexColorInput,
  hexToHsv,
  hsvToHex,
} from '../../src/components/Editor/InspectorPanel';
import { BlockEditor } from '../../src/components/Editor/BlockEditor';
import { BlockItem } from '../../src/components/Editor/BlockItem';
import { DocThumbnailPreview } from '../../src/components/Explorer/DocThumbnailPreview';
import { LocalDocStore } from '../../src/services/idb';
import { currentDoc, previewSnapshot } from '../../src/state/docs';
import { isSharedDocView, showFormatPanel } from '../../src/state/ui';
import type { DocSummary, Document } from '../../src/types';

function setInputValueAndEmit(input: HTMLInputElement, value: string, eventType: 'input' | 'change' = 'input') {
  input.value = value;
  input.dispatchEvent(new Event(eventType, { bubbles: true }));
}

describe('文件樣式文字顏色渲染鏈、三擊全選單區塊正規化與 2×6 可展開檢色器回歸測試', () => {
  let unmountFn: (() => void) | null = null;

  beforeEach(() => {
    vi.spyOn(LocalDocStore, 'putDoc').mockResolvedValue(undefined);
    vi.spyOn(LocalDocStore, 'putSnapshot').mockResolvedValue(undefined);
    vi.spyOn(LocalDocStore, 'deleteDoc').mockResolvedValue(undefined);
    vi.spyOn(LocalDocStore, 'getSnapshots').mockResolvedValue([]);
    previewSnapshot.value = null;
    isSharedDocView.value = false;
    showFormatPanel.value = true;
    currentDoc.value = null;
  });

  afterEach(() => {
    window.getSelection()?.removeAllRanges();
    if (unmountFn) {
      unmountFn();
      unmountFn = null;
    }
    vi.restoreAllMocks();
  });

  // =========================================================================
  // 1. 色值工具與安全防護
  // =========================================================================
  describe('色值工具與安全防護', () => {
    it('sanitizeCssColorValue 接受合法 #RGB/#RRGGBB/rgb()/hsl() 並嚴格拒絕空值與 CSS 注入字串', () => {
      // 白名單合法色值
      expect(sanitizeCssColorValue('#f0a')).toBe('#f0a');
      expect(sanitizeCssColorValue('#f0a8')).toBe('#f0a8');
      expect(sanitizeCssColorValue('#881337')).toBe('#881337');
      expect(sanitizeCssColorValue('  #DB3135  ')).toBe('#DB3135');
      expect(sanitizeCssColorValue('#881337cc')).toBe('#881337cc');
      expect(sanitizeCssColorValue('rgb(219, 49, 53)')).toBe('rgb(219, 49, 53)');
      expect(sanitizeCssColorValue('rgba(219, 49, 53, 0.85)')).toBe('rgba(219, 49, 53, 0.85)');
      expect(sanitizeCssColorValue('rgb(219 49 53 / 80%)')).toBe('rgb(219 49 53 / 80%)');
      expect(sanitizeCssColorValue('hsl(345, 76%, 30%)')).toBe('hsl(345, 76%, 30%)');
      expect(sanitizeCssColorValue('hsla(345deg 76% 30% / 0.5)')).toBe('hsla(345deg 76% 30% / 0.5)');

      // 空值與非法注入字串一律拒收
      expect(sanitizeCssColorValue('')).toBeUndefined();
      expect(sanitizeCssColorValue('   ')).toBeUndefined();
      expect(sanitizeCssColorValue(null)).toBeUndefined();
      expect(sanitizeCssColorValue(undefined)).toBeUndefined();
      expect(sanitizeCssColorValue('#881337; background: red')).toBeUndefined();
      expect(sanitizeCssColorValue('#fff} body{color:red')).toBeUndefined();
      expect(sanitizeCssColorValue('url(https://evil.example/x.png)')).toBeUndefined();
      expect(sanitizeCssColorValue('expression(alert(1))')).toBeUndefined();
      expect(sanitizeCssColorValue('var(--gm-danger)')).toBeUndefined();
      expect(sanitizeCssColorValue('javascript:alert(1)')).toBeUndefined();
      expect(sanitizeCssColorValue('javascript(1)')).toBeUndefined();
      expect(sanitizeCssColorValue('red')).toBeUndefined();
      expect(sanitizeCssColorValue('not-a-color')).toBeUndefined();
    });

    it('normalizeHexColorInput、hexToHsv 與 hsvToHex 往返轉換精準一致', () => {
      expect(normalizeHexColorInput('#f0a')).toBe('#ff00aa');
      expect(normalizeHexColorInput('F0A')).toBe('#ff00aa');
      expect(normalizeHexColorInput('  #881337  ')).toBe('#881337');
      expect(normalizeHexColorInput('2862F6')).toBe('#2862f6');
      expect(normalizeHexColorInput('')).toBeNull();
      expect(normalizeHexColorInput('#1234')).toBeNull();
      expect(normalizeHexColorInput('not-a-color')).toBeNull();
      expect(normalizeHexColorInput('red; background:url(x)')).toBeNull();

      const samples = [
        '#000000',
        '#ffffff',
        '#ff0000',
        '#00ff00',
        '#0000ff',
        '#ffff00',
        '#00ffff',
        '#ff00ff',
        '#881337',
        ...TEXT_COLOR_OPTIONS.map((o) => o.value),
      ];

      for (const hex of samples) {
        const hsv = hexToHsv(hex);
        expect(hsv.h).toBeGreaterThanOrEqual(0);
        expect(hsv.h).toBeLessThanOrEqual(360);
        expect(hsv.s).toBeGreaterThanOrEqual(0);
        expect(hsv.s).toBeLessThanOrEqual(100);
        expect(hsv.v).toBeGreaterThanOrEqual(0);
        expect(hsv.v).toBeLessThanOrEqual(100);
        expect(hsvToHex(hsv.h, hsv.s, hsv.v)).toBe(hex.toLowerCase());
      }

      // 驗證角度環繞與邊界夾限
      expect(hsvToHex(360, 100, 100)).toBe('#ff0000');
      expect(hsvToHex(-120, 100, 100)).toBe('#0000ff');
      expect(hsvToHex(120, 150, 120)).toBe('#00ff00');
      expect(hsvToHex(240, -10, -20)).toBe('#000000');
    });
  });

  // =========================================================================
  // 2. 文件樣式文字顏色渲染鏈（BlockEditor + BlockItem + DocThumbnailPreview）
  // =========================================================================
  describe('文件樣式文字顏色渲染鏈', () => {
    it('BlockEditor 套用與清除 docTextColor 正確同步 --nraft-doc-text-color 與 class，且拒收惡意注入色值', async () => {
      const savedDocs: Document[] = [];
      const doc = createMockDocument({
        id: 'doc-style-color-1',
        title: '文字顏色測試文件',
        docTextColor: '#881337',
        blocks: [
          createMockBlock({ id: 'b1', type: 'paragraph', content: '測試段落內文' }),
        ],
      });

      const { container, unmount } = mountComponent(
        h(BlockEditor, {
          document: doc,
          allDocs: [doc],
          backlinks: [],
          onSave: (updated) => savedDocs.push(updated),
          onDocLinkClick: vi.fn(),
          onQuickCreateDoc: vi.fn(),
        })
      );
      unmountFn = unmount;
      await waitNextTick(30);

      const editorEl = container.querySelector('.nraft-editor') as HTMLElement;
      expect(editorEl).toBeTruthy();
      expect(editorEl.classList.contains('nraft-editor--custom-text-color')).toBe(true);
      expect(editorEl.style.getPropertyValue('--nraft-doc-text-color').trim()).toBe('#881337');
      expect(normalizeCssColorToHex(editorEl.style.color)).toBe('#881337');

      // 透過右側「樣式 -> 文字顏色 -> 第 12 格展開 -> 重設」清除為 ''
      const styleTabBtn = Array.from(container.querySelectorAll('.nui-inspector-tab-btn')).find(
        (b) => b.textContent?.trim() === '樣式'
      ) as HTMLButtonElement;
      expect(styleTabBtn).toBeTruthy();
      styleTabBtn.click();
      await waitNextTick(20);

      const toggleBtn = container.querySelector('[data-testid="style-text-color-toggle-btn"]') as HTMLButtonElement;
      expect(toggleBtn).toBeTruthy();
      toggleBtn.click();
      await waitNextTick(20);

      const pickerToggle = container.querySelector('[data-testid="style-text-color-picker-toggle"]') as HTMLButtonElement;
      expect(pickerToggle).toBeTruthy();
      pickerToggle.click();
      await waitNextTick(20);

      const resetBtn = container.querySelector('[data-testid="style-text-color-reset-btn"]') as HTMLButtonElement;
      expect(resetBtn).toBeTruthy();
      resetBtn.click();
      await waitNextTick(30);

      expect(editorEl.classList.contains('nraft-editor--custom-text-color')).toBe(false);
      expect(editorEl.style.getPropertyValue('--nraft-doc-text-color').trim()).toBe('');

      // 重新掛載含惡意注入色值之文件：應遭 sanitizeCssColorValue 拒收
      unmount();
      unmountFn = null;

      const maliciousDoc = createMockDocument({
        id: 'doc-style-color-evil',
        title: '惡意色值防護文件',
        docTextColor: '#fff; background: url(javascript:alert(1))',
        blocks: [createMockBlock({ id: 'b-evil', type: 'paragraph', content: '惡意測試' })],
      });

      const { container: evilBox, unmount: unmountEvil } = mountComponent(
        h(BlockEditor, {
          document: maliciousDoc,
          allDocs: [maliciousDoc],
          backlinks: [],
          onSave: vi.fn(),
          onDocLinkClick: vi.fn(),
          onQuickCreateDoc: vi.fn(),
        })
      );
      unmountFn = unmountEvil;
      await waitNextTick(30);

      const evilEditor = evilBox.querySelector('.nraft-editor') as HTMLElement;
      expect(evilEditor).toBeTruthy();
      expect(evilEditor.classList.contains('nraft-editor--custom-text-color')).toBe(false);
      expect(evilEditor.style.getPropertyValue('--nraft-doc-text-color').trim()).toBe('');
      expect(evilEditor.style.color).toBe('');
    });

    it('BlockItem 具合法 block.meta.color 時寫入 --nraft-block-text-color 且不干擾行內局部文字色，並拒絕非法色值', () => {
      const coloredBlock = createMockBlock({
        id: 'blk-colored',
        type: 'paragraph',
        content: '區塊繼承文字與[c:#2563eb]局部藍字[/c]共存',
        meta: { color: '#db3135' },
      });

      const { container, unmount } = mountComponent(
        h(BlockItem, {
          block: coloredBlock,
          index: 0,
          onUpdate: vi.fn(),
          onEnter: vi.fn(),
          onBackspace: vi.fn(),
          onKeyUp: vi.fn(),
          onDocLinkClick: vi.fn(),
          onDrillDown: vi.fn(),
        })
      );
      unmountFn = unmount;

      const blockEl = container.querySelector('.nraft-block-item') as HTMLElement;
      expect(blockEl).toBeTruthy();
      expect(blockEl.style.getPropertyValue('--nraft-block-text-color').trim()).toBe('#db3135');
      expect(normalizeCssColorToHex(blockEl.style.color)).toBe('#db3135');

      const inlineSpan = container.querySelector('span.nraft-inline-color') as HTMLElement;
      expect(inlineSpan).toBeTruthy();
      expect(inlineSpan.textContent).toBe('局部藍字');
      expect(inlineSpan.getAttribute('data-color')).toBe('#2563eb');
      expect(normalizeCssColorToHex(inlineSpan.style.color)).toBe('#2563eb');

      // 惡意 block.meta.color 不應寫入 CSS 變數
      unmount();
      unmountFn = null;

      const evilBlock = createMockBlock({
        id: 'blk-evil-color',
        type: 'paragraph',
        content: '安全檢查',
        meta: { color: 'expression(alert(1))' },
      });

      const { container: evilBox, unmount: unmountEvil } = mountComponent(
        h(BlockItem, {
          block: evilBlock,
          index: 0,
          onUpdate: vi.fn(),
          onEnter: vi.fn(),
          onBackspace: vi.fn(),
          onKeyUp: vi.fn(),
          onDocLinkClick: vi.fn(),
          onDrillDown: vi.fn(),
        })
      );
      unmountFn = unmountEvil;

      const evilEl = evilBox.querySelector('.nraft-block-item') as HTMLElement;
      expect(evilEl.style.getPropertyValue('--nraft-block-text-color').trim()).toBe('');
      expect(evilEl.style.color).toBe('');
    });

    it('三擊全選單一內容區塊（endContainer 落於下一區塊 offset:0）可成功套用行內文字色，真跨多區塊含文字選取仍被攔截', async () => {
      const initialDoc = createMockDocument({
        id: 'doc-triple-click-color',
        title: '三擊全選文字改色驗證',
        blocks: [
          createMockBlock({ id: 'blk-0', type: 'paragraph', content: '第一段完整測試文字' }),
          createMockBlock({ id: 'blk-1', type: 'paragraph', content: '第二段獨立保留文字' }),
        ],
      });

      let latestSavedDoc: Document = initialDoc;
      const { container, unmount } = mountComponent(
        h(BlockEditor, {
          document: initialDoc,
          allDocs: [initialDoc],
          backlinks: [],
          onSave: (updated) => {
            latestSavedDoc = updated;
          },
          onDocLinkClick: vi.fn(),
          onQuickCreateDoc: vi.fn(),
        })
      );
      unmountFn = unmount;
      await waitNextTick(30);

      // 切換右側檢查器至「格式」分頁
      const formatTabBtn = Array.from(container.querySelectorAll('.nui-inspector-tab-btn')).find(
        (btn) => btn.textContent?.trim() === '格式'
      ) as HTMLButtonElement;
      expect(formatTabBtn).toBeTruthy();
      formatTabBtn.click();
      await waitNextTick(20);

      const editable0 = container.querySelector(
        '.nraft-block-row[data-block-index="0"] [contenteditable="true"]'
      ) as HTMLElement;
      const editable1 = container.querySelector(
        '.nraft-block-row[data-block-index="1"] [contenteditable="true"]'
      ) as HTMLElement;
      expect(editable0).toBeTruthy();
      expect(editable1).toBeTruthy();

      const block0Text = editable0.firstChild as Text;
      const block1Text = editable1.firstChild as Text;
      expect(block0Text?.nodeType).toBe(Node.TEXT_NODE);
      expect(block1Text?.nodeType).toBe(Node.TEXT_NODE);

      // 1. 模擬 Chrome/Safari 三擊全選 block 0：start 在 block 0 文字起點、end 溢至 block 1 起點 offset: 0
      const tripleClickRange = document.createRange();
      tripleClickRange.setStart(block0Text, 0);
      tripleClickRange.setEnd(block1Text, 0);
      const sel = window.getSelection()!;
      sel.removeAllRanges();
      sel.addRange(tripleClickRange);
      document.dispatchEvent(new Event('selectionchange'));
      await waitNextTick(20);

      const redSwatch = container.querySelector('.palette-swatch[title="亮紅"]') as HTMLElement;
      const blueSwatch = container.querySelector('.palette-swatch[title="經典藍"]') as HTMLElement;
      expect(redSwatch).toBeTruthy();
      expect(blueSwatch).toBeTruthy();

      redSwatch.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }));
      redSwatch.click();
      await waitNextTick(600);

      expect(latestSavedDoc.blocks[0].content).toBe('[c:#ef4444]第一段完整測試文字[/c]');
      expect(latestSavedDoc.blocks[1].content).toBe('第二段獨立保留文字');
      const block0Spans = editable0.querySelectorAll('span.nraft-inline-color');
      expect(block0Spans.length).toBe(1);
      expect(block0Spans[0].getAttribute('data-color')).toBe('#ef4444');
      expect(block0Spans[0].textContent).toBe('第一段完整測試文字');
      expect(editable1.querySelectorAll('span.nraft-inline-color').length).toBe(0);

      // 2. 模擬真正跨多區塊含文字選取（從 block 0 文字起點跨越至 block 1 前 4 字）：必須攔截不得誤染
      const block0CurText = editable0.querySelector('span.nraft-inline-color')?.firstChild || editable0.firstChild!;
      const block1CurText = editable1.firstChild!;
      const multiBlockRange = document.createRange();
      multiBlockRange.setStart(block0CurText, 0);
      multiBlockRange.setEnd(block1CurText, 4);
      sel.removeAllRanges();
      sel.addRange(multiBlockRange);
      document.dispatchEvent(new Event('selectionchange'));
      await waitNextTick(20);

      blueSwatch.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }));
      blueSwatch.click();
      await waitNextTick(600);

      // 兩個區塊都不應被改為藍色 #2563eb
      expect(latestSavedDoc.blocks[0].content).toBe('[c:#ef4444]第一段完整測試文字[/c]');
      expect(latestSavedDoc.blocks[1].content).toBe('第二段獨立保留文字');
      expect(editable0.querySelector('span.nraft-inline-color[data-color="#2563eb"]')).toBeNull();
      expect(editable1.querySelector('span.nraft-inline-color')).toBeNull();
    });

    it('DocThumbnailPreview 輸出合法 --nraft-doc-text-color 並攔截惡意色值', () => {
      const fullDoc = createMockDocument({
        id: 'doc-thumb-1',
        title: '縮圖預覽文件',
        docTextColor: '#881337',
        blocks: [createMockBlock({ id: 'tb1', type: 'paragraph', content: '縮圖內容預覽' })],
      });
      const summary: DocSummary = {
        id: fullDoc.id,
        title: fullDoc.title,
        docTextColor: fullDoc.docTextColor,
        updatedAt: fullDoc.updatedAt,
      };

      const { container, unmount } = mountComponent(
        h(DocThumbnailPreview, {
          doc: summary,
          fullDoc,
          docPreviews: {},
          docMeta: { [summary.id]: summary },
        })
      );
      unmountFn = unmount;

      const sheet = container.querySelector('.mini-doc-sheet') as HTMLElement;
      expect(sheet).toBeTruthy();
      expect(sheet.style.getPropertyValue('--nraft-doc-text-color').trim()).toBe('#881337');
      expect(normalizeCssColorToHex(sheet.style.color)).toBe('#881337');

      // 惡意色值應被拒收
      unmount();
      unmountFn = null;

      const evilSummary: DocSummary = {
        ...summary,
        id: 'doc-thumb-evil',
        docTextColor: 'var(--gm-danger)',
      };
      const evilFullDoc = createMockDocument({
        ...fullDoc,
        id: 'doc-thumb-evil',
        docTextColor: 'var(--gm-danger)',
      });
      const { container: evilBox, unmount: unmountEvil } = mountComponent(
        h(DocThumbnailPreview, {
          doc: evilSummary,
          fullDoc: evilFullDoc,
          docPreviews: {},
          docMeta: { [evilSummary.id]: evilSummary },
        })
      );
      unmountFn = unmountEvil;

      const evilSheet = evilBox.querySelector('.mini-doc-sheet') as HTMLElement;
      expect(evilSheet).toBeTruthy();
      expect(evilSheet.style.getPropertyValue('--nraft-doc-text-color').trim()).toBe('');
      expect(evilSheet.style.color).toBe('');
    });
  });

  // =========================================================================
  // 3. 右側「樣式 → 文字顏色」2×6 色盤與可展開彩虹檢色器
  // =========================================================================
  describe('右側「樣式 → 文字顏色」2×6 色盤與可展開彩虹檢色器', () => {
    const EXPECTED_PRESET_HEXES = [
      '#3b3e3f',
      '#687485',
      '#9fa4a8',
      '#0200f5',
      '#2862f6',
      '#53b7e0',
      '#5bc78b',
      '#b325f6',
      '#db3135',
      '#ef9737',
      '#7e5019',
    ];

    it('展開文字顏色後渲染精準 11 預設色票 + 第 12 格彩虹鈕，點選預設色即時套用且保持面板展開', async () => {
      const doc = createMockDocument({ id: 'doc-insp-1', title: '樣式檢查器測試' });
      const onApplyDocStyle = vi.fn();

      const { container, unmount } = mountComponent(
        h(InspectorPanel, {
          activeTab: 'style',
          onTabChange: vi.fn(),
          document: doc,
          onInsertItem: vi.fn(),
          onApplyFormat: vi.fn(),
          onApplyDocStyle,
        })
      );
      unmountFn = unmount;
      await waitNextTick(20);

      // 初始狀態應收合
      expect(container.querySelector('[data-testid="style-text-color-panel"]')).toBeNull();
      const toggleBtn = container.querySelector('[data-testid="style-text-color-toggle-btn"]') as HTMLButtonElement;
      expect(toggleBtn).toBeTruthy();
      expect(toggleBtn.getAttribute('aria-expanded')).toBe('false');

      // 點擊展開
      toggleBtn.click();
      await waitNextTick(20);
      expect(toggleBtn.getAttribute('aria-expanded')).toBe('true');

      const panel = container.querySelector('[data-testid="style-text-color-panel"]') as HTMLElement;
      expect(panel).toBeTruthy();

      const swatches = Array.from(panel.querySelectorAll('.nui-style-text-swatch')) as HTMLButtonElement[];
      expect(swatches.length).toBe(11);
      expect(swatches.map((el) => el.getAttribute('data-color'))).toEqual(EXPECTED_PRESET_HEXES);

      const pickerToggle = panel.querySelector('[data-testid="style-text-color-picker-toggle"]') as HTMLButtonElement;
      expect(pickerToggle).toBeTruthy();
      expect(pickerToggle.getAttribute('aria-expanded')).toBe('false');
      expect(pickerToggle.classList.contains('is-open')).toBe(false);

      // 2×6 網格共 12 個子元素（11 色票 + 第 12 格彩虹切換鈕）
      const gridButtons = panel.querySelectorAll('.nui-style-text-palette-grid > button');
      expect(gridButtons.length).toBe(12);
      expect(gridButtons[11]).toBe(pickerToggle);

      // 點擊鮮紅 (#db3135)：立即呼叫 onApplyDocStyle 且面板維持展開不收合
      const crimsonSwatch = panel.querySelector('[data-testid="style-text-swatch-db3135"]') as HTMLButtonElement;
      expect(crimsonSwatch).toBeTruthy();
      crimsonSwatch.click();
      await waitNextTick(20);

      expect(onApplyDocStyle).toHaveBeenCalledTimes(1);
      expect(onApplyDocStyle).toHaveBeenCalledWith({ docTextColor: '#db3135' });
      expect(container.querySelector('[data-testid="style-text-color-panel"]')).not.toBeNull();
    });

    it('第 12 格完整控制自訂檢色器展開/收合、SV 畫布點擊與鍵盤、360° Hue 滑桿、HEX 輸入驗證與重設、以及收合外層同步收合', async () => {
      const doc = createMockDocument({ id: 'doc-insp-picker', title: '自訂檢色器測試' });
      const onApplyDocStyle = vi.fn();

      const { container, unmount } = mountComponent(
        h(InspectorPanel, {
          activeTab: 'style',
          onTabChange: vi.fn(),
          document: doc,
          onInsertItem: vi.fn(),
          onApplyFormat: vi.fn(),
          onApplyDocStyle,
        })
      );
      unmountFn = unmount;
      await waitNextTick(20);

      const outerToggleBtn = container.querySelector('[data-testid="style-text-color-toggle-btn"]') as HTMLButtonElement;
      outerToggleBtn.click();
      await waitNextTick(20);

      const pickerToggle = container.querySelector(
        '[data-testid="style-text-color-picker-toggle"]'
      ) as HTMLButtonElement;
      expect(pickerToggle.getAttribute('aria-expanded')).toBe('false');
      expect(pickerToggle.classList.contains('is-open')).toBe(false);
      expect(container.querySelector('[data-testid="style-text-color-custom-picker"]')).toBeNull();

      // 1. 展開與收合第 12 格
      pickerToggle.click();
      await waitNextTick(20);
      expect(pickerToggle.getAttribute('aria-expanded')).toBe('true');
      expect(pickerToggle.classList.contains('is-open')).toBe(true);
      expect(container.querySelector('[data-testid="style-text-color-custom-picker"]')).not.toBeNull();

      pickerToggle.click();
      await waitNextTick(20);
      expect(pickerToggle.getAttribute('aria-expanded')).toBe('false');
      expect(pickerToggle.classList.contains('is-open')).toBe(false);
      expect(container.querySelector('[data-testid="style-text-color-custom-picker"]')).toBeNull();

      // 再次展開進行詳細互動測試
      pickerToggle.click();
      await waitNextTick(20);

      // 2. 2D SV 畫布點擊與鍵盤方向鍵調整
      const svPad = container.querySelector('[data-testid="style-text-color-sv-pad"]') as HTMLElement;
      expect(svPad).toBeTruthy();
      vi.spyOn(svPad, 'getBoundingClientRect').mockReturnValue({
        left: 0,
        top: 0,
        width: 200,
        height: 100,
        right: 200,
        bottom: 100,
        x: 0,
        y: 0,
        toJSON: () => ({}),
      } as DOMRect);

      // 先將色相設為 0°（純紅）以利精準斷言 SV 座標轉換
      const hueSlider = container.querySelector('[data-testid="style-text-color-hue-slider"]') as HTMLInputElement;
      expect(hueSlider).toBeTruthy();
      setInputValueAndEmit(hueSlider, '0', 'input');
      await waitNextTick(15);
      onApplyDocStyle.mockClear();

      // 點擊 (x=150 -> S=75%, y=25 -> V=75%)，H=0, S=75, V=75 -> hsvToHex(0, 75, 75)
      svPad.dispatchEvent(new MouseEvent('click', { bubbles: true, clientX: 150, clientY: 25 }));
      await waitNextTick(15);
      const expectedAfterClick = hsvToHex(0, 75, 75);
      expect(onApplyDocStyle).toHaveBeenCalledWith({ docTextColor: expectedAfterClick });

      // 鍵盤方向鍵微調：Shift+ArrowRight (S: 75 -> 85)，接著 ArrowDown (V: 75 -> 73)
      onApplyDocStyle.mockClear();
      svPad.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', shiftKey: true, bubbles: true, cancelable: true }));
      await waitNextTick(15);
      expect(onApplyDocStyle).toHaveBeenLastCalledWith({ docTextColor: hsvToHex(0, 85, 75) });

      svPad.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true, cancelable: true }));
      await waitNextTick(15);
      expect(onApplyDocStyle).toHaveBeenLastCalledWith({ docTextColor: hsvToHex(0, 85, 73) });

      // 3. 360° Hue 滑桿調整（H -> 210°）
      onApplyDocStyle.mockClear();
      setInputValueAndEmit(hueSlider, '210', 'input');
      await waitNextTick(15);
      expect(onApplyDocStyle).toHaveBeenCalledWith({ docTextColor: hsvToHex(210, 85, 73) });

      // 4. HEX 輸入 6 碼 (#881337) 即時套用，且後續 blur 不重複觸發
      const hexInput = container.querySelector('[data-testid="style-text-color-hex-input"]') as HTMLInputElement;
      expect(hexInput).toBeTruthy();
      onApplyDocStyle.mockClear();
      hexInput.dispatchEvent(new FocusEvent('focus'));
      setInputValueAndEmit(hexInput, '#881337', 'input');
      await waitNextTick(15);
      expect(onApplyDocStyle).toHaveBeenCalledTimes(1);
      expect(onApplyDocStyle).toHaveBeenCalledWith({ docTextColor: '#881337' });
      expect(container.querySelector('[data-testid="style-text-color-hex-error"]')).toBeNull();

      hexInput.dispatchEvent(new FocusEvent('blur'));
      await waitNextTick(15);
      expect(onApplyDocStyle).toHaveBeenCalledTimes(1);

      // 5. HEX 輸入 3 碼 (#f0a) 按 Enter 展開為 #ff00aa 套用；另測 3 碼 Blur 展開
      onApplyDocStyle.mockClear();
      hexInput.dispatchEvent(new FocusEvent('focus'));
      setInputValueAndEmit(hexInput, '#f0a', 'input');
      await waitNextTick(15);
      expect(onApplyDocStyle).not.toHaveBeenCalled();

      hexInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
      await waitNextTick(15);
      expect(onApplyDocStyle).toHaveBeenCalledTimes(1);
      expect(onApplyDocStyle).toHaveBeenCalledWith({ docTextColor: '#ff00aa' });
      expect(hexInput.value).toBe('#ff00aa');

      onApplyDocStyle.mockClear();
      hexInput.dispatchEvent(new FocusEvent('focus'));
      setInputValueAndEmit(hexInput, '0af', 'input');
      await waitNextTick(15);
      expect(onApplyDocStyle).not.toHaveBeenCalled();
      hexInput.dispatchEvent(new FocusEvent('blur'));
      await waitNextTick(15);
      expect(onApplyDocStyle).toHaveBeenCalledTimes(1);
      expect(onApplyDocStyle).toHaveBeenCalledWith({ docTextColor: '#00aaff' });
      expect(hexInput.value).toBe('#00aaff');

      // 6. 非法 HEX（not-a-color 與 CSS 注入 red; background:url(x)）顯示錯誤且絕不呼叫 onApplyDocStyle
      for (const invalidVal of ['not-a-color', 'red; background:url(x)']) {
        onApplyDocStyle.mockClear();
        hexInput.dispatchEvent(new FocusEvent('focus'));
        setInputValueAndEmit(hexInput, invalidVal, 'input');
        await waitNextTick(10);
        hexInput.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
        await waitNextTick(15);

        expect(onApplyDocStyle).not.toHaveBeenCalled();
        const errEl = container.querySelector('[data-testid="style-text-color-hex-error"]') as HTMLElement;
        expect(errEl).toBeTruthy();
        expect(hexInput.getAttribute('aria-invalid')).toBe('true');
      }

      // 7. 點擊重設鈕呼叫 onApplyDocStyle({ docTextColor: '' })
      onApplyDocStyle.mockClear();
      const resetBtn = container.querySelector('[data-testid="style-text-color-reset-btn"]') as HTMLButtonElement;
      expect(resetBtn).toBeTruthy();
      resetBtn.click();
      await waitNextTick(15);
      expect(onApplyDocStyle).toHaveBeenCalledTimes(1);
      expect(onApplyDocStyle).toHaveBeenCalledWith({ docTextColor: '' });
      expect(container.querySelector('[data-testid="style-text-color-hex-error"]')).toBeNull();

      // 8. 點擊文字顏色行右側 ✕ 收合時同步收合自訂檢色器
      expect(outerToggleBtn.textContent?.trim()).toBe('✕');
      outerToggleBtn.click();
      await waitNextTick(20);
      expect(container.querySelector('[data-testid="style-text-color-panel"]')).toBeNull();
      expect(container.querySelector('[data-testid="style-text-color-custom-picker"]')).toBeNull();

      // 再次展開外層，確認自訂檢色器維持已收合狀態
      outerToggleBtn.click();
      await waitNextTick(20);
      expect(container.querySelector('[data-testid="style-text-color-panel"]')).not.toBeNull();
      expect(container.querySelector('[data-testid="style-text-color-custom-picker"]')).toBeNull();
      const reopenedPickerToggle = container.querySelector(
        '[data-testid="style-text-color-picker-toggle"]'
      ) as HTMLButtonElement;
      expect(reopenedPickerToggle.getAttribute('aria-expanded')).toBe('false');
      expect(reopenedPickerToggle.classList.contains('is-open')).toBe(false);
    });

    it('InspectorPanel 獨立接收惡意 doc.docTextColor 時由 sanitizeCssColorValue 深度防護，不寫入惡意 inline style', async () => {
      const evilDoc = createMockDocument({
        id: 'doc-insp-evil-color',
        title: '惡意色值檢查器防護',
        docTextColor: 'red; background:url(javascript:alert(1))',
      });

      const { container, unmount } = mountComponent(
        h(InspectorPanel, {
          activeTab: 'style',
          onTabChange: vi.fn(),
          document: evilDoc,
          onInsertItem: vi.fn(),
          onApplyFormat: vi.fn(),
          onApplyDocStyle: vi.fn(),
        })
      );
      unmountFn = unmount;
      await waitNextTick(20);

      const mockup = container.querySelector('.paper-card-mockup') as HTMLElement;
      expect(mockup).toBeTruthy();
      expect(normalizeCssColorToHex(mockup.style.color)).toBe('#18181b');

      const indicator = container.querySelector('.nui-text-color-row .color-indicator-swatch') as HTMLElement;
      expect(indicator).toBeTruthy();
      expect(indicator.getAttribute('title')).toContain('主題預設');
      expect(indicator.getAttribute('style') || '').not.toContain('javascript');
    });
  });
});
