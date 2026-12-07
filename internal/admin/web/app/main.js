// RF4 管理后台入口：登录、框架、导航。各页面按需加载。
// 视觉与结构以演示页 RF4-管理工作台.html v177 为准：
// body 直接是两列网格（aside.rail + main），页面顶部是照片横幅 hero，下面是 .work 双栏。
import { h, $, api, post, icon, getToken, setToken, onAuth, route, render, navigate, replaceHash, toast, errText, parseHash, setHeroStats, loginDialog, reloadPage } from './core.js';
import { t, tr } from './i18n.js';

// 保留各页说明作为链接提示；常驻导航只展示图标与页名。
const NAV = [
  ['dashboard', t('admin.shell.overview'), t('admin.shell.status'), 'home'],
  ['players', t('admin.shell.player'), t('admin.shell.keepnet'), 'users'],
  ['shop', t('admin.shell.shop'), t('admin.shell.price'), 'store'],
  ['rules', t('admin.shell.bite'), t('admin.shell.t82'), 'water'],
  ['waters', t('admin.shell.waters'), t('admin.shell.waters_2'), 'map'],
  ['hooks', t('admin.shell.hook'), t('admin.shell.t86'), 'hook'],
  ['gear', '装备数值', '鱼竿渔轮 · 强度 · 刹车 · 传动比', 'hook'],
  ['bait', t('admin.shell.bait'), t('admin.shell.t88'), 'bait'],
  ['mail', t('admin.shell.mail'), t('admin.shell.t90'), 'mail'],
  ['tuning', t('admin.shell.tuning_2'), t('admin.shell.event'), 'sliders'],
  ['release', t('admin.shell.changelog'), t('admin.shell.version'), 'doc'],
  ['about', t('admin.shell.about'), t('admin.shell.desc'), 'info'],
  ['audit', t('admin.shell.audit'), t('admin.shell.times'), 'list'],
];
const PAGES = {
  dashboard: () => import('./pages/dashboard.js'),
  players: () => import('./pages/players.js'),
  accounts: async () => ({
    default: () => {
      replaceHash('#players/accounts');
      render();
      return [];
    },
  }),
  mail: () => import('./pages/mail.js'),
  rules: () => import('./pages/rules.js'),
  waters: () => import('./pages/waters.js'),
  bait: () => import('./pages/bait.js'),
  hooks: () => import('./pages/hooks.js'),
  gear: () => import('./pages/gear.js'),
  tuning: () => import('./pages/tuning.js'),
  shop: () => import('./pages/shop.js'),
  audit: () => import('./pages/audit.js'),
  release: () => import('./pages/docs.js').then((m) => ({ default: m.changelog })),
  about: () => import('./pages/docs.js').then((m) => ({ default: m.about })),
};
for (const [name, load] of Object.entries(PAGES)) {
  route(name, { render: async (params, scope) => {
    const page = await load();
    return scope.isCurrent() ? page.default(params, scope) : [];
  } });
}

// 模块预取：左栏指到哪一条就把那页先下好，点下去不再等 import。
// 全部预取一次之后（首次渲染后 900ms 空闲时）切换就只剩渲染耗时。
function warm(name) { const load = PAGES[name]; if (load) load().catch(() => {}); }
let warmedAll = false;
function warmAllLater() {
  if (warmedAll) return;
  warmedAll = true;
  const run = () => Object.keys(PAGES).forEach(warm);
  if (typeof requestIdleCallback === 'function') requestIdleCallback(run, { timeout: 2500 });
  else setTimeout(run, 900);
}

const BUILD = 'v1.9';
let me = null;
let stats = null;

export function buildLabel() { return BUILD; }
function portNow() { return location.port && location.port !== '80' ? location.port : '9500'; }

function brand() {
  return h('div', { class: 'brand' },
    h('b', { text: 'RF4' }),
    h('span', { text: t('admin.shell.admin_2') }),
    h('em', { text: BUILD + t('admin.shell.local') + portNow() }));
}

