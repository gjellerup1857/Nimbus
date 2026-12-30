import { h } from 'preact';
import { useState, useEffect, useRef } from 'preact/hooks';
import { ApiService } from '../../services/api';
import { authNoticeMessage, setAuthSession } from '../../state/auth';
import { useEscapeKey } from '../../hooks/useEscapeKey';

function AuthSparkleIcon() {
  return (
    <svg width="15" height="15" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
      <path d="M12 2L14.6 9.4L22 12L14.6 14.6L12 22L9.4 14.6L2 12L9.4 9.4L12 2Z" />
    </svg>
  );
}

function AuthCheckIcon() {
  return (
    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
      <polyline points="20 6 9 17 4 12" />
    </svg>
  );
}

declare global {
  interface ImportMeta {
    readonly env?: {
      readonly VITE_GOOGLE_CLIENT_ID?: string;
      [key: string]: any;
    };
  }
}

type SSOProvider = 'google' | 'apple' | 'microsoft';
type LegalModalKind = 'terms' | 'privacy' | null;

const GOOGLE_GSI_SCRIPT_SRC = 'https://accounts.google.com/gsi/client';
let googleGsiLoadPromise: Promise<boolean> | null = null;

function getGoogleClientId(): string {
  return String(import.meta.env?.VITE_GOOGLE_CLIENT_ID || '').trim();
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

/**
 * 僅於使用者主動點擊「使用 Google 繼續」時才按需載入 Google Identity Services 腳本，
 * 避免未登入首屏自動請求 gsi/status 在非授權 origin 觸發 HTTP 403 與 Console Error。
 */
function loadGoogleIdentityScriptOnDemand(): Promise<boolean> {
  if (typeof window === 'undefined' || typeof document === 'undefined') {
    return Promise.resolve(false);
  }
  const existingGoogle = (window as any).google;
  if (existingGoogle?.accounts?.oauth2 || existingGoogle?.accounts?.id) {
    return Promise.resolve(true);
  }
  if (googleGsiLoadPromise) {
    return googleGsiLoadPromise;
  }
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

export function AuthPage() {
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [isRegisterMode, setIsRegisterMode] = useState(false);
  const [showPasswordField, setShowPasswordField] = useState(false);
  const [showPasswordText, setShowPasswordText] = useState(false);
  const [authError, setAuthError] = useState('');
  const [loading, setLoading] = useState(false);
  const [legalModal, setLegalModal] = useState<LegalModalKind>(null);
  const popupWindowRef = useRef<Window | null>(null);
  const ssoNonceRef = useRef<string | null>(null);
  const googleClientIdRef = useRef<string>(getGoogleClientId());
  const authConfigPromiseRef = useRef<Promise<string> | null>(null);
  const oneTapInitializedRef = useRef<boolean>(false);

  useEscapeKey(() => setLegalModal(null), legalModal !== null);

  const ensureRuntimeGoogleClientId = async (): Promise<string> => {
    const buildTime = getGoogleClientId();
    if (buildTime) {
      googleClientIdRef.current = buildTime;
      return buildTime;
    }
    if (googleClientIdRef.current) {
      return googleClientIdRef.current;
    }
    if (!authConfigPromiseRef.current) {
      authConfigPromiseRef.current = ApiService.getAuthConfig()
        .then((cfg) => {
          const resolved = String(cfg?.googleClientId || '').trim();
          if (resolved) {
            googleClientIdRef.current = resolved;
          }
          return resolved;
        })
        .catch(() => '');
    }
    return authConfigPromiseRef.current;
  };

  // 僅監聽來自 SSO 彈窗的回傳事件（絕不在首屏 mount 自動拉取 gsi/client 或呼叫 prompt()）
  useEffect(() => {
    const handleAuthMessage = (event: MessageEvent) => {
      if (event.origin !== window.location.origin) return;
      if (popupWindowRef.current && event.source !== popupWindowRef.current) return;
      const expectedNonce = ssoNonceRef.current;
      if (
        !expectedNonce ||
        typeof event.data?.nonce !== 'string' ||
        event.data.nonce !== expectedNonce
      ) {
        return;
      }

      if (event.data?.type === 'SSO_SUCCESS') {
        const { token, user, workspaceId } = event.data;
        if (
          typeof token !== 'string' ||
          token.length === 0 ||
          !user ||
          typeof user !== 'object' ||
          typeof user.email !== 'string' ||
          user.email.trim().length === 0 ||
          typeof workspaceId !== 'string' ||
          workspaceId.length === 0
        ) {
          return;
        }
        ssoNonceRef.current = null;
        popupWindowRef.current = null;
        setAuthSession(token, user, workspaceId);
      } else if (event.data?.type === 'SSO_USE_PASSWORD') {
        ssoNonceRef.current = null;
        popupWindowRef.current = null;
        if (typeof event.data.email === 'string' && event.data.email.trim()) {
          setEmail(event.data.email.trim());
        }
        setShowPasswordField(true);
        setIsRegisterMode(false);
        setAuthError('');
        authNoticeMessage.value = null;
      }
    };

    window.addEventListener('message', handleAuthMessage);
    // 僅靜默預讀同源執行期 Google Client ID（絕不在首屏載入外部 gsi/client 或呼叫 prompt()）
    if (!getGoogleClientId()) {
      void ensureRuntimeGoogleClientId();
    }
    return () => {
      window.removeEventListener('message', handleAuthMessage);
      ssoNonceRef.current = null;
      popupWindowRef.current = null;
      authNoticeMessage.value = null;
    };
  }, []);

  // 點擊「繼續」提交郵件或密碼
  const handleSubmit = async (e?: Event) => {
    if (e) e.preventDefault();
    if (!email.trim()) return;

    if (!showPasswordField) {
      setShowPasswordField(true);
      setAuthError('');
      authNoticeMessage.value = null;
      return;
    }

    if (!password.trim()) {
      setAuthError('請輸入密碼以繼續');
      return;
    }

    setLoading(true);
    setAuthError('');
    authNoticeMessage.value = null;

    try {
      let res;
      if (isRegisterMode) {
        res = await ApiService.register(email.trim(), password);
      } else {
        res = await ApiService.login(email.trim(), password);
      }

      if (res.code === 0 && res.data) {
        setAuthSession(res.data.token, res.data.user, res.data.workspaceId);
      } else {
        setAuthError(res.error || '認證失敗，請檢查帳號密碼');
      }
    } catch (err: any) {
      setAuthError(err.message || '連線伺服器失敗，請確認後端已啟動');
    } finally {
      setLoading(false);
    }
  };

  // 開啟 500x650 獨立原生彈窗，進行後備/引導登入（附帶一次性高熵 Nonce 防偽造 postMessage）
  const openFallbackPopup = (provider: SSOProvider) => {
    const width = 500;
    const height = 650;
    const left = Math.round(window.screenX + (window.outerWidth - width) / 2);
    const top = Math.round(window.screenY + (window.outerHeight - height) / 2.5);

    const nonce = generateSsoNonce();
    ssoNonceRef.current = nonce;
    const popupUrl = `/auth/sso/popup?provider=${encodeURIComponent(provider)}&sso_popup=true&nonce=${encodeURIComponent(nonce)}`;
    const popup = window.open(
      popupUrl,
      `${provider}_auth_popup`,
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

  // 點擊第三方登入 (Google / Apple / Microsoft)：僅在真實互動時按需載入 GSI 並驗證
  const handleSSOClick = async (provider: SSOProvider) => {
    setAuthError('');
    authNoticeMessage.value = null;

    if (provider === 'google') {
      const clientId = await ensureRuntimeGoogleClientId();
      if (clientId && !(window as any).google?.accounts) {
        await loadGoogleIdentityScriptOnDemand();
      }
      const google = (window as any).google;

      // 1. 若 Google 官方 oauth2 Client 可用，點擊直接拉起 Google 官方帳號選擇視窗
      if (clientId && google?.accounts?.oauth2) {
        try {
          const tokenClient = google.accounts.oauth2.initTokenClient({
            client_id: clientId,
            scope: 'openid email profile',
            callback: async (tokenResponse: any) => {
              if (tokenResponse && tokenResponse.access_token) {
                setLoading(true);
                setAuthError('');
                authNoticeMessage.value = null;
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
                    const res = await ApiService.ssoLogin(
                      'google',
                      userInfo.email,
                      userInfo.name || userInfo.email.split('@')[0],
                      userInfo.picture,
                      { accessToken: tokenResponse.access_token }
                    );
                    if (res.code === 0 && res.data) {
                      setAuthSession(res.data.token, res.data.user, res.data.workspaceId);
                      return;
                    }
                    setAuthError(res.error || 'Google 帳戶驗證失敗，請稍後再試');
                    return;
                  }
                  setAuthError('無法解析 Google 帳戶資訊');
                } catch (err: any) {
                  setAuthError(err.message || '連線 Google 獲取帳戶資訊失敗');
                } finally {
                  setLoading(false);
                }
              } else if (tokenResponse?.error && tokenResponse.error !== 'access_denied') {
                setAuthError(`Google 授權未完成: ${tokenResponse.error}`);
              }
            },
            error_callback: () => {
              openFallbackPopup('google');
            },
          });

          tokenClient.requestAccessToken();
          return;
        } catch {
          // 降級至帳號 ID 提示或輔助彈窗
        }
      }

      // 2. 若 accounts.id 可用，按需初始化並調用帳號選擇提示
      if (clientId && google?.accounts?.id) {
        try {
          if (!oneTapInitializedRef.current) {
            oneTapInitializedRef.current = true;
            google.accounts.id.initialize({
              client_id: clientId,
              auto_select: false,
              cancel_on_tap_outside: true,
              callback: async (response: any) => {
                if (response?.credential) {
                  setLoading(true);
                  setAuthError('');
                  authNoticeMessage.value = null;
                  try {
                    const res = await ApiService.googleLogin(response.credential);
                    if (res.code === 0 && res.data) {
                      setAuthSession(res.data.token, res.data.user, res.data.workspaceId);
                    } else {
                      setAuthError(res.error || 'Google 憑證驗證失敗');
                    }
                  } catch (err: any) {
                    setAuthError(err.message || '連線 Google 驗證失敗');
                  } finally {
                    setLoading(false);
                  }
                }
              },
            });
          }
          google.accounts.id.prompt((notification: any) => {
            if (notification?.isNotDisplayed?.() || notification?.isSkippedMoment?.()) {
              openFallbackPopup('google');
            }
          });
          return;
        } catch {
          oneTapInitializedRef.current = false;
        }
      }
    }

    // 後備登入視窗
    openFallbackPopup(provider);
  };

  return (
    <main class="nui-auth-page">
      {/* 雙主題柔和極光氛圍層（保留 .nui-auth-aurora 與 .aurora-grid-overlay 並降噪為溫潤微光） */}
      <div class="nui-auth-aurora" aria-hidden="true">
        <div class="aurora-glow aurora-glow--emerald" />
        <div class="aurora-glow aurora-glow--cyan" />
        <div class="aurora-glow aurora-glow--violet" />
        <div class="aurora-grid-overlay" />
        <div class="aurora-vignette" />
      </div>

      {/* D5：桌面 >=880px 對稱雙欄 28px 呼吸卡片，以下自動單欄 */}
      <div class="nui-auth-card">
        <div class="nui-auth-card__top-beam" aria-hidden="true" />

        {/* 左欄：品牌視覺與引導敘事 */}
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
                    authNoticeMessage.value = null;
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
                    authNoticeMessage.value = null;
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
                    authNoticeMessage.value = null;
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
                <AuthSparkleIcon />
              </span>
              <span>語意知識圖譜與 Glow AI 深度知識庫協作</span>
            </li>
            <li>
              <span class="nui-auth-highlights__icon" aria-hidden="true">
                <AuthCheckIcon />
              </span>
              <span>本地優先離線快取與即時雲端同步</span>
            </li>
            <li>
              <span class="nui-auth-highlights__icon" aria-hidden="true">
                <AuthCheckIcon />
              </span>
              <span>雙向連結筆記、任務排程與團隊共享空間</span>
            </li>
          </ul>
        </div>

        {/* 右欄：表單輸入、全膠囊行動鈕與 Google SSO */}
        <div class="nui-auth-card__form-col">
          {/* 錯誤或憑證過期提示 */}
          {(authError || authNoticeMessage.value) && (
            <div class="nui-auth-error-banner" role="alert">
              {authError || authNoticeMessage.value}
            </div>
          )}

          {/* 核心輸入表單 */}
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

            {/* 密碼輸入框 */}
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
                      authNoticeMessage.value = null;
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

            {/* 全膠囊主行動按鈕 */}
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

          {/* 「或」分隔標記 */}
          <div class="nui-auth-divider">
            <span>或</span>
          </div>

          {/* 第三方 SSO 按鈕組 */}
          <div class="nui-auth-sso-group">
            <button
              type="button"
              class="nui-auth-sso-btn"
              onClick={() => handleSSOClick('google')}
              disabled={loading}
            >
              <span class="sso-icon">
                <svg width="18" height="18" viewBox="0 0 24 24" aria-hidden="true">
                  <path
                    fill="#4285F4"
                    d="M23.745 12.27c0-.7-.06-1.4-.19-2.07H12v4.51h6.6c-.29 1.52-1.14 2.82-2.4 3.68v3.05h3.88c2.27-2.09 3.66-5.17 3.66-9.17z"
                  />
                  <path
                    fill="#34A853"
                    d="M12 24c3.24 0 5.95-1.08 7.93-2.91l-3.88-3.05c-1.08.72-2.45 1.16-4.05 1.16-3.12 0-5.77-2.1-6.72-4.93H1.25v3.15C3.26 21.36 7.33 24 12 24z"
                  />
                  <path
                    fill="#FBBC05"
                    d="M5.28 14.27c-.25-.72-.38-1.49-.38-2.27s.13-1.55.38-2.27V6.58H1.25C.45 8.18 0 9.99 0 12s.45 3.82 1.25 5.42l4.03-3.15z"
                  />
                  <path
                    fill="#EA4335"
                    d="M12 4.75c1.77 0 3.35.61 4.6 1.8l3.42-3.42C17.95 1.19 15.24 0 12 0 7.33 0 3.26 2.64 1.25 6.58l4.03 3.15c.95-2.83 3.6-4.98 6.72-4.98z"
                  />
                </svg>
              </span>
              <span class="sso-label">使用 Google 繼續</span>
            </button>
          </div>

          {/* 底部條款與安全宣告（實體可互動按鈕開啟條款說明，零假死連結） */}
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
              <a
                href="https://policies.google.com/terms"
                target="_blank"
                rel="noopener noreferrer"
              >
                使用條款
              </a>{' '}
              和{' '}
              <a
                href="https://policies.google.com/privacy"
                target="_blank"
                rel="noopener noreferrer"
              >
                隱私政策
              </a>
            </p>
          </div>
        </div>
      </div>

      {/* 條款與隱私政策精簡說明彈窗 */}
      {legalModal && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="nui-auth-legal-dialog-title"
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
            <h2
              id="nui-auth-legal-dialog-title"
              style={{ margin: '0 0 12px', fontSize: '1.15rem', fontWeight: 700 }}
            >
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
