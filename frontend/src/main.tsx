import { h, render } from 'preact';
import { lazy, Suspense } from 'preact/compat';
import { useEffect, useRef, useState } from 'preact/hooks';
import { useEscapeKey } from './hooks/useEscapeKey';
import { isDocRouteLocation } from './utils/docRoute';
import './styles/auth-shell.scss';

const GOOGLE_GSI_SCRIPT_SRC = 'https://accounts.google.com/gsi/client';
let googleGsiLoadPromise: Promise<boolean> | null = null;

// 完整工作區應用（含 1.4MB main.scss 與全部工作區狀態引擎）採 lazy() 動態分塊載入，未登入首屏 0 KB 下載
const LazyApp = lazy(() => import('./app').then((m) => ({ default: m.App })));

function hasStoredAuthToken(): boolean {
  try {
    const t = localStorage.getItem('nraft_token');
    return Boolean(t && t.trim().length > 0);
  } catch {
    return false;
  }
}

function needsFullAppRoute(): boolean {
  if (typeof window === 'undefined') return true;
  if (hasStoredAuthToken()) return true;
  const { pathname, search, hash } = window.location;
  if (
    pathname.startsWith('/auth/sso/popup') ||
    search.includes('sso_popup=true') ||
    hash.startsWith('#/sso-popup')
  ) {
    return true;
  }
  if (isDocRouteLocation(window.location)) {
    return true;
  }
  if (hash.startsWith('#/invite/')) return true;
  if (pathname.startsWith('/invite') || pathname === '/' || pathname === '') {
    try {
      const invToken = new URLSearchParams(search).get('token');
      if (invToken && invToken.trim()) return true;
    } catch {
      // ignore invalid query
    }
  }
  return false;
}

function getBuildGoogleClientId(): string {
  return String((import.meta as any).env?.VITE_GOOGLE_CLIENT_ID || '').trim();
}

function generateSsoNonce(): string {
  const bytes = new Uint8Array(16);
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    crypto.getRandomValues(bytes);
  } else {
    for (let i = 0; i < bytes.length; i++) {
      bytes[i] = Math.floor(Math.random() * 256);
    }
  }
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
}

function loadGoogleIdentityScriptOnDemand(): Promise<boolean> {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return Promise.resolve(false);
  }
  const existingGoogle = (window as any).google;
  if (existingGoogle?.accounts?.oauth2 || existingGoogle?.accounts?.id) {
    return Promise.resolve(true);
  }
  if (googleGsiLoadPromise) return googleGsiLoadPromise;
  googleGsiLoadPromise = new Promise<boolean>((resolve) => {
    const existingScript = document.querySelector<HTMLScriptElement>(
      `script[src="${GOOGLE_GSI_SCRIPT_SRC}"]`
    );
    if (existingScript) {
      if ((window as any).google?.accounts) {
        resolve(true);
        return;
      }
      existingScript.addEventListener('load', () => resolve(Boolean((window as any).google?.accounts)), { once: true });
      existingScript.addEventListener('error', () => {
        googleGsiLoadPromise = null;
        resolve(false);
      }, { once: true });
      return;
    }
    const script = document.createElement('script');
    script.src = GOOGLE_GSI_SCRIPT_SRC;
    script.async = true;
    script.defer = true;
    const timeoutId = window.setTimeout(() => {
      googleGsiLoadPromise = null;
      resolve(Boolean((window as any).google?.accounts));
    }, 5000);
    script.onload = () => {
      window.clearTimeout(timeoutId);
      resolve(Boolean((window as any).google?.accounts));
    };
    script.onerror = () => {
      window.clearTimeout(timeoutId);
      googleGsiLoadPromise = null;
      resolve(false);
    };
    document.head.appendChild(script);
  });
  return googleGsiLoadPromise;
}

