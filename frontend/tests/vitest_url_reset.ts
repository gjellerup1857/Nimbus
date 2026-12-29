import { afterEach } from 'vitest';

// 確保測試之間若開啟文件使 window.location.pathname 切換至 /doc/{id}，
// 離開測試時自動還原回根路徑 '/'，避免跨測試殘留路由狀態。
afterEach(() => {
  if (typeof window !== 'undefined' && window.location && window.location.pathname !== '/') {
    try {
      window.history.replaceState(null, '', '/');
    } catch {
      // 忽略非支援環境
    }
  }
});