// 左栏：照片长条 + 品牌 + 总类导航 + 底部主题/账号。
function rail() {
  const nav = h('nav', { id: 'rail', 'aria-label': t('admin.shell.t101') });
  const toggle = h('button', { id: 'navToggle', type: 'button', 'aria-controls': 'rail railFoot',
    'aria-expanded': 'false', onclick: () => toggle.setAttribute('aria-expanded', String(toggle.getAttribute('aria-expanded') !== 'true')) },
    icon('list', 18), t('admin.shell.t102'));
  NAV.forEach(([key, label, sub, ic]) => {
    nav.append(h('a', { href: '#' + key, title: sub, dataset: { route: key }, onpointerenter: () => warm(key), onfocus: () => warm(key),
      onclick: () => { if (location.hash === '#' + key) closeNavigation(); } },
      h('span', { class: 'cat', 'aria-hidden': 'true' }, icon(ic)),
      h('span', { class: 'txt' }, h('b', { text: label }))));
  });
  const signedIn = !!getToken();
  const accountAction = signedIn ? t('admin.shell.logout') : t('admin.shell.login_10');
  return h('aside', { class: 'rail', id: 'workspaceRail', onkeydown: (e) => {
    if (e.key === 'Escape' && toggle.getAttribute('aria-expanded') === 'true') closeNavigation();
  } },
    h('div', { class: 'railband' }),
    brand(),
    h('div', { class: 'mobile-nav' }, h('b', { text: 'RF4' }), h('span', { id: 'mobilePage' }), toggle),
    nav,
    h('div', { class: 'rail-foot', id: 'railFoot' },
      h('div', { class: 'who' },
        h('span', { text: signedIn ? (me?.username || t('admin.shell.admin_3')) : t('admin.shell.login_8') }),
        h('button', { class: 'who-out', type: 'button', title: accountAction, onclick: signedIn ? logout : () => loginDialog() },
          icon('logout', 15), accountAction))));
}

function closeNavigation() {
  const toggle = $('#navToggle');
  if (toggle?.getAttribute('aria-expanded') !== 'true') return;
  toggle.setAttribute('aria-expanded', 'false');
  if (toggle.offsetWidth) toggle.focus();
}

function inFrame() { try { return window.top !== window.self; } catch (e) { return false; } }

// ---- 顶部条：面包屑 + 版本戳 + 刷新 ----
function topBar() {
  const key = 'rf4.rail.collapsed';
  let collapsed = false;
  try { collapsed = localStorage.getItem(key) === '1'; } catch {}
  const toggle = h('button', { type: 'button', id: 'railToggle', class: 'ghost', 'aria-controls': 'workspaceRail', onclick: () => {
    collapsed = !collapsed;
    try { localStorage.setItem(key, collapsed ? '1' : '0'); } catch {}
    sync();
  } });
  function sync() {
    document.body.classList.toggle('rail-collapsed', collapsed);
    const action = collapsed ? t('admin.shell.t107') : t('admin.shell.t108');
    toggle.setAttribute('aria-expanded', String(!collapsed));
    toggle.setAttribute('aria-label', action);
    toggle.title = action;
    toggle.replaceChildren(icon(collapsed ? 'list' : 'back', 18));
  }
  sync();
  return h('div', { class: 'top' },
    h('div', { class: 'crumb', id: 'crumb' },
      toggle,
      h('span', { text: 'RF4' }), h('i', { text: '/' }), h('span', { id: 'crumbGroup', text: t('admin.shell.overview') })),
    h('div', { class: 'tools' },
      // 在控制中心的 iframe 里才出现「回控制中心」，单独打开 /admin/ 时不打扰
      inFrame() ? h('a', { class: 'ghost back-home', href: '/', target: '_top', text: t('admin.shell.control') }) : null,
      h('span', { id: 'stamp', text: t('admin.shell.local_2') + portNow() + ' · ' + BUILD }),
      getToken() ? null : h('button', { class: 'ghost', id: 'loginBtn', type: 'button', onclick: () => loginDialog(), text: t('admin.shell.login_10') }),
      h('button', { class: 'ghost', id: 'reload', type: 'button', onclick: reloadPage, text: t('admin.shell.refresh') })));
}

