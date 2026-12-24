import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import * as fs from 'node:fs';
import * as path from 'node:path';
import {
  DEFAULT_LEFT_SIDEBAR_WIDTH,
  DESKTOP_SIDEBAR_RAIL_WIDTH,
  DEFAULT_ACCENT_COLOR,
  appTheme,
  appAccentColor,
  applyThemeAndAccent,
  mapAccentColorToName,
} from '../../src/state/ui';

const INDEX_HTML_PATH = path.resolve(__dirname, '../../index.html');
const THEME_INIT_SCRIPT_PATH = path.resolve(__dirname, '../../public/theme-init.js');

function mockMatchMedia(matchesDark: boolean) {
  Object.defineProperty(window, 'matchMedia', {
    writable: true,
    configurable: true,
    value: vi.fn().mockImplementation((query: string) => ({
      matches: query.includes('prefers-color-scheme: dark') ? matchesDark : false,
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    })),
  });
}

function resetDomThemeState() {
  const root = document.documentElement;
  root.className = '';
  root.removeAttribute('data-theme');
  root.removeAttribute('data-resolved-theme');
  root.removeAttribute('data-accent');
  root.style.colorScheme = '';
  root.style.backgroundColor = '';
  [
    '--nui-accent',
    '--nui-accent-color',
    '--accent-color',
    '--gm-primary',
    '--gm-primary-container',
    '--gm-on-primary-container',
  ].forEach((prop) => root.style.removeProperty(prop));
  document.body.className = '';
  document.body.style.backgroundColor = '';
  document.head
    .querySelectorAll(
      'meta[name="color-scheme"], meta[name="theme-color"], meta[name="apple-mobile-web-app-status-bar-style"]'
    )
    .forEach((el) => el.remove());
}

