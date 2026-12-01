(() => {
  'use strict';
  const root = document.documentElement;
  const themeButton = document.querySelector('.theme-toggle');
  const setTheme = (theme) => {
    root.dataset.theme = theme;
    themeButton.setAttribute('aria-label', `Switch to ${theme === 'dark' ? 'light' : 'dark'} theme`);
    document.querySelector('meta[name="theme-color"]').content = theme === 'dark' ? '#141414' : '#fafafa';
  };
  try { const saved = localStorage.getItem('consize-website-theme'); if (saved === 'light' || saved === 'dark') setTheme(saved); } catch {}
  themeButton.addEventListener('click', () => {
    const theme = root.dataset.theme === 'dark' ? 'light' : 'dark';
    setTheme(theme);
    try { localStorage.setItem('consize-website-theme', theme); } catch {}
  });

  const menuButton = document.querySelector('.menu-toggle');
  const menu = document.querySelector('#mobile-nav');
  const closeMenu = () => { menu.hidden = true; menuButton.setAttribute('aria-expanded', 'false'); menuButton.setAttribute('aria-label', 'Open navigation'); };
  menuButton.addEventListener('click', () => {
    const opening = menu.hidden;
    menu.hidden = !opening;
    menuButton.setAttribute('aria-expanded', String(opening));
    menuButton.setAttribute('aria-label', opening ? 'Close navigation' : 'Open navigation');
  });
  document.querySelectorAll('.header a').forEach(a => a.addEventListener('click', closeMenu));
  document.addEventListener('keydown', e => { if (e.key === 'Escape' && !menu.hidden) { closeMenu(); menuButton.focus(); } });
  window.matchMedia('(min-width: 761px)').addEventListener('change', e => { if (e.matches) closeMenu(); });

  function wireTabs(selector, onSelect) {
    const tabs = [...document.querySelectorAll(selector)];
    const select = (tab) => { tabs.forEach(t => { const active = t === tab; t.setAttribute('aria-selected', String(active)); t.tabIndex = active ? 0 : -1; }); onSelect(tab); };
    tabs.forEach((tab, i) => {
      tab.addEventListener('click', () => select(tab));
      tab.addEventListener('keydown', e => {
        let next;
        if (e.key === 'ArrowRight') next = tabs[(i + 1) % tabs.length];
        if (e.key === 'ArrowLeft') next = tabs[(i - 1 + tabs.length) % tabs.length];
        if (e.key === 'Home') next = tabs[0];
        if (e.key === 'End') next = tabs[tabs.length - 1];
        if (next) { e.preventDefault(); select(next); next.focus(); }
      });
    });
  }
  wireTabs('[data-preview-tab]', tab => {
    document.querySelectorAll('.preview-panel').forEach(panel => { panel.hidden = panel.id !== tab.getAttribute('aria-controls'); });
  });

  const commands = {
    helm: { command: 'helm install consize \\\n  oci://ghcr.io/consize-oss/charts/consize \\\n  --version 0.2.0 \\\n  --namespace consize-system \\\n  --create-namespace', version: 'Release v0.2.0', note: 'Kubernetes and Helm required. Configure values and access before installing.' },
    sandbox: { command: 'docker run --rm -it \\\n  -p 3000:3000 -p 8080:8080 \\\n  ghcr.io/consize-oss/consize-sandbox:latest', version: 'Local exploration', note: 'Docker required. The sandbox contains example data and a demonstration workload. Open localhost:3000 after startup.' }
  };
  wireTabs('[data-install]', tab => {
    const value = commands[tab.dataset.install];
    document.querySelector('#command-text').textContent = value.command;
    document.querySelector('#install-version').textContent = value.version;
    document.querySelector('#install-note').textContent = value.note;
    document.querySelector('#install-command').setAttribute('aria-labelledby', tab.id);
  });
  let resetCopy;
  document.querySelector('#copy-command').addEventListener('click', async () => {
    const text = document.querySelector('#command-text').textContent;
    const buttonLabel = document.querySelector('#copy-command span');
    const status = document.querySelector('#copy-status');
    try {
      await navigator.clipboard.writeText(text);
      buttonLabel.textContent = 'Copied'; status.textContent = 'Installation command copied.';
      clearTimeout(resetCopy); resetCopy = setTimeout(() => { buttonLabel.textContent = 'Copy'; status.textContent = ''; }, 2400);
    } catch {
      status.textContent = 'Clipboard unavailable. Select and copy the command directly.';
      const selection = window.getSelection(); const range = document.createRange();
      range.selectNodeContents(document.querySelector('#command-text')); selection.removeAllRanges(); selection.addRange(range);
    }
  });
  document.querySelector('#year').textContent = String(new Date().getFullYear());
})();