function pageFoot() {
  return h('footer', { class: 'pagefoot' },
    h('span', { text: t('admin.shell.server_3') }),
    h('span', { text: t('admin.shell.audit_2') }));
}

function setCrumb(name) {
  const item = NAV.find(([k]) => k === name);
  const g = $('#crumbGroup');
  if (g) g.textContent = item ? item[1] : t('admin.shell.overview');
  const mobile = $('#mobilePage');
  if (mobile) mobile.textContent = item ? item[1] : t('admin.shell.overview');
  // 换页时清掉上一页留下的末级（二级页签名），避免面包屑挂错分类。
  const c = document.getElementById('crumb');
  if (c) c.querySelectorAll('i.tail,b').forEach((n) => n.remove());
  document.documentElement.dataset.route = name;
}

document.addEventListener('rf4:route', (e) => {
  for (const a of document.querySelectorAll('#rail a')) {
    if (a.dataset.route === e.detail.name) a.setAttribute('aria-current', 'page');
    else a.removeAttribute('aria-current');
  }
  closeNavigation();
  setCrumb(e.detail.name);
});

// ---- 主题 ----
const THEMES = [['system', t('admin.shell.t118')], ['light', t('admin.shell.t119')], ['dark', t('admin.shell.t120')]];
const THEME_KEY = 'rf4.theme';
const themeLabel = (v) => (THEMES.find(([k]) => k === v) || THEMES[0])[1];

// 只认这三个值；存储被写坏时回落到「跟随系统」。
function savedTheme() {
  try {
    const v = localStorage.getItem(THEME_KEY);
    return THEMES.some(([k]) => k === v) ? v : 'system';
  } catch (e) { return 'system'; }
}

// 主题只作用于 <html data-theme>。
// 「跟随系统」时也设置 data-theme（light 或 dark），
// 这样 CSS 中所有 html[data-theme=dark/light] 的覆盖规则都能命中，
// 不会出现"硬编码浅色背景 + light-dark() 自动选的浅色文字"这类对比度灾难。
function applyThemeAttr(v) {
  const root = document.documentElement;
  if (v === 'system') {
    const prefersDark = window.matchMedia('(prefers-color-scheme: dark)').matches;
    root.dataset.theme = prefersDark ? 'dark' : 'light';
  } else {
    root.dataset.theme = v;
  }
}
// 只改页面状态，不碰任何节点：这样没挂进 DOM 的控件也能先算好文案。
function applyThemeState(v) {
  applyThemeAttr(v);
  try { localStorage.setItem(THEME_KEY, v); } catch (e) {}
}

// 系统主题变化时，如果当前是"跟随系统"，自动同步 data-theme。
// 这样用户不切回主题菜单也能看到界面随系统切换。
function installSystemThemeListener() {
  try {
    const mql = window.matchMedia('(prefers-color-scheme: dark)');
    const handler = () => {
      if (savedTheme() === 'system') applyThemeAttr('system');
    };
    if (mql.addEventListener) mql.addEventListener('change', handler);
    else mql.addListener(handler); // 老浏览器兜底
  } catch (e) {}
}

// 启动即恢复：主题挂在文档根上，不该等某个页面渲染才生效。
// 之前只有总览页的 themeMenu() 会写这个属性，所以在别的路由刷新会丢主题、
// 必须回一次总览才恢复正常。这里在首次 render 之前统一应用一次。
applyThemeAttr(savedTheme());
installSystemThemeListener();
// 把某个值画到具体的按钮/菜单上（不按 id 全局找，页面重渲染时旧节点已经不在文档里了）。
function paintTheme(v, btn, menu) {
  const now = btn && btn.querySelector('#themeNow');
  if (now) now.textContent = themeLabel(v);
  if (menu) for (const li of menu.children) {
    const on = li.dataset.v === v;
    li.setAttribute('aria-selected', String(on));
    li.tabIndex = on ? 0 : -1;
  }
  if (btn) btn.dataset.theme = v;
}
function applyTheme(v) {
  applyThemeState(v);
  const btn = $('#themeBtn');
  paintTheme(v, btn, $('#themeMenu'));
  if (btn) btn.dispatchEvent(new CustomEvent('rf4:themechange', { detail: { value: v }, bubbles: false }));
}

