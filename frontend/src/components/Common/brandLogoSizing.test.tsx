import { describe, it, expect, afterEach, beforeEach } from 'vitest';
import { h, render, ComponentChild } from 'preact';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { GlowIcon, MIN_BRAND_ICON_SIZE } from './LineIcons';
import { AIAssistantButton } from './AIAssistantButton';
import { SSOPopup } from '../Auth/SSOPopup';
import { AuthPage } from '../Auth/AuthPage';
import { showAISidebar } from '../../state/ui';

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const FRONTEND_SRC_DIR = path.resolve(__dirname, '../..');
const REPO_ROOT_DIR = path.resolve(FRONTEND_SRC_DIR, '../..');

function mount(vnode: ComponentChild) {
  const container = document.createElement('div');
  document.body.appendChild(container);
  render(vnode, container);
  return {
    container,
    unmount: () => {
      render(null, container);
      container.remove();
    },
  };
}

describe('全站品牌 Logo 與 Glow Icon 最小尺寸契約 (>= 40x40px)', () => {
  let cleanup: (() => void) | null = null;

  beforeEach(() => {
    showAISidebar.value = false;
  });

  afterEach(() => {
    if (cleanup) {
      cleanup();
      cleanup = null;
    }
  });

  it('GlowIcon 預設即 >= 40x40px，且傳入任意小於 40 的尺寸仍強制鎖定下限 40px', () => {
    const { container, unmount } = mount(
      h('div', null, [
        h(GlowIcon, { key: 'default' }),
        h(GlowIcon, { key: 'small-16', size: 16 }),
        h(GlowIcon, { key: 'small-24', size: 24 }),
        h(GlowIcon, { key: 'zero', size: 0 }),
        h(GlowIcon, { key: 'nan', size: Number.NaN }),
        h(GlowIcon, { key: 'large-48', size: 48 }),
      ])
    );
    cleanup = unmount;

    const svgs = Array.from(container.querySelectorAll('svg[data-icon="glow"]'));
    expect(svgs).toHaveLength(6);

    const expectedSizes = [40, 40, 40, 40, 40, 48];
    svgs.forEach((svg, idx) => {
      const w = Number(svg.getAttribute('width'));
      const hAttr = Number(svg.getAttribute('height'));
      expect(w).toBe(expectedSizes[idx]);
      expect(hAttr).toBe(expectedSizes[idx]);
      expect(w).toBeGreaterThanOrEqual(MIN_BRAND_ICON_SIZE);
      expect(hAttr).toBeGreaterThanOrEqual(MIN_BRAND_ICON_SIZE);
      const style = (svg as SVGSVGElement).style;
      expect(parseInt(style.minWidth, 10)).toBeGreaterThanOrEqual(MIN_BRAND_ICON_SIZE);
      expect(parseInt(style.minHeight, 10)).toBeGreaterThanOrEqual(MIN_BRAND_ICON_SIZE);
    });
  });

  it('右下角 Glow 浮動按鈕內之 GlowIcon 尺寸 >= 40x40px', () => {
    const { container, unmount } = mount(h(AIAssistantButton, {}));
    cleanup = unmount;

    const svg = container.querySelector('svg[data-icon="glow"]');
    expect(svg).not.toBeNull();
    expect(Number(svg?.getAttribute('width'))).toBeGreaterThanOrEqual(40);
    expect(Number(svg?.getAttribute('height'))).toBeGreaterThanOrEqual(40);
  });

  it('SSO 登入引導頁與主登入頁之 Nimbus Logo 寬高皆 >= 40x40px', () => {
    const ssoMount = mount(h(SSOPopup, {}));
    const ssoLogo = ssoMount.container.querySelector('img.nui-sso-guide-logo');
    expect(ssoLogo).not.toBeNull();
    expect(Number(ssoLogo?.getAttribute('width'))).toBeGreaterThanOrEqual(40);
    expect(Number(ssoLogo?.getAttribute('height'))).toBeGreaterThanOrEqual(40);
    ssoMount.unmount();

    const authMount = mount(h(AuthPage, { onAuthSuccess: () => {} }));
    cleanup = authMount.unmount;
    const authLogo = authMount.container.querySelector('img.nui-auth-logo-img');
    expect(authLogo).not.toBeNull();
    expect(Number(authLogo?.getAttribute('width'))).toBeGreaterThanOrEqual(40);
    expect(Number(authLogo?.getAttribute('height'))).toBeGreaterThanOrEqual(40);
  });

  it('全站 TSX 元件與邀請信模板中不允許任何 < 40px 的 GlowIcon 或 Nimbus Logo 宣告', () => {
    const tsxFiles = [
      'components/Layout/TabBar.tsx',
      'main.tsx',
      'components/Auth/AuthPage.tsx',
      'components/Auth/SSOPopup.tsx',
      'components/AI/AIAssistant.tsx',
      'components/Common/AIAssistantButton.tsx',
      'components/Mobile/MobileFloatingDock.tsx',
      'components/Editor/SlashMenu.tsx',
      'components/Settings/WorkspaceSettings.tsx',
    ];

    for (const rel of tsxFiles) {
      const content = fs.readFileSync(path.join(FRONTEND_SRC_DIR, rel), 'utf-8');
      const glowMatches = [...content.matchAll(/<GlowIcon\b[^>]*\bsize=\{(\d+)\}/g)];
      for (const m of glowMatches) {
        expect(Number(m[1]), `${rel} 包含小於 40px 的 GlowIcon: ${m[0]}`).toBeGreaterThanOrEqual(40);
      }

      const logoImgMatches = [
        ...content.matchAll(/<img\b[^>]*(?:nimbus-icon|logo\.png)[^>]*>/g),
      ];
      for (const m of logoImgMatches) {
        const tag = m[0];
        const w = tag.match(/\bwidth="(\d+)"/);
        const hAttr = tag.match(/\bheight="(\d+)"/);
        if (w) {
          expect(Number(w[1]), `${rel} Logo width < 40: ${tag}`).toBeGreaterThanOrEqual(40);
        }
        if (hAttr) {
          expect(Number(hAttr[1]), `${rel} Logo height < 40: ${tag}`).toBeGreaterThanOrEqual(40);
        }
      }
    }

    // 同步校驗後端邀請信 HTML 模板品牌徽章 >= 40x40px
    const mailerContent = fs.readFileSync(
      path.join(REPO_ROOT_DIR, 'backend/internal/email/mailer.go'),
      'utf-8'
    );
    const emailLogoMatch = mailerContent.match(
      /width:\s*(\d+)px;\s*height:\s*(\d+)px;\s*background:\s*linear-gradient\(135deg,\s*#68B8F8/
    );
    expect(emailLogoMatch, 'mailer.go 應包含 Nimbus 品牌徽章').not.toBeNull();
    expect(Number(emailLogoMatch?.[1])).toBeGreaterThanOrEqual(40);
    expect(Number(emailLogoMatch?.[2])).toBeGreaterThanOrEqual(40);
  });
});