function BootShellFallback() {
  return (
    <div class="nui-boot-shell" role="status" aria-live="polite">
      <div class="nui-boot-shell__logo" aria-hidden="true">
        <img src="/nimbus-icon-192.png" alt="" width="56" height="56" decoding="async" class="nui-boot-shell__logo-img" />
      </div>
      <div class="nui-boot-shell__spinner" aria-hidden="true" />
      <div class="nui-boot-shell__text">正在載入 Nimbus 工作區...</div>
    </div>
  );
}

/**
 * 極致輕量未登入首屏登入殼層：
 * 零工作區依賴（不靜態下載 1.4MB main.scss / BlockEditor / inlineMarkdown / d3），
 * 登入成功或切入公開分享／邀請路由時即時無縫載入完整工作區。
 */
function FirstPaintAuthGate({ onAuthenticated }: { onAuthenticated: () => void }) {
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [isRegisterMode, setIsRegisterMode] = useState(false);
  const [showPasswordField, setShowPasswordField] = useState(false);
  const [showPasswordText, setShowPasswordText] = useState(false);
  const [authError, setAuthError] = useState('');
  const [loading, setLoading] = useState(false);
  const [legalModal, setLegalModal] = useState<'terms' | 'privacy' | null>(null);
  const popupWindowRef = useRef<Window | null>(null);
  const ssoNonceRef = useRef<string | null>(null);
  const googleClientIdRef = useRef<string>(getBuildGoogleClientId());
  const authConfigPromiseRef = useRef<Promise<string> | null>(null);
  const oneTapInitRef = useRef<boolean>(false);

  useEscapeKey(() => setLegalModal(null), legalModal !== null);

  const commitSessionAndEnter = async (jwt: string, user: any, workspaceId: string) => {
    try {
      const { setAuthSession } = await import('./state/auth');
      setAuthSession(jwt, user, workspaceId);
    } catch {
      try {
        localStorage.setItem('nraft_token', jwt);
        localStorage.setItem('nraft_user', JSON.stringify(user));
        localStorage.setItem('nraft_ws', workspaceId);
      } catch {}
    }
    onAuthenticated();
  };

  const ensureGoogleClientId = async (): Promise<string> => {
    if (googleClientIdRef.current) return googleClientIdRef.current;
    if (!authConfigPromiseRef.current) {
      authConfigPromiseRef.current = fetch('/api/v1/auth/config', {
        method: 'GET',
        headers: { Accept: 'application/json' },
      })
        .then(async (res) => {
          if (!res.ok) return '';
          const json = await res.json();
          const resolved = typeof json?.data?.googleClientId === 'string' ? json.data.googleClientId.trim() : '';
          if (resolved) googleClientIdRef.current = resolved;
          return resolved;
        })
        .catch(() => '');
    }
    return authConfigPromiseRef.current;
  };

  useEffect(() => {
    const handleAuthMessage = (event: MessageEvent) => {
      if (event.origin !== window.location.origin) return;
      if (popupWindowRef.current && event.source !== popupWindowRef.current) return;
      const expectedNonce = ssoNonceRef.current;
      if (!expectedNonce || typeof event.data?.nonce !== 'string' || event.data.nonce !== expectedNonce) {
        return;
      }
      if (event.data?.type === 'SSO_SUCCESS') {
        const { token, user, workspaceId } = event.data;
        if (
          typeof token !== 'string' ||
          !token ||
          !user ||
          typeof user !== 'object' ||
          typeof user.email !== 'string' ||
          !user.email.trim() ||
          typeof workspaceId !== 'string' ||
          !workspaceId
        ) {
          return;
        }
        ssoNonceRef.current = null;
        popupWindowRef.current = null;
        void commitSessionAndEnter(token, user, workspaceId);
      } else if (event.data?.type === 'SSO_USE_PASSWORD') {
        ssoNonceRef.current = null;
        popupWindowRef.current = null;
        if (typeof event.data.email === 'string' && event.data.email.trim()) {
          setEmail(event.data.email.trim());
        }
        setShowPasswordField(true);
        setIsRegisterMode(false);
        setAuthError('');
      }
    };
    window.addEventListener('message', handleAuthMessage);
    return () => {
      window.removeEventListener('message', handleAuthMessage);
      ssoNonceRef.current = null;
      popupWindowRef.current = null;
    };
  }, []);

  const handleSubmit = async (e?: Event) => {
    if (e) e.preventDefault();
    if (!email.trim()) return;
    if (!showPasswordField) {
      setShowPasswordField(true);
      setAuthError('');
      return;
    }
    if (!password.trim()) {
      setAuthError('請輸入密碼以繼續');
      return;
    }
    setLoading(true);
    setAuthError('');
    try {
      const endpoint = isRegisterMode ? '/api/v1/auth/register' : '/api/v1/auth/login';
      const resp = await fetch(endpoint, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ email: email.trim(), password }),
      });
      const res = await resp.json().catch(() => ({}));
      if (res?.code === 0 && res.data?.token && res.data?.user && res.data?.workspaceId) {
        await commitSessionAndEnter(res.data.token, res.data.user, res.data.workspaceId);
      } else {
        setAuthError(res?.error || '認證失敗，請檢查帳號密碼');
      }
    } catch (err: any) {
      setAuthError(err?.message || '連線伺服器失敗，請確認後端已啟動');
    } finally {
      setLoading(false);
    }
  };

  const openFallbackPopup = () => {
    const width = 500;
    const height = 650;
    const left = Math.round(window.screenX + (window.outerWidth - width) / 2);
    const top = Math.round(window.screenY + (window.outerHeight - height) / 2.5);
    const nonce = generateSsoNonce();
    ssoNonceRef.current = nonce;
    const popupUrl = `/auth/sso/popup?provider=google&sso_popup=true&nonce=${encodeURIComponent(nonce)}`;
    const popup = window.open(
      popupUrl,
      'google_auth_popup',
      `width=${width},height=${height},left=${left},top=${top},status=no,resizable=yes,scrollbars=yes`
    );
    if (!popup || popup.closed || typeof popup.closed === 'undefined') {
      ssoNonceRef.current = null;
      popupWindowRef.current = null;
      setAuthError('瀏覽器攔截了彈出式視窗，請點擊網址列右側允許彈出視窗以完成登入');
      return;
    }
    popupWindowRef.current = popup;
  };

  const handleGoogleClick = async () => {
    setAuthError('');
    const clientId = await ensureGoogleClientId();
    if (clientId && !(window as any).google?.accounts) {
      await loadGoogleIdentityScriptOnDemand();
    }
    const google = (window as any).google;
    if (clientId && google?.accounts?.oauth2) {
      try {
        const tokenClient = google.accounts.oauth2.initTokenClient({
          client_id: clientId,
          scope: 'openid email profile',
          callback: async (tokenResponse: any) => {
            if (tokenResponse?.access_token) {
              setLoading(true);
              setAuthError('');
              try {
                const uRes = await fetch('https://www.googleapis.com/oauth2/v3/userinfo', {
                  headers: { Authorization: `Bearer ${tokenResponse.access_token}` },
                });
                if (!uRes.ok) {
                  setAuthError('無法向 Google 取得帳戶資訊，請稍後再試');
                  return;
                }
                const userInfo = await uRes.json();
                if (userInfo?.email) {
                  const ssoResp = await fetch('/api/v1/auth/sso', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({
                      provider: 'google',
                      email: userInfo.email,
                      displayName: userInfo.name || userInfo.email.split('@')[0],
                      avatarUrl: userInfo.picture || '',
                      accessToken: tokenResponse.access_token,
                    }),
                  });
                  const res = await ssoResp.json().catch(() => ({}));
                  if (res?.code === 0 && res.data?.token) {
                    await commitSessionAndEnter(res.data.token, res.data.user, res.data.workspaceId);
                    return;
                  }
                  setAuthError(res?.error || 'Google 帳戶驗證失敗，請稍後再試');
                  return;
                }
                setAuthError('無法解析 Google 帳戶資訊');
              } catch (err: any) {
                setAuthError(err?.message || '連線 Google 獲取帳戶資訊失敗');
              } finally {
                setLoading(false);
              }
            } else if (tokenResponse?.error && tokenResponse.error !== 'access_denied') {
              setAuthError(`Google 授權未完成: ${tokenResponse.error}`);
            }
          },
          error_callback: () => openFallbackPopup(),
        });
        tokenClient.requestAccessToken();
        return;
      } catch {
        // fallback below
      }
    }
    if (clientId && google?.accounts?.id) {
      try {
        if (!oneTapInitRef.current) {
          oneTapInitRef.current = true;
          google.accounts.id.initialize({
            client_id: clientId,
            auto_select: false,
            cancel_on_tap_outside: true,
            callback: async (response: any) => {
              if (!response?.credential) return;
              setLoading(true);
              setAuthError('');
              try {
                const gResp = await fetch('/api/v1/auth/google', {
                  method: 'POST',
                  headers: { 'Content-Type': 'application/json' },
                  body: JSON.stringify({ credential: response.credential }),
                });
                const res = await gResp.json().catch(() => ({}));
                if (res?.code === 0 && res.data?.token) {
                  await commitSessionAndEnter(res.data.token, res.data.user, res.data.workspaceId);
                } else {
                  setAuthError(res?.error || 'Google 憑證驗證失敗');
                }
              } catch (err: any) {
                setAuthError(err?.message || '連線 Google 驗證失敗');
              } finally {
                setLoading(false);
              }
            },
          });
        }
        google.accounts.id.prompt((notification: any) => {
          if (notification?.isNotDisplayed?.() || notification?.isSkippedMoment?.()) {
            openFallbackPopup();
          }
        });
        return;
      } catch {
        oneTapInitRef.current = false;
      }
    }
    openFallbackPopup();
  };

  return (
    <main class="nui-auth-page">
      <div class="nui-auth-aurora" aria-hidden="true">
        <div class="aurora-glow aurora-glow--emerald" />
        <div class="aurora-glow aurora-glow--cyan" />
        <div class="aurora-glow aurora-glow--violet" />
        <div class="aurora-grid-overlay" />
        <div class="aurora-vignette" />
      </div>

      <div class="nui-auth-card">
        <div class="nui-auth-card__top-beam" aria-hidden="true" />

        <div class="nui-auth-card__brand-col">
          <div class="nui-auth-logo-badge">
            <img
              src="/nimbus-icon-192.png"
              alt="Nimbus Logo"
              width="68"
              height="68"
              decoding="async"
              {...({ fetchpriority: 'high' } as any)}
              class="nui-auth-logo-img"
            />
          </div>

          <div class="nui-auth-kicker">
            <span class="nui-auth-kicker__dot" aria-hidden="true" />
            <span>NIMBUS · 智慧筆記雲</span>
          </div>

          <h1 class="nui-auth-title">
            {isRegisterMode ? '建立 Nimbus 帳號' : '歡迎使用 Nimbus'}
          </h1>

          <div class="nui-auth-tagline-group">
            <p class="nui-auth-positioning">任何想法，都在雲裡。</p>
            <p class="nui-auth-slogan">智慧筆記雲 —— 隨想、協作、AI 輔助</p>
          </div>

          <div class="nui-auth-subtitle">
            {!showPasswordField ? (
              <span>
                請確認你的電子郵件以繼續，或{' '}
                <button
                  type="button"
                  class="nui-auth-link"
                  onClick={() => {
                    setShowPasswordField(true);
                    setIsRegisterMode(false);
                    setAuthError('');
                  }}
                >
                  使用密碼登入
                </button>
              </span>
            ) : isRegisterMode ? (
              <span>
                建立新帳號以開始使用，或{' '}
                <button
                  type="button"
                  class="nui-auth-link"
                  onClick={() => {
                    setIsRegisterMode(false);
                    setAuthError('');
                  }}
                >
                  切換為登入
                </button>
              </span>
            ) : (
              <span>
                使用密碼登入你的帳號，或{' '}
                <button
                  type="button"
                  class="nui-auth-link"
                  onClick={() => {
                    setIsRegisterMode(true);
                    setAuthError('');
                  }}
                >
                  註冊新帳號
                </button>
              </span>
            )}
          </div>

          <ul class="nui-auth-highlights" aria-label="產品核心特色">
            <li>
              <span class="nui-auth-highlights__icon" aria-hidden="true">
                <svg width="15" height="15" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
                  <path d="M12 2L14.6 9.4L22 12L14.6 14.6L12 22L9.4 14.6L2 12L9.4 9.4L12 2Z" />
                </svg>
              </span>
              <span>語意知識圖譜與 Glow AI 深度知識庫協作</span>
            </li>
            <li>
              <span class="nui-auth-highlights__icon" aria-hidden="true">
                <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                  <polyline points="20 6 9 17 4 12" />
                </svg>
              </span>
              <span>本地優先離線快取與即時雲端同步</span>
            </li>
            <li>
              <span class="nui-auth-highlights__icon" aria-hidden="true">
                <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                  <polyline points="20 6 9 17 4 12" />
                </svg>
              </span>
              <span>雙向連結筆記、任務排程與團隊共享空間</span>
            </li>
          </ul>
        </div>

        <div class="nui-auth-card__form-col">
          {authError && (
            <div class="nui-auth-error-banner" role="alert">
              {authError}
            </div>
          )}

          <form onSubmit={handleSubmit} class="nui-auth-form">
            <div class="nui-auth-input-wrap">
              <label for="auth-email" class="nui-auth-field-label">
                電子郵件
              </label>
              <input
                id="auth-email"
                name="email"
                type="email"
                autocomplete="username"
                {...({ spellcheck: 'false' } as any)}
                enterkeyhint={showPasswordField ? 'next' : 'done'}
                required
                placeholder="name@work-email.com"
                value={email}
                onInput={(e) => setEmail((e.target as HTMLInputElement).value)}
                class="nui-auth-input"
              />
            </div>

            {showPasswordField && (
              <div class="nui-auth-input-wrap nui-auth-password-animate">
                <div class="nui-auth-label-row">
                  <label for="auth-password" class="nui-auth-field-label">
                    密碼
                  </label>
                  <button
                    type="button"
                    class="nui-auth-mode-switch-btn"
                    onClick={() => {
                      setIsRegisterMode(!isRegisterMode);
                      setAuthError('');
                    }}
                  >
                    {isRegisterMode ? '已有帳號？直接登入' : '新使用者？建立新帳號'}
                  </button>
                </div>
                <div class="nui-auth-password-field">
                  <input
                    id="auth-password"
                    name="password"
                    type={showPasswordText ? 'text' : 'password'}
                    autocomplete={isRegisterMode ? 'new-password' : 'current-password'}
                    enterkeyhint="done"
                    required
                    placeholder={isRegisterMode ? '請設定密碼 (至少 6 位)' : '請輸入密碼'}
                    value={password}
                    onInput={(e) => setPassword((e.target as HTMLInputElement).value)}
                    class="nui-auth-input nui-auth-input--with-toggle"
                  />
                  <button
                    type="button"
                    class="nui-auth-password-toggle"
                    aria-label={showPasswordText ? '隱藏密碼' : '顯示密碼'}
                    title={showPasswordText ? '隱藏密碼' : '顯示密碼'}
                    onClick={() => setShowPasswordText((prev) => !prev)}
                  >
                    {showPasswordText ? '隱藏' : '顯示'}
                  </button>
                </div>
              </div>
            )}

            <button type="submit" class="nui-auth-btn-primary" disabled={loading}>
              <span>{loading ? '處理中...' : isRegisterMode ? '註冊新帳號' : '繼續'}</span>
              {!loading && (
                <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                  <line x1="5" y1="12" x2="19" y2="12" />
                  <polyline points="12 5 19 12 12 19" />
                </svg>
              )}
            </button>
          </form>

          <div class="nui-auth-divider">
            <span>或</span>
          </div>

          <div class="nui-auth-sso-group">
            <button
              type="button"
              class="nui-auth-sso-btn"
              onClick={handleGoogleClick}
              disabled={loading}
            >
              <span class="sso-icon">
                <svg width="18" height="18" viewBox="0 0 24 24" aria-hidden="true">
                  <path fill="#4285F4" d="M23.745 12.27c0-.7-.06-1.4-.19-2.07H12v4.51h6.6c-.29 1.52-1.14 2.82-2.4 3.68v3.05h3.88c2.27-2.09 3.66-5.17 3.66-9.17z" />
                  <path fill="#34A853" d="M12 24c3.24 0 5.95-1.08 7.93-2.91l-3.88-3.05c-1.08.72-2.45 1.16-4.05 1.16-3.12 0-5.77-2.1-6.72-4.93H1.25v3.15C3.26 21.36 7.33 24 12 24z" />
                  <path fill="#FBBC05" d="M5.28 14.27c-.25-.72-.38-1.49-.38-2.27s.13-1.55.38-2.27V6.58H1.25C.45 8.18 0 9.99 0 12s.45 3.82 1.25 5.42l4.03-3.15z" />
                  <path fill="#EA4335" d="M12 4.75c1.77 0 3.35.61 4.6 1.8l3.42-3.42C17.95 1.19 15.24 0 12 0 7.33 0 3.26 2.64 1.25 6.58l4.03 3.15c.95-2.83 3.6-4.98 6.72-4.98z" />
                </svg>
              </span>
              <span class="sso-label">使用 Google 繼續</span>
            </button>
          </div>

          <div class="nui-auth-legal-footer">
            <p>
              點擊繼續即表示你同意我們的{' '}
              <button
                type="button"
                class="nui-auth-link"
                style={{
                  background: 'none',
                  border: 'none',
                  padding: 0,
                  font: 'inherit',
                  cursor: 'pointer',
                  color: 'var(--gm-on-surface-variant)',
                  textDecoration: 'underline',
                  textUnderlineOffset: '2px',
                }}
                onClick={() => setLegalModal('terms')}
              >
                使用條款
              </button>{' '}
              和{' '}
              <button
                type="button"
                class="nui-auth-link"
                style={{
                  background: 'none',
                  border: 'none',
                  padding: 0,
                  font: 'inherit',
                  cursor: 'pointer',
                  color: 'var(--gm-on-surface-variant)',
                  textDecoration: 'underline',
                  textUnderlineOffset: '2px',
                }}
                onClick={() => setLegalModal('privacy')}
              >
                隱私政策
              </button>
            </p>
            <p class="recaptcha-notice">
              此網站受安全驗證保護，如使用 Google 登入則適用 Google{' '}
              <a href="https://policies.google.com/terms" target="_blank" rel="noopener noreferrer">
                使用條款
              </a>{' '}
              和{' '}
              <a href="https://policies.google.com/privacy" target="_blank" rel="noopener noreferrer">
                隱私政策
              </a>
            </p>
          </div>
        </div>
      </div>

      {legalModal && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="nui-boot-legal-dialog-title"
          onClick={() => setLegalModal(null)}
          style={{
            position: 'fixed',
            inset: 0,
            zIndex: 10000,
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'center',
            padding: '20px',
            background: 'rgba(15, 23, 42, 0.45)',
          }}
        >
          <div
            onClick={(e) => e.stopPropagation()}
            style={{
              width: 'min(480px, 100%)',
              maxHeight: '80dvh',
              overflowY: 'auto',
              borderRadius: '20px',
              padding: '24px 26px',
              background: 'var(--gm-surface-elevated, #FFFFFF)',
              color: 'var(--gm-on-surface, #1F1F1F)',
              border: '1px solid var(--gm-outline-variant, rgba(15, 23, 42, 0.08))',
              boxShadow: 'var(--gm-elevation-3)',
              textAlign: 'left',
            }}
          >
            <h2 id="nui-boot-legal-dialog-title" style={{ margin: '0 0 12px', fontSize: '1.15rem', fontWeight: 700 }}>
              {legalModal === 'terms' ? 'Nimbus 使用條款摘要' : 'Nimbus 隱私權政策摘要'}
            </h2>
            {legalModal === 'terms' ? (
              <div style={{ fontSize: '0.88rem', lineHeight: 1.65, color: 'var(--gm-on-surface-variant)' }}>
                <p style={{ margin: '0 0 10px' }}>
                  歡迎使用 Nimbus 智慧筆記雲。您保有自己所建立筆記、附件與工作區資料的完整所有權。
                </p>
                <p style={{ margin: '0 0 10px' }}>
                  請妥善保管帳號憑證與自訂 AI API 金鑰，並勿透過公開分享頁面發佈違法、侵權或惡意腳本內容。
                </p>
              </div>
            ) : (
              <div style={{ fontSize: '0.88rem', lineHeight: 1.65, color: 'var(--gm-on-surface-variant)' }}>
                <p style={{ margin: '0 0 10px' }}>
                  Nimbus 採本地優先快取與加密工作區存取設計。我們僅儲存提供登入驗證、筆記同步與您主動設定之協作所需之最小必要資料。
                </p>
                <p style={{ margin: '0 0 10px' }}>
                  您隨時可於工作區設定中匯出完整資料、撤銷公開分享連結或清除本地離線快取。
                </p>
              </div>
            )}
            <div style={{ display: 'flex', justifyContent: 'flex-end', marginTop: '18px' }}>
              <button
                type="button"
                class="nui-auth-btn-primary"
                style={{ width: 'auto', padding: '9px 20px', fontSize: '0.86rem' }}
                onClick={() => setLegalModal(null)}
              >
                我知道了
              </button>
            </div>
          </div>
        </div>
      )}
    </main>
  );
}