// 主题切换挂在页面主操作行（「控制中心 →」旁边），不再占顶栏或左栏。
// 这里只产出控件，挂到哪由 pageHead 的 actions 决定。
export function themeMenu() {
  let saved = savedTheme();
  if (!THEMES.some(([k]) => k === saved)) saved = 'system';

  const itemFor = (v, label) => h('li', {
    role: 'option', dataset: { v }, tabindex: -1, 'aria-selected': 'false',
    onclick: (ev) => { ev.stopPropagation(); applyTheme(v); close(); btn.focus(); },
  }, label);

  const menu = h('ul', {
    id: 'themeMenu', class: 'theme-menu', role: 'listbox', 'aria-label': t('admin.shell.theme'),
    hidden: true,
    onkeydown: (ev) => {
      const items = [...menu.children];
      const at = items.indexOf(document.activeElement);
      if (ev.key === 'ArrowDown' || ev.key === 'ArrowUp') {
        ev.preventDefault();
        const step = ev.key === 'ArrowDown' ? 1 : -1;
        const next = items[(at + step + items.length) % items.length] || items[0];
        next.focus();
      } else if (ev.key === 'Home' || ev.key === 'End') {
        ev.preventDefault();
        (ev.key === 'Home' ? items[0] : items[items.length - 1]).focus();
      } else if (ev.key === 'Enter' || ev.key === ' ') {
        if (at < 0) return;
        ev.preventDefault();
        items[at].click();
      } else if (ev.key === 'Escape') {
        ev.preventDefault();
        close();
        btn.focus();
      } else if (ev.key === 'Tab') {
        close();
      }
    },
  }, ...THEMES.map(([v, label]) => itemFor(v, label)));

  // 顶带上的祖先节点带 filter/overflow，fixed 会被它们当成包含块、位置算歪，
  // 所以菜单不留在原地：挂到 body 上，按按钮实测坐标摆到它下面。
  // 每页渲染都会重建一次，先把旧的摘掉，避免 body 上越堆越多。
  for (const old of document.querySelectorAll('.theme-menu')) old.remove();
  document.body.appendChild(menu);
  const place = () => {
    const r = btn.getBoundingClientRect();
    menu.style.position = 'fixed';
    menu.style.left = Math.round(r.left) + 'px';
    menu.style.top = Math.round(r.bottom + 8) + 'px';
  };
  const close = () => {
    menu.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
  };
  const open = () => {
    place();
    menu.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    const cur = menu.querySelector('li[aria-selected="true"]') || menu.children[0];
    if (cur) cur.focus();
  };

  const btn = h('button', {
    id: 'themeBtn', type: 'button', class: 'theme-pick', 'aria-haspopup': 'listbox',
    'aria-expanded': 'false', 'aria-controls': 'themeMenu', title: t('admin.shell.theme'),
    onclick: (e) => {
      e.stopPropagation();
      if (menu.hidden) open(); else close();
    },
    onkeydown: (e) => {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') { e.preventDefault(); if (menu.hidden) open(); }
    },
  }, h('span', { class: 'tb-lab', text: t('admin.shell.theme_3') }), h('span', { id: 'themeNow', text: themeLabel(saved) }));

  // 按钮此刻还没挂进文档，paintTheme 直接对齐这两个本地节点，
  // 否则回到总览时按钮文案会退回默认值（localStorage 已经是新主题）。
  applyThemeState(saved);
  paintTheme(saved, btn, menu);

  const wrap = h('div', { class: 'tselect theme-inline' }, btn);
  if (!window.__rf4ThemeOutside) {
    window.__rf4ThemeOutside = true;
    const hideAll = () => {
      for (const ul of document.querySelectorAll('.theme-menu')) ul.hidden = true;
      for (const b of document.querySelectorAll('#themeBtn')) b.setAttribute('aria-expanded', 'false');
    };
    document.addEventListener('click', (ev) => {
      if (ev.target.closest && ev.target.closest('.theme-menu, #themeBtn')) return;
      hideAll();
    });
    window.addEventListener('scroll', hideAll, { passive: true });
    window.addEventListener('resize', hideAll);
    document.addEventListener('keydown', (ev) => { if (ev.key === 'Escape') hideAll(); });
  }
  return wrap;
}

