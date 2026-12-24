(function () {
  var stored = 'light';
  try {
    var raw = localStorage.getItem('nraft_theme');
    if (raw === 'light' || raw === 'dark' || raw === 'system') {
      stored = raw;
    }
  } catch (e) {}

  try {
    var isDark =
      stored === 'dark' ||
      (stored === 'system' &&
        typeof window !== 'undefined' &&
        typeof window.matchMedia === 'function' &&
        window.matchMedia('(prefers-color-scheme: dark)').matches);
    var resolved = isDark ? 'dark' : 'light';
    var shellBg = isDark ? '#1E1F20' : '#F0F4F9';

    var meta = document.querySelector('meta[name="color-scheme"]');
    if (meta) {
      meta.setAttribute('content', stored === 'system' ? 'light dark' : isDark ? 'dark' : 'only light');
    }
    var themeColorMeta = document.querySelector('meta[name="theme-color"]');
    if (themeColorMeta) {
      themeColorMeta.setAttribute('content', shellBg);
    }
    var appleStatusBarMeta = document.querySelector('meta[name="apple-mobile-web-app-status-bar-style"]');
    if (appleStatusBarMeta) {
      appleStatusBarMeta.setAttribute('content', isDark ? 'black-translucent' : 'default');
    }

    var root = document.documentElement;
    root.setAttribute('data-theme', stored);
    root.setAttribute('data-resolved-theme', resolved);
    if (isDark) {
      root.style.colorScheme = 'dark';
    } else {
      root.style.colorScheme = 'light';
      root.style.colorScheme = 'only light';
    }
    root.style.backgroundColor = shellBg;
    root.classList.toggle('dark-theme', isDark);
    root.classList.toggle('light-theme', !isDark);

    var applyBodyTheme = function () {
      if (!document.body) return;
      var darkNow = document.documentElement.classList.contains('dark-theme');
      document.body.classList.toggle('dark-theme', darkNow);
      document.body.classList.toggle('light-theme', !darkNow);
      document.body.style.backgroundColor = darkNow ? '#1E1F20' : '#F0F4F9';
    };

    if (document.body) {
      applyBodyTheme();
    } else if (typeof document.addEventListener === 'function') {
      document.addEventListener('DOMContentLoaded', applyBodyTheme, { once: true });
    }
  } catch (e) {}
})();
