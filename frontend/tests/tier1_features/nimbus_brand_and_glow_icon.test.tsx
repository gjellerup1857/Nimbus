import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import { h, render } from 'preact';
import fs from 'node:fs';
import path from 'node:path';
import {
  GlowIcon,
  GeminiSparkleIcon,
  LineIcon,
  LINE_ICON_MAP,
} from '../../src/components/Common/LineIcons';
import { AIAssistantButton } from '../../src/components/Common/AIAssistantButton';
import { AuthPage } from '../../src/components/Auth/AuthPage';
import { showAISidebar } from '../../src/state/ui';
import { waitNextTick } from '../test_helpers';

const FRONTEND_ROOT = path.resolve(__dirname, '../..');
const PUBLIC_DIR = path.join(FRONTEND_ROOT, 'public');

describe('Nimbus 品牌升級、全尺寸圖示資產與 Glow AI 專屬圖示驗證套件', () => {
  let container: HTMLDivElement;

  beforeEach(() => {
    container = document.createElement('div');
    document.body.appendChild(container);
    showAISidebar.value = false;
  });

  afterEach(() => {
    render(null, container);
    container.remove();
    showAISidebar.value = false;
  });

  it('TC-GLOW-01: GlowIcon 渲染三層雲隙星光漸層、獨立多實例 ID、單色模式與向後相容別名', async () => {
    // 1. 驗證別名與圖示表註冊
    expect(GeminiSparkleIcon).toBe(GlowIcon);
    expect(LINE_ICON_MAP['glow']).toBe(GlowIcon);
    expect(LINE_ICON_MAP['gemini-sparkle']).toBe(GlowIcon);

    // 2. 同頁雙實例彩色漸層模式：確保 DOM <linearGradient>/<radialGradient> ID 絕不衝突
    render(
      h('div', {}, [
        h(GlowIcon, { size: 24, class: 'glow-instance-a' }),
        h(GlowIcon, { size: 32, class: 'glow-instance-b' }),
        h(LineIcon, { value: 'glow', size: 18, class: 'glow-via-line-icon' }),
      ]),
      container
    );
    await waitNextTick();

    const svgs = Array.from(container.querySelectorAll('svg[data-icon="glow"]'));
    expect(svgs.length).toBe(3);

    const svgA = svgs[0];
    const svgB = svgs[1];
    expect(svgA.getAttribute('viewBox')).toBe('0 0 24 24');
    expect(svgA.querySelectorAll('defs linearGradient').length).toBe(2);
    expect(svgA.querySelectorAll('defs radialGradient').length).toBe(1);
    expect(svgA.querySelectorAll('path').length).toBe(2);
    expect(svgA.querySelectorAll('circle').length).toBe(2);

    const idsA = Array.from(svgA.querySelectorAll('defs [id]')).map((el) => el.getAttribute('id'));
    const idsB = Array.from(svgB.querySelectorAll('defs [id]')).map((el) => el.getAttribute('id'));
    expect(idsA.length).toBe(3);
    expect(idsB.length).toBe(3);
    for (const id of idsA) {
      expect(id).toBeTruthy();
      expect(idsB).not.toContain(id);
    }

    // 驗證 Nimbus 琉璃雲光色票
    const svgAHtml = svgA.innerHTML;
    expect(svgAHtml).toContain('#68B8F8');
    expect(svgAHtml).toContain('#9389F6');
    expect(svgAHtml).toContain('#C084FC');
    expect(svgAHtml).toContain('#FFFDF7');
    expect(svgAHtml).toContain('#FDE68A');
    expect(svgAHtml).toContain('#7DD3FC');

    // 3. 單色模式 (gradient={false})：無 <defs>、主伴星採 currentColor 精準描邊、左下露點實心 currentColor
    render(h(GlowIcon, { size: 16, gradient: false, strokeWidth: 2 }), container);
    await waitNextTick();

    const monoSvg = container.querySelector('svg[data-icon="glow"]')!;
    expect(monoSvg).toBeTruthy();
    expect(monoSvg.querySelector('defs')).toBeNull();

    const monoPaths = Array.from(monoSvg.querySelectorAll('path'));
    expect(monoPaths.length).toBe(2);
    for (const p of monoPaths) {
      expect(p.getAttribute('fill')).toBe('none');
      expect(p.getAttribute('stroke')).toBe('currentColor');
      expect(p.getAttribute('stroke-width')).toBe('2');
    }

    const monoCircles = Array.from(monoSvg.querySelectorAll('circle'));
    expect(monoCircles.length).toBe(1);
    expect(monoCircles[0].getAttribute('fill')).toBe('currentColor');
  });

  it('TC-GLOW-02: AIAssistantButton 呈現 Glow 品牌名稱、無障礙屬性與 GlowIcon', async () => {
    render(h(AIAssistantButton, {}), container);
    await waitNextTick();

    const fab = container.querySelector('.nraft-assistant-fab') as HTMLButtonElement | null;
    expect(fab).not.toBeNull();
    expect(fab?.getAttribute('title')).toBe('開啟 Glow');
    expect(fab?.getAttribute('aria-label')).toBe('Glow');
    expect(fab?.querySelector('.nraft-assistant-fab__text')?.textContent?.trim()).toBe('Glow');
    expect(fab?.querySelector('svg[data-icon="glow"]')).not.toBeNull();
  });

  it('TC-NIMBUS-AUTH-03: AuthPage 呈現 Nimbus 名稱、定位、標語、正版 192px 圖示與 Glow AI 特色', async () => {
    render(h(AuthPage, {}), container);
    await waitNextTick();

    const logoImg = container.querySelector('.nui-auth-logo-img') as HTMLImageElement | null;
    expect(logoImg).not.toBeNull();
    expect(logoImg?.getAttribute('src')).toBe('/nimbus-icon-192.png');
    expect(logoImg?.getAttribute('alt')).toBe('Nimbus Logo');

    expect(container.querySelector('.nui-auth-kicker')?.textContent).toContain('NIMBUS · 智慧筆記雲');
    expect(container.querySelector('.nui-auth-title')?.textContent?.trim()).toBe('歡迎使用 Nimbus');
    expect(container.querySelector('.nui-auth-positioning')?.textContent?.trim()).toBe('任何想法，都在雲裡。');
    expect(container.querySelector('.nui-auth-slogan')?.textContent?.trim()).toBe(
      '智慧筆記雲 —— 隨想、協作、AI 輔助'
    );
    expect(container.querySelector('.nui-auth-highlights')?.textContent).toContain(
      '語意知識圖譜與 Glow AI 深度知識庫協作'
    );
  });

  it('TC-NIMBUS-ASSETS-04: index.html、manifest.webmanifest、向量 SVG 與全尺寸圖示實體皆完整就位', () => {
    // 1. 檢查 index.html 標題、OG/Twitter meta、JSON-LD 與多尺寸圖示宣告
    const indexHtml = fs.readFileSync(path.join(FRONTEND_ROOT, 'index.html'), 'utf-8');
    expect(indexHtml).toContain('<title>Nimbus — 智慧筆記雲</title>');
    expect(indexHtml).toContain('任何想法，都在雲裡。');
    expect(indexHtml).toContain('智慧筆記雲 —— 隨想、協作、AI 輔助');
    expect(indexHtml).toContain('Glow AI 助理');
    expect(indexHtml).toContain('<meta property="og:site_name" content="Nimbus" />');
    expect(indexHtml).toContain('<meta property="og:image" content="/logo.png" />');
    expect(indexHtml).toContain('href="/favicon-32x32.png"');
    expect(indexHtml).toContain('href="/favicon-16x16.png"');
    expect(indexHtml).toContain('href="/favicon.ico"');
    expect(indexHtml).toContain('href="/apple-touch-icon.png"');
    expect(indexHtml).toContain('"name": "Nimbus"');

    // 2. 檢查 manifest.webmanifest 名稱、定位、標語與 4 筆完整圖示配置
    const manifestRaw = fs.readFileSync(path.join(PUBLIC_DIR, 'manifest.webmanifest'), 'utf-8');
    const manifest = JSON.parse(manifestRaw);
    expect(manifest.name).toBe('Nimbus — 智慧筆記雲');
    expect(manifest.short_name).toBe('Nimbus');
    expect(manifest.description).toContain('任何想法，都在雲裡。');
    expect(manifest.description).toContain('智慧筆記雲 —— 隨想、協作、AI 輔助');
    expect(manifest.icons).toEqual([
      { src: '/nimbus-icon-192.png', sizes: '192x192', type: 'image/png', purpose: 'any' },
      { src: '/nimbus-icon-512.png', sizes: '512x512', type: 'image/png', purpose: 'any' },
      { src: '/nimbus-icon-512.png', sizes: '512x512', type: 'image/png', purpose: 'maskable' },
      { src: '/apple-touch-icon.png', sizes: '180x180', type: 'image/png', purpose: 'any' },
    ]);

    // 3. 檢查所有 Nimbus 圖示檔案皆實體存在且非空，且向量 SVG 採用 Nimbus 藍紫漸層而非舊版粉橘色
    const requiredIconFiles = [
      'favicon.ico',
      'favicon.png',
      'favicon-16x16.png',
      'favicon-32x32.png',
      'apple-touch-icon.png',
      'nimbus-icon-192.png',
      'nimbus-icon-512.png',
      'logo.png',
      'logo.svg',
      'favicon.svg',
    ];
    for (const filename of requiredIconFiles) {
      const fullPath = path.join(PUBLIC_DIR, filename);
      expect(fs.existsSync(fullPath), `${filename} 必須存在於 frontend/public/`).toBe(true);
      expect(fs.statSync(fullPath).size, `${filename} 不可為空檔`).toBeGreaterThan(0);
    }

    for (const svgName of ['logo.svg', 'favicon.svg']) {
      const svgContent = fs.readFileSync(path.join(PUBLIC_DIR, svgName), 'utf-8');
      expect(svgContent).toContain('#89C4E1');
      expect(svgContent).toContain('#A5B4E0');
      expect(svgContent).toContain('#B598D6');
      expect(svgContent).not.toContain('#FFC796');
      expect(svgContent).not.toContain('#FF6596');
    }

    // 4. 檢查探索檔（llms.txt / ard.json / ai-catalog.json / mcp/server-card.json）品牌同步且保留端點
    const llmsTxt = fs.readFileSync(path.join(PUBLIC_DIR, 'llms.txt'), 'utf-8');
    expect(llmsTxt).toContain('# Nimbus');
    expect(llmsTxt).toContain('任何想法，都在雲裡。');
    expect(llmsTxt).toContain('Glow');

    const ard = JSON.parse(fs.readFileSync(path.join(PUBLIC_DIR, '.well-known/ard.json'), 'utf-8'));
    const aiCatalog = JSON.parse(
      fs.readFileSync(path.join(PUBLIC_DIR, '.well-known/ai-catalog.json'), 'utf-8')
    );
    expect(ard.host.displayName).toBe('Nimbus');
    expect(ard.host.logoUrl).toContain('/logo.png');
    expect(aiCatalog).toEqual(ard);

    const serverCard = JSON.parse(
      fs.readFileSync(path.join(PUBLIC_DIR, '.well-known/mcp/server-card.json'), 'utf-8')
    );
    expect(serverCard.displayName).toContain('Nimbus');
    expect(serverCard.logoUrl).toContain('/logo.png');
    expect(serverCard.transport.endpoint).toBe('/api/v1/mcp');
    expect(serverCard.transport.alternateEndpoint).toBe('/api/mcp');
  });
});