// ---- 更新提示 ----
function safeURL(u) {
  return typeof u === 'string' && (u.startsWith('https://github.com/') || u.startsWith('https://gh-proxy.com/https://github.com/')) ? u : '';
}
export function updateBanner(u, slotEl) {
  const slot = slotEl || $('#updateSlot');
  if (!slot) return;
  if (!u || !u.available) { slot.replaceChildren(); return; }
  const links = [
    [u.download_mirror_url, t('admin.shell.download'), 'primary'],
    [u.download_url, t('admin.shell.download_2'), ''],
    [u.channel === 'preview' ? '' : u.preview_download_mirror, t('admin.shell.t126'), 'ghost'],
    [u.notes_url, t('admin.shell.update_4'), 'ghost'],
  ].filter(([url]) => safeURL(url)).map(([url, label, kind]) => h('a', { class: 'pill ' + (kind === 'primary' ? 'ok' : ''), href: safeURL(url), target: '_blank', rel: 'noreferrer', text: label }));
  const dismiss = u.forced ? null : h('button', {
    class: 'ghost', text: t('admin.shell.version_2'), onclick: async () => {
      try {
        const r = await fetch('/api/update/dismiss', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ version: u.latest_version }) });
        if (!r.ok) throw new Error('HTTP ' + r.status);
        slot.replaceChildren();
      } catch (e) { toast(t('admin.shell.fail_2') + errText(e), 'bad'); }
    },
  });
  slot.replaceChildren(h('div', { class: 'upd', style: { margin: '0 0 14px' } },
    h('b', { text: u.forced ? t('admin.shell.t130') : t('admin.shell.version_3') }),
    h('span', { class: 'ver', text: u.latest_version }),
    h('span', { class: 'hint', style: { margin: '0' }, text: t('admin.shell.t132') + (u.current_version || t('admin.shell.t133')) + (u.size_text ? t('admin.shell.update_5') + u.size_text : '') }),
    h('span', { class: 'sp' }),
    ...links,
    dismiss || null));
}

// ---- 公告条 ----
function noticeBar() {
  const K = [114, 70, 52, 35, 50, 48, 50, 54];
  const C = ['lNqYypOJ1a3co7Gu2oSL087G0', 'pmi3466lvuoy7K11KrYoKCV17', '+k0sn90J6n2IaPldKczI682ob', 'ar6yR2pKZ39jR25++1Iiilv6e', 'cmPUiJKU87XEjJTdiuh1AxoAA', 'wEDRnbXo7MCAANGcAQbAADRtv', 'N3BREKAQcER38CwLKxAwdBcgI', 'VBwcGAJHGtRIDAwcEQncCFAY='];
  const KEY = 'rf4.n0t1ce.v2';
  try { if (localStorage.getItem(KEY) === '1') return null; } catch (e) {}
  let txt = '';
  try {
    const raw = atob(C.join(''));
    let s = '';
    for (let i = 0; i < raw.length; i++) s += String.fromCharCode(raw.charCodeAt(i) ^ K[i % K.length]);
    try { txt = decodeURIComponent(escape(s)); } catch (e) { txt = s; }
  } catch (e) { return null; }
  if (!txt) return null;
  const p = txt.lastIndexOf('：');
  const msg = p > 0 ? [tr(txt.slice(0, p + 1)), h('b', { text: tr(txt.slice(p + 1)) })] : [tr(txt)];
  const bar = h('div', { class: 'notice-bar' }, h('span', {}, msg),
    h('button', { 'aria-label': t('admin.shell.close'), title: t('admin.shell.close'), onclick: () => { bar.remove(); try { localStorage.setItem(KEY, '1'); } catch (e) {} } }, icon('x', 16)));
  return bar;
}