function BootRoot() {
  const [loadFullApp, setLoadFullApp] = useState<boolean>(() => needsFullAppRoute());

  useEffect(() => {
    if (loadFullApp || typeof window === 'undefined') return;
    const onRouteChange = () => {
      if (needsFullAppRoute()) {
        setLoadFullApp(true);
      }
    };
    window.addEventListener('hashchange', onRouteChange);
    window.addEventListener('popstate', onRouteChange);
    window.addEventListener('storage', onRouteChange);
    return () => {
      window.removeEventListener('hashchange', onRouteChange);
      window.removeEventListener('popstate', onRouteChange);
      window.removeEventListener('storage', onRouteChange);
    };
  }, [loadFullApp]);

  // 未登入首屏同步偵測 WebMCP 支援（不支援時 0 KB 不下載 webmcp.ts）
  useEffect(() => {
    if (
      loadFullApp ||
      typeof navigator === 'undefined' ||
      !('modelContext' in navigator) ||
      typeof (navigator as Navigator & { modelContext?: { registerTool?: unknown } }).modelContext?.registerTool !== 'function'
    ) {
      return;
    }
    let disposed = false;
    let cleanup: (() => void) | null = null;
    void import('./utils/webmcp')
      .then(({ registerNraftWebMCPTools }) => {
        if (disposed) return;
        cleanup = registerNraftWebMCPTools();
      })
      .catch(() => {});
    return () => {
      disposed = true;
      cleanup?.();
    };
  }, [loadFullApp]);

  if (!loadFullApp) {
    return <FirstPaintAuthGate onAuthenticated={() => setLoadFullApp(true)} />;
  }

  return (
    <Suspense fallback={<BootShellFallback />}>
      <LazyApp />
    </Suspense>
  );
}

render(<BootRoot />, document.getElementById('app')!);