describe('Gemini Phase 1: FOUC 防護、字體載入與 Theme/Accent 狀態管理', () => {
  const originalMatchMedia = window.matchMedia;

  beforeEach(() => {
    localStorage.clear();
    resetDomThemeState();
    appTheme.value = 'light';
    appAccentColor.value = DEFAULT_ACCENT_COLOR;
  });

  afterEach(() => {
    localStorage.clear();
    resetDomThemeState();
    Object.defineProperty(window, 'matchMedia', {
      writable: true,
      configurable: true,
      value: originalMatchMedia,
    });
    vi.restoreAllMocks();
  });

  it('index.html 包含嚴格 CSP 相容外部同步 FOUC 腳本、非阻塞字體設定與完整 SEO / ARD / JSON-LD 標記', () => {
    const html = fs.readFileSync(INDEX_HTML_PATH, 'utf-8');
    const headMatch = html.match(/<head>([\s\S]*?)<\/head>/i);
    expect(headMatch).not.toBeNull();
    const headContent = headMatch![1];

    // 1. <meta name="color-scheme" content="only light">（防行動瀏覽器 Auto Dark Mode 反轉）與外殼/狀態列 meta
    expect(headContent).toMatch(/<meta\s+name="color-scheme"\s+content="only light"\s*\/?>/i);
    expect(headContent).toMatch(/<meta\s+name="theme-color"\s+content="#F0F4F9"\s*\/?>/i);
    expect(headContent).toMatch(
      /<meta\s+name="apple-mobile-web-app-status-bar-style"\s+content="default"\s*\/?>/i
    );

    // 2. 透過外部同步 <script src="/theme-init.js"></script> 載入（相容無 'unsafe-inline' 嚴格 CSP，不可含 defer/async/type="module"）
    expect(headContent).toMatch(/<script\s+src="\/theme-init\.js"\s*><\/script>/i);
    const executableInlineScriptMatch = headContent.match(
      /<script(?![^>]*(?:src=|type="application\/ld\+json"|type="module"|defer))[^>]*>([\s\S]*?)<\/script>/i
    );
    expect(executableInlineScriptMatch).toBeNull();

    const foucScript = fs.readFileSync(THEME_INIT_SCRIPT_PATH, 'utf-8');
    expect(foucScript).toContain("localStorage.getItem('nraft_theme')");
    expect(foucScript).toContain('data-resolved-theme');
    expect(foucScript).toContain('color-scheme');
    expect(foucScript).toContain('only light');
    expect(foucScript).toContain('colorScheme');
    expect(foucScript).toContain('backgroundColor');
    expect(foucScript).toContain('apple-mobile-web-app-status-bar-style');
    expect(foucScript).toContain('try');
    expect(foucScript).toContain('catch');

    // 3. 不再引入阻塞首屏渲染的外部 fonts.googleapis.com stylesheet，並具備完整 SEO / ARD / AI Catalog / JSON-LD 規格
    expect(headContent).not.toContain('fonts.googleapis.com/css2');
    expect(headContent).toMatch(/<meta[\s\S]*?name="description"[\s\S]*?content="[^"]+"/i);
    expect(headContent).toMatch(/<link\s+rel="ard"\s+href="\/\.well-known\/ard\.json"\s*\/?>/i);
    expect(headContent).toMatch(/<link\s+rel="ai-catalog"\s+href="\/\.well-known\/ai-catalog\.json"\s*\/?>/i);
    expect(headContent).toMatch(/<script\s+type="application\/ld\+json">[\s\S]*?"SoftwareApplication"[\s\S]*?<\/script>/i);
  });

  it('public/theme-init.js 同步 FOUC 腳本實際執行時，在深色/系統/預設模式下均與 ui.ts 狀態一致', () => {
    const html = fs.readFileSync(INDEX_HTML_PATH, 'utf-8');
    const headContent = html.match(/<head>([\s\S]*?)<\/head>/i)![1];
    expect(headContent).toMatch(/<script\s+src="\/theme-init\.js"\s*><\/script>/i);
    const foucScript = fs.readFileSync(THEME_INIT_SCRIPT_PATH, 'utf-8');

    const runFoucScript = () => {
      const meta = document.createElement('meta');
      meta.setAttribute('name', 'color-scheme');
      meta.setAttribute('content', 'only light');
      document.head.appendChild(meta);
      const themeColorMeta = document.createElement('meta');
      themeColorMeta.setAttribute('name', 'theme-color');
      themeColorMeta.setAttribute('content', '#F0F4F9');
      document.head.appendChild(themeColorMeta);
      const appleStatusBarMeta = document.createElement('meta');
      appleStatusBarMeta.setAttribute('name', 'apple-mobile-web-app-status-bar-style');
      appleStatusBarMeta.setAttribute('content', 'default');
      document.head.appendChild(appleStatusBarMeta);
      // 執行 index.html 同步腳本本文
      new Function(foucScript)();
      return { meta, themeColorMeta, appleStatusBarMeta };
    };

    // 1. 無儲存值：與 ui.ts 預設 light 100% 一致，顯式鎖定 only light 與淺色外殼底色 #F0F4F9
    localStorage.clear();
    let metas = runFoucScript();
    expect(document.documentElement.getAttribute('data-theme')).toBe('light');
    expect(document.documentElement.getAttribute('data-resolved-theme')).toBe('light');
    expect(document.documentElement.style.colorScheme).toBe('only light');
    expect(document.documentElement.style.backgroundColor).toBe('#F0F4F9');
    expect(document.body.style.backgroundColor).toBe('#F0F4F9');
    expect(document.documentElement.classList.contains('light-theme')).toBe(true);
    expect(document.documentElement.classList.contains('dark-theme')).toBe(false);
    expect(metas.meta.getAttribute('content')).toBe('only light');
    expect(metas.themeColorMeta.getAttribute('content')).toBe('#F0F4F9');
    expect(metas.appleStatusBarMeta.getAttribute('content')).toBe('default');

    // 2. 儲存 dark：首繪前即套用 dark-theme、color-scheme=dark 與深色外殼底色 #1E1F20
    resetDomThemeState();
    localStorage.setItem('nraft_theme', 'dark');
    metas = runFoucScript();
    expect(document.documentElement.getAttribute('data-theme')).toBe('dark');
    expect(document.documentElement.getAttribute('data-resolved-theme')).toBe('dark');
    expect(document.documentElement.style.colorScheme).toBe('dark');
    expect(document.documentElement.style.backgroundColor).toBe('#1E1F20');
    expect(document.body.style.backgroundColor).toBe('#1E1F20');
    expect(document.documentElement.classList.contains('dark-theme')).toBe(true);
    expect(metas.meta.getAttribute('content')).toBe('dark');
    expect(metas.themeColorMeta.getAttribute('content')).toBe('#1E1F20');
    expect(metas.appleStatusBarMeta.getAttribute('content')).toBe('black-translucent');

    // 3. 儲存 system 且系統為深色：meta 維持 light dark，resolved 為 dark，底色為 #1E1F20
    resetDomThemeState();
    mockMatchMedia(true);
    localStorage.setItem('nraft_theme', 'system');
    metas = runFoucScript();
    expect(document.documentElement.getAttribute('data-theme')).toBe('system');
    expect(document.documentElement.getAttribute('data-resolved-theme')).toBe('dark');
    expect(document.documentElement.style.colorScheme).toBe('dark');
    expect(document.documentElement.style.backgroundColor).toBe('#1E1F20');
    expect(document.body.style.backgroundColor).toBe('#1E1F20');
    expect(metas.meta.getAttribute('content')).toBe('light dark');
    expect(metas.themeColorMeta.getAttribute('content')).toBe('#1E1F20');
    expect(metas.appleStatusBarMeta.getAttribute('content')).toBe('black-translucent');

    // 4. 儲存 system 且系統為淺色：meta 維持 light dark，resolved 為 light，root.style.colorScheme 為 only light 且底色為 #F0F4F9
    resetDomThemeState();
    mockMatchMedia(false);
    localStorage.setItem('nraft_theme', 'system');
    metas = runFoucScript();
    expect(document.documentElement.getAttribute('data-theme')).toBe('system');
    expect(document.documentElement.getAttribute('data-resolved-theme')).toBe('light');
    expect(document.documentElement.style.colorScheme).toBe('only light');
    expect(document.documentElement.style.backgroundColor).toBe('#F0F4F9');
    expect(document.body.style.backgroundColor).toBe('#F0F4F9');
    expect(metas.meta.getAttribute('content')).toBe('light dark');
    expect(metas.themeColorMeta.getAttribute('content')).toBe('#F0F4F9');
    expect(metas.appleStatusBarMeta.getAttribute('content')).toBe('default');
  });

  it('state/ui.ts 匯出 DESKTOP_SIDEBAR_RAIL_WIDTH = 68（保留 280 預設寬度）與新預設強調色 #0b57d0', async () => {
    expect(DESKTOP_SIDEBAR_RAIL_WIDTH).toBe(68);
    expect(DEFAULT_LEFT_SIDEBAR_WIDTH).toBe(280);
    expect(DEFAULT_ACCENT_COLOR).toBe('#0b57d0');
    expect(mapAccentColorToName('#0b57d0')).toBe('blue');

    // 驗證新用戶（無 localStorage 紀錄）初始強調色為 #0b57d0
    vi.resetModules();
    localStorage.clear();
    const freshUiNewUser = await import('../../src/state/ui');
    expect(freshUiNewUser.appAccentColor.value).toBe('#0b57d0');
    expect(freshUiNewUser.appTheme.value).toBe('light');

    // 驗證已存 localStorage['nraft_accent'] 的舊用戶偏好完整保留
    vi.resetModules();
    localStorage.clear();
    localStorage.setItem('nraft_accent', '#e11d48');
    const freshUiLegacyKey = await import('../../src/state/ui');
    expect(freshUiLegacyKey.appAccentColor.value).toBe('#e11d48');

    // 驗證已存 localStorage['nraft_accent_color'] 的舊用戶偏好完整保留
    vi.resetModules();
    localStorage.clear();
    localStorage.setItem('nraft_accent_color', '#10b981');
    const freshUiColorKey = await import('../../src/state/ui');
    expect(freshUiColorKey.appAccentColor.value).toBe('#10b981');

    // 驗證已存非法強調色時，初始 appAccentColor 安全回退至 DEFAULT_ACCENT_COLOR
    vi.resetModules();
    localStorage.clear();
    localStorage.setItem('nraft_accent_color', 'red; background: url(javascript:alert(1))');
    const freshUiInvalidAccent = await import('../../src/state/ui');
    expect(freshUiInvalidAccent.appAccentColor.value).toBe(DEFAULT_ACCENT_COLOR);
  });

  it('mapAccentColorToName 完整辨識 6 組新舊強調色碼', () => {
    expect(mapAccentColorToName('#0b57d0')).toBe('blue');
    expect(mapAccentColorToName('#2080f0')).toBe('blue');
    expect(mapAccentColorToName('#2e6de9')).toBe('blue');
    expect(mapAccentColorToName('#71b2ff')).toBe('blue');
    expect(mapAccentColorToName('#a8c7fa')).toBe('blue');

    expect(mapAccentColorToName('#2eb88a')).toBe('green');
    expect(mapAccentColorToName('#10b981')).toBe('green');
    expect(mapAccentColorToName('#146c2e')).toBe('green');

    expect(mapAccentColorToName('#e11d48')).toBe('pink');
    expect(mapAccentColorToName('#b3265a')).toBe('pink');

    expect(mapAccentColorToName('#8b5cf6')).toBe('purple');
    expect(mapAccentColorToName('#6750a4')).toBe('purple');

    expect(mapAccentColorToName('#f59e0b')).toBe('yellow');
    expect(mapAccentColorToName('#945700')).toBe('yellow');

    expect(mapAccentColorToName('#71717a')).toBe('gray');
    expect(mapAccentColorToName('#444746')).toBe('gray');

    // 非預設自訂色回傳 null
    expect(mapAccentColorToName('#ff6600')).toBeNull();
  });

  it('applyThemeAndAccent("dark", "#0b57d0") 清除 inline accent 覆寫，不再壓死深色 CSS 規則', () => {
    // 先故意套用自訂色與預留容器變數，確保切回預設色時全部清乾淨
    applyThemeAndAccent('light', '#ff6600');
    document.documentElement.style.setProperty('--gm-primary-container', '#ffe0cc');
    document.documentElement.style.setProperty('--gm-on-primary-container', '#3d1900');

    applyThemeAndAccent('dark', '#0b57d0');
    const root = document.documentElement;
    expect(root.getAttribute('data-theme')).toBe('dark');
    expect(root.getAttribute('data-resolved-theme')).toBe('dark');
    expect(root.getAttribute('data-accent')).toBe('blue');
    expect(root.style.colorScheme).toBe('dark');
    expect(root.style.backgroundColor).toBe('#1E1F20');
    expect(document.body.style.backgroundColor).toBe('#1E1F20');
    expect(root.classList.contains('dark-theme')).toBe(true);
    expect(root.classList.contains('light-theme')).toBe(false);
    expect(document.querySelector('meta[name="color-scheme"]')?.getAttribute('content')).toBe('dark');
    expect(document.querySelector('meta[name="theme-color"]')?.getAttribute('content')).toBe('#1E1F20');
    expect(
      document.querySelector('meta[name="apple-mobile-web-app-status-bar-style"]')?.getAttribute('content')
    ).toBe('black-translucent');

    expect(root.style.getPropertyValue('--nui-accent')).toBe('');
    expect(root.style.getPropertyValue('--nui-accent-color')).toBe('');
    expect(root.style.getPropertyValue('--accent-color')).toBe('');
    expect(root.style.getPropertyValue('--gm-primary')).toBe('');
    expect(root.style.getPropertyValue('--gm-primary-container')).toBe('');
    expect(root.style.getPropertyValue('--gm-on-primary-container')).toBe('');
  });

  it('applyThemeAndAccent("light", "#ff6600") 寫入 data-accent="custom" 與 inline 變數，並攔截非法注入字串', () => {
    applyThemeAndAccent('light', '#ff6600');
    const root = document.documentElement;
    expect(root.getAttribute('data-theme')).toBe('light');
    expect(root.getAttribute('data-resolved-theme')).toBe('light');
    expect(root.getAttribute('data-accent')).toBe('custom');
    expect(root.style.colorScheme).toBe('only light');
    expect(root.style.backgroundColor).toBe('#F0F4F9');
    expect(document.body.style.backgroundColor).toBe('#F0F4F9');
    expect(document.querySelector('meta[name="color-scheme"]')?.getAttribute('content')).toBe('only light');
    expect(document.querySelector('meta[name="theme-color"]')?.getAttribute('content')).toBe('#F0F4F9');
    expect(
      document.querySelector('meta[name="apple-mobile-web-app-status-bar-style"]')?.getAttribute('content')
    ).toBe('default');
    expect(root.style.getPropertyValue('--gm-primary')).toBe('#ff6600');
    expect(root.style.getPropertyValue('--nui-accent')).toBe('#ff6600');
    expect(root.style.getPropertyValue('--nui-accent-color')).toBe('#ff6600');
    expect(root.style.getPropertyValue('--accent-color')).toBe('#ff6600');

    // 安全驗證：拒絕非 hex 注入字串並安全降級為 blue
    applyThemeAndAccent('light', '#ff6600; background: url(javascript:alert(1))');
    expect(root.getAttribute('data-accent')).toBe('blue');
    expect(root.style.getPropertyValue('--gm-primary')).toBe('');
    expect(root.style.getPropertyValue('--nui-accent')).toBe('');
  });

  it('system 模式下 <meta name="color-scheme"> 設為 "light dark" 且依系統偏好正確解析 data-resolved-theme 與雙主題外殼底色', () => {
    mockMatchMedia(true);
    applyThemeAndAccent('system', '#0b57d0');
    expect(document.documentElement.getAttribute('data-theme')).toBe('system');
    expect(document.documentElement.getAttribute('data-resolved-theme')).toBe('dark');
    expect(document.documentElement.style.colorScheme).toBe('dark');
    expect(document.documentElement.style.backgroundColor).toBe('#1E1F20');
    expect(document.body.style.backgroundColor).toBe('#1E1F20');
    expect(document.querySelector('meta[name="color-scheme"]')?.getAttribute('content')).toBe('light dark');
    expect(
      document.querySelector('meta[name="apple-mobile-web-app-status-bar-style"]')?.getAttribute('content')
    ).toBe('black-translucent');

    mockMatchMedia(false);
    applyThemeAndAccent('system', '#0b57d0');
    expect(document.documentElement.getAttribute('data-resolved-theme')).toBe('light');
    expect(document.documentElement.style.colorScheme).toBe('only light');
    expect(document.documentElement.style.backgroundColor).toBe('#F0F4F9');
    expect(document.body.style.backgroundColor).toBe('#F0F4F9');
    expect(document.querySelector('meta[name="color-scheme"]')?.getAttribute('content')).toBe('light dark');
    expect(
      document.querySelector('meta[name="apple-mobile-web-app-status-bar-style"]')?.getAttribute('content')
    ).toBe('default');
  });

  it('跨分頁 storage 事件同步 nraft_theme 與 nraft_accent / nraft_accent_color', async () => {
    vi.resetModules();
    const uiMod = await import('../../src/state/ui');

    window.dispatchEvent(
      new StorageEvent('storage', {
        key: 'nraft_theme',
        newValue: 'dark',
      })
    );
    expect(uiMod.appTheme.value).toBe('dark');
    expect(document.documentElement.getAttribute('data-resolved-theme')).toBe('dark');

    window.dispatchEvent(
      new StorageEvent('storage', {
        key: 'nraft_accent',
        newValue: '#e11d48',
      })
    );
    expect(uiMod.appAccentColor.value).toBe('#e11d48');
    expect(document.documentElement.getAttribute('data-accent')).toBe('pink');

    window.dispatchEvent(
      new StorageEvent('storage', {
        key: 'nraft_accent_color',
        newValue: '#ff6600',
      })
    );
    expect(uiMod.appAccentColor.value).toBe('#ff6600');
    expect(document.documentElement.getAttribute('data-accent')).toBe('custom');
    expect(document.documentElement.style.getPropertyValue('--gm-primary')).toBe('#ff6600');

    // 非法值經 storage 事件寫入時，Signal 與 DOM 同步安全回退至 DEFAULT_ACCENT_COLOR (blue)
    window.dispatchEvent(
      new StorageEvent('storage', {
        key: 'nraft_accent_color',
        newValue: '#ff6600; background: url(javascript:alert(1))',
      })
    );
    expect(uiMod.appAccentColor.value).toBe(DEFAULT_ACCENT_COLOR);
    expect(document.documentElement.getAttribute('data-accent')).toBe('blue');
    expect(document.documentElement.style.getPropertyValue('--gm-primary')).toBe('');
  });
});