// ---- 登录 ----
function loginView() {
  const user = h('input', { id: 'lu', autocomplete: 'username', required: true });
  const pass = h('input', { id: 'lp', type: 'password', autocomplete: 'current-password', required: true });
  const submit = h('button', { class: 'primary', style: { width: '100%' }, type: 'submit', text: t('admin.shell.login_10') });
  const err = h('p', { class: 'alert', hidden: true });
  const form = h('form', {
    class: 'login-card',
    onsubmit: async (e) => {
      e.preventDefault();
      submit.disabled = true;
      err.hidden = true;
      try {
        const d = await post('/api/login', { username: user.value, password: pass.value });
        setToken(d.token);
      } catch (ex) {
        err.hidden = false;
        err.textContent = ex.status === 401 || ex.status === 403 ? t('admin.shell.t138') : errText(ex);
      } finally { submit.disabled = false; }
    },
  },
  h('h1', { text: t('admin.shell.login_11') }),
  h('p', { class: 'lede', text: t('admin.shell.admin_4') }),
  err,
  h('label', { class: 'field' }, h('span', { text: t('admin.shell.t12') }), user),
  h('label', { class: 'field' }, h('span', { text: t('admin.shell.t13') }), pass),
  submit,
  h('p', { class: 'hint', html: t('admin.m3.t029') }));
  return h('div', { class: 'login' }, form);
}

async function boot() {
  const app = $('#app');
  me = null;
  if (getToken()) {
    try { me = await api('/api/me'); }
    catch (e) {
      if (e.status === 401 || e.status === 403) { setToken(''); }
      else if (!e.status) {
        app.replaceChildren(h('div', { class: 'login' }, h('p', { class: 'alert' }, t('admin.shell.admin_5') + errText(e))));
        return;
      }
    }
  }
  try { stats = await api('/api/dashboard'); } catch (e) { stats = null; }
  setHeroStats(stats);
  const notice = noticeBar();
  app.replaceChildren(
    rail(),
    h('main', {},
      topBar(),
      h('div', { id: 'view' }),
      h('div', { id: 'updateSlot' }),
      pageFoot(),
      h('div', { id: 'noticeSlot' }, notice || '')));
  updateBanner((me && me.update) || (stats && stats.update));
  render();
  warmAllLater();
}

export function logout() {
  setToken('');
}
onAuth(async signedIn => {
  if (!signedIn || !$('#view')) { boot(); return; }
  const session = getToken();
  const previousUser = me?.username;
  try { const user = await api('/api/me'); if (getToken() !== session) return; me = user; }
  catch (e) { if (getToken() !== session) return; }
  // 登录态变了要重取首页统计：hero 四个数字、「未登录时只显示数据库连接状态」
  // 横幅和更新提示都是按鉴权状态渲染的，只换侧栏身份会让界面停在登录前的样子。
  try { stats = await api('/api/dashboard'); } catch (e) { stats = null; }
  if (getToken() !== session) return;
  setHeroStats(stats);
  $('.rail .who')?.replaceWith(rail().querySelector('.who'));
  $('#loginBtn')?.remove();
  closeNavigation();
  updateBanner((me && me.update) || (stats && stats.update));
  // 总览页与只读的审计页需要整页重绘：审计页未登录时只渲染登录提示，不重建
  // DOM 会一直停在提示上。其余页面保持原地：邮件页与玩家页靠 rf4:login 恢复
  // 收件人和会话状态，六个带草稿保护的页面（mail/rules/shop/tuning/waters/zones）
  // 不能重建 DOM，否则未保存内容会丢。
  document.dispatchEvent(new Event('rf4:login'));
  const route = parseHash().name;
  if (route === 'dashboard' || route === 'audit') render();
  else if (route === 'players' && (!previousUser || me?.username !== previousUser)) render();
});
boot();
export function currentUser() { return me; }
export { parseHash };
