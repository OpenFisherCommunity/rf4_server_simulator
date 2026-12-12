import { t } from '../i18n.js';
// 玩家：顶上选人，下面按二级页签看和改这个人的一切。
import {
  h, api, apiList, post, icon, toast, errText, pageHead, pageTabs, work, ib, h2s, h3s, hint, note, kv, bullets, pill, callout, badge,
  empty, btn, loading, Form, savebar,
  searchBox, debounce, confirmDialog, sidePage, fmt, timeText, relTime, navigate, segmented, hideSavebar, replaceHash, render, setCrumbTail,
  getToken, loginDialog,
} from '../core.js';
import { itemIcon } from '../widgets.js';
import {
  accountsTab, openCreateAccountDialog, openResetPasswordDialog, toggleAccountStatus, deleteAccountWithConfirm,
} from './accounts.js';

const TABS = [
  ['profile', t('admin.players.t605')],
  ['items', t('admin.players.t606')],
  ['keepnet', t('admin.players.keepnet')],
  ['records', t('admin.players.fish')],
  ['skills', t('admin.players.skill')],
  ['mail', t('admin.players.t610')],
  ['accounts', t('admin.accounts.title')],
];
const GRADE = [t('admin.players.t611'), t('admin.players.t612'), t('admin.players.t613'), t('admin.players.t614'), t('admin.players.t615')];
const cents = (v) => (Number(v || 0) / 100).toFixed(2).replace(/\.00$/, '');
let QUERY = '';

export default async function players(params, scope) {
  const [uidParam, tabParam] = params;
  const routeHash = location.hash;
  const isCurrent = () => scope.isCurrent() && location.hash === routeHash;
  if (!getToken()) {
    // 玩家数据不对未登录访客下发；其余页面都能直接看。
    return [
      pageHead(t('admin.players.player'), t('admin.players.view')),
      work([
        h2s(t('admin.players.login')),
        hint(t('admin.m3.t041')),
        h('div', { style: { marginTop: '14px' } }, btn(t('admin.players.login_2'), () => loginDialog(), 'primary')),
        h('p', { class: 'hint', style: { marginTop: '12px' }, text: t('admin.players.control') }),
      ], ib(t('admin.players.t622'), null, hint(t('admin.players.player_3')))),
    ];
  }
  const isAccountsAlias = uidParam === 'accounts';
  const tab = isAccountsAlias ? 'accounts' : (TABS.some(([k]) => k === tabParam) ? tabParam : 'profile');
  const tabLabel = (TABS.find(([k]) => k === tab) || [])[1];

  let list = [], listError = '', request = 0;
  let expired = false;
  const loadList = async (background = false) => {
    const id = ++request;
    try {
      const rows = await apiList('/api/players?q=' + encodeURIComponent(QUERY), { preserveSession: background });
      if (id === request) { list = rows; listError = ''; }
    } catch (e) { if (id === request) { listError = errText(e); if (background && e.status === 401) expired = true; } }
  };
  await loadList();
  if (!isCurrent()) return [];
  const uid = isAccountsAlias ? (list[0] ? String(list[0].uid) : '') : (uidParam || (list[0] ? String(list[0].uid) : ''));
  if (!uidParam && !isAccountsAlias && uid) { navigate('players', uid, tab); return []; }

  const whoRow = h('div', { class: 'whorow', role: 'group', 'aria-label': t('admin.players.player_4') });
  const presence = row => {
    const state = listError || row?.online_known === false || typeof row?.online !== 'boolean' ? 'unknown' : row.online ? 'online' : 'offline';
    return h('span', { class: 'player-presence', dataset: { state }, text: {online:t('admin.players.online'), offline:t('admin.players.offline'), unknown:t('admin.players.status')}[state] });
  };
  const drawWho = () => {
    const focused = whoRow.contains(document.activeElement) ? document.activeElement.dataset.uid : null;
    const shown = list.slice(0, 16);
    whoRow.replaceChildren(...[
      shown.length ? h('div', { class: 'seg player-roster' }, ...shown.map((p2) => {
        const sub = 'UID ' + p2.uid + (p2.account_username ? ' · @' + p2.account_username : '');
        return h('button', {
          type: 'button', dataset: {uid: p2.uid}, 'aria-pressed': String(String(p2.uid) === String(uid)),
          class: String(p2.uid) === String(uid) ? 'roster-option on' : 'roster-option',
          onclick: () => { if (String(p2.uid) !== String(uid)) navigate('players', p2.uid, tab); },
        }, h('span', { class:'player-identity' }, h('strong', {text:p2.name, title:p2.name}), h('small', { text:sub, title:sub })),
        h('span', {class:'roster-level', text:`Lv.${p2.level}`}), h('span', {class:'roster-state'}, presence(p2), p2.banned ? h('small',{text:t('admin.players.t628')}) : null),
        h('span', {class:'roster-mark', 'aria-hidden':'true'}, String(p2.uid) === String(uid) ? icon('check',16) : null));
      }))
        : h('span', { class: 'hint', text: listError ? t('admin.players.roster_error', { error: listError }) : QUERY ? t('admin.players.none') : t('admin.players.none_2') }),
      list.length > shown.length ? h('span', { class: 'hint', text: t('admin.players.roster_count', { count: list.length }) }) : null,
    ].filter(Boolean));
    if (focused) [...whoRow.querySelectorAll('button')].find(b => b.dataset.uid === focused)?.focus({preventScroll:true});
  };
  drawWho();

  let refreshPresence = () => {};
  const search = searchBox(t('admin.players.search_2'), debounce((v) => { QUERY = v; loadList().then(() => { drawWho(); refreshPresence(); }); }, 260), QUERY);
  search.querySelector('input').setAttribute('aria-label',t('admin.players.search_2'));
  const createAccountBtn = btn(t('admin.accounts.create'), () => openCreateAccountDialog({
    onCreated: () => { QUERY = ''; if (isCurrent()) render(); },
    onManageProfile: (created) => navigate('players', created.userid, 'profile'),
  }), 'primary sm', { icon: 'plus' });
  const searchRow = h('div', { class: 'roster-toolbar' },
    h('h3', { text: t('admin.players.switch') }),
    h('div', { class: 'roster-actions' }, search, createAccountBtn));

  const tabsEl = pageTabs(TABS, tab, (k) => {
    if (k === 'accounts') { if (uid) navigate('players', uid, 'accounts'); else navigate('players', 'accounts'); return; }
    if (uid) navigate('players', uid, k);
    else navigate('players');
  });
  setCrumbTail(tabLabel);

  if (tab === 'accounts') {
    const accountsWork = await accountsTab({
      onOpenPlayer: (targetUid) => navigate('players', targetUid, 'profile'),
      onChanged: () => { if (isCurrent()) loadList(); },
    });
    if (!isCurrent()) return [];
    return [
      pageHead(t('admin.players.player'), t('admin.players.view')),
      tabsEl,
      accountsWork,
    ];
  }

  let p = null;
  if (uid) { try { p = await api('/api/players/detail?uid=' + encodeURIComponent(uid)); } catch (e) { p = null; } }
  if (!isCurrent()) return [];

  if (!p) {
    return [
      pageHead(t('admin.players.player'), t('admin.players.view')),
      tabsEl,
      work([searchRow, whoRow, h('div', { style: { marginTop: '18px' } }, callout(uid ? 'bad' : 'info', uid ? t('admin.players.player_7') : t('admin.players.player_8')))], [
        ib(t('admin.players.desc'), null, bullets([t('admin.players.login_3'), t('admin.players.player_9')])),
      ]),
    ];
  }

  const reload = () => { if (isCurrent() && whoRow.isConnected) render(); };
  const status = h('span');
  const headerStatus = h('span');
  refreshPresence = syncStatus;
  syncStatus();
  function syncStatus() {
    const row = list.find(row => String(row.uid) === String(uid));
    headerStatus.replaceChildren(presence(row));
    status.replaceChildren(presence(row), p.banned ? ' ' + t('admin.players.t628') : '');
  }
  let polling = false;
  const poll = setInterval(async () => {
    if (polling || expired || !isCurrent() || !whoRow.isConnected || document.hidden) return;
    polling = true;
    try {
      await loadList(true);
      if (isCurrent() && whoRow.isConnected) {
        drawWho(); syncStatus();
        if (expired) status.replaceChildren(t('admin.players.t645'), btn(t('admin.players.login_4'), () => loginDialog(), 'ghost'));
      }
    }
    finally { polling = false; }
  }, 8000);
  const resume = () => { expired = false; syncStatus(); };
  document.addEventListener('rf4:login', resume);
  scope.setPageCleanup(() => { clearInterval(poll); document.removeEventListener('rf4:login', resume); });
  const meta = t('admin.players.profile_meta', { uid: p.uid, level: p.level, xp: fmt(p.xp), items: p.item_count || 0, fish: p.keepnet_count || 0, mail: p.mail_count || 0 });

  const deleteLabel = h('span', { text: t('admin.players.delete_profile') });
  const deleteBusy = h('span', { text: t('admin.players.delete_profile_5'), hidden: true });
  const deleteBtn = h('button', {
    type: 'button', class: 'btn danger sm',
    onclick: async () => {
      if (!(await confirmDialog({
        title: t('admin.players.delete_profile_2'),
        desc: t('admin.players.delete_profile_3'),
        confirm: t('admin.players.delete_profile_4'),
        danger: true,
      }))) return;
      deleteBtn.disabled = true;
      deleteBtn.classList.add('is-loading');
      deleteBtn.setAttribute('aria-busy', 'true');
      deleteLabel.hidden = true;
      deleteBusy.hidden = false;
      try {
        await post('/api/players/delete', { uid: p.uid });
        toast(t('admin.players.delete_profile_6'));
        // 删除已生效，未保存的档案草稿也失去意义：直接回列表，不再触发离开确认。
        replaceHash('#players');
        render();
      } catch (e) {
        deleteBtn.disabled = false;
        deleteBtn.classList.remove('is-loading');
        deleteBtn.removeAttribute('aria-busy');
        deleteLabel.hidden = false;
        deleteBusy.hidden = true;
        toast(errText(e), 'bad');
      }
    },
  }, icon('trash'), deleteLabel, deleteBusy);
  const actRow = h('div', { class: 'player-actions' },
    btn(t('admin.players.mail'), () => navigate('mail', p.uid), 'sm', { icon: 'mail' }),
    btn(t('admin.players.t649'), async () => {
      if (!(await confirmDialog({ title: t('admin.players.kick_confirm', { name: p.name }), desc: t('admin.players.player_10'), confirm: t('admin.players.t649') }))) return;
      try { await post('/api/players/kick', { uid: p.uid }); toast(t('admin.players.t653')); } catch (e) { toast(errText(e), 'bad'); }
    }, 'ghost sm'),
    btn(p.banned ? t('admin.players.t654') : t('admin.players.t655'), async () => {
      const ban = !p.banned;
      if (!(await confirmDialog({ title: ban ? t('admin.players.ban_confirm', { name: p.name }) : t('admin.players.unban_confirm', { name: p.name }), desc: ban ? t('admin.players.player_11') : t('admin.players.player_12'), confirm: ban ? t('admin.players.t655') : t('admin.players.t654'), danger: ban }))) return;
      try { await post('/api/players/ban', { uid: p.uid, banned: ban }); toast(ban ? t('admin.players.t628') : t('admin.players.t663')); render(); } catch (e) { toast(errText(e), 'bad'); }
    }, p.banned ? 'ghost sm' : 'danger sm'),
    deleteBtn);

  // 关联概览：把「这个玩家是谁、关联了哪个登录账号、能做什么」压在一个卡片里，
  // 避免标题、元信息、操作按钮三块分散在页面上。
  const acct = p.account || null;
  const accountStatusLabel = acct
    ? (acct.status === 'disabled' ? t('admin.accounts.status_disabled') : t('admin.accounts.status_active'))
    : '';
  const accountChip = acct
    ? h('a', {
        class: 'player-account-chip',
        href: '#players/' + p.uid + '/accounts',
        title: t('admin.accounts.account_section') + ' · ' + accountStatusLabel + ' · @' + acct.username,
      }, icon('users', 14), h('span', { text: '@' + acct.username }),
      h('span', { class: 'account-state-dot', dataset: { state: acct.status }, 'aria-hidden': 'true' }))
    : h('a', {
        class: 'player-account-chip missing',
        href: '#players/' + p.uid + '/accounts',
        title: t('admin.accounts.no_account_hint'),
      }, icon('users', 14), h('span', { text: t('admin.accounts.account_section') + ' —' }));
  const overview = h('section', { class: 'player-overview' },
    h('div', { class: 'player-overview-main' },
      h('div', { class: 'player-heading' }, h2s(t('admin.common.name_uid', { name: p.name, uid: p.uid })), headerStatus),
      h('div', { class: 'player-meta-row' }, hint(meta), accountChip)),
    actRow);

  const builders = { profile, items, keepnet, records, skills, mail };
  const pane = builders[tab](p, reload, scope.setLeaveGuard);

  const hh = p.happy_hour || {};
  const accountAside = acct
    ? ib(t('admin.accounts.account_section'), null,
      kv([
        [t('admin.accounts.username'), acct.username],
        [t('admin.accounts.status'), badge(acct.status === 'disabled' ? t('admin.accounts.status_disabled') : t('admin.accounts.status_active'), acct.status === 'disabled' ? 'bad' : 'ok')],
        acct.note ? [t('admin.accounts.note'), acct.note] : null,
      ]),
      h('div', { class: 'player-account-actions' },
        btn(t('admin.accounts.reset_password'), () => openResetPasswordDialog(acct, { onUpdated: reload }), 'ghost sm'),
        btn(acct.status === 'active' ? t('admin.accounts.disable') : t('admin.accounts.enable'),
          () => toggleAccountStatus(acct, { onUpdated: reload }), 'ghost sm'),
        btn(t('admin.accounts.delete_with_profile'), () => deleteAccountWithConfirm(acct, {
          onDeleted: () => { replaceHash('#players'); render(); },
        }), 'danger sm')),
      hint(t('admin.accounts.profile_reset_hint')))
    : ib(t('admin.accounts.account_section'), null, hint(t('admin.accounts.no_account_hint')));

  const aside = [
    ib(t('admin.players.t664'), null, status, kv([
      ['UID', String(p.uid)],
      [t('admin.players.t665'), p.name || '—'],
      [t('admin.players.level'), 'Lv.' + p.level],
      [t('admin.players.silver'), cents(p.silver) + ' ' + t('admin.shop.t979')],
      [t('admin.players.gold'), cents(p.gold) + ' ' + t('admin.shop.t980')],
      [t('admin.players.t671'), p.membership === 1 ? (p.membership_active === false ? t('admin.players.t672') : t('admin.players.t673')) : p.membership === 2 ? t('admin.players.t674') : t('admin.players.t675')],
      [t('admin.players.login_5'), p.last_login ? relTime(p.last_login) : '—'],
    ])),
    accountAside,
    ib(t('admin.players.keepnet_2'), null, kv([
      [t('admin.players.t678'), t('admin.players.item_count', { count: p.item_count || 0 })],
      [t('admin.players.keepnet'), t('admin.players.fish_count', { count: p.keepnet_count || 0 })],
      [t('admin.players.t610'), t('admin.players.mail_count', { count: p.mail_count || 0 })],
    ]), hint(hh.enabled === false ? t('admin.players.bite') : !hh.qualified ? t('admin.players.t685') : hh.started === false ? t('admin.happy_hour.ready') : t('admin.happy_hour.active', { minutes: Math.ceil((hh.remaining_seconds || 0) / 60) }))),
    ib(t('admin.players.t689'), null, h('div', { class: 'pills' },
      h('a', { class: 'pill', href: '#mail/' + p.uid, text: t('admin.players.mail_2') }),
      h('a', { class: 'pill', href: '#audit', text: t('admin.players.t691') })),
      hint(t('admin.players.audit'))),
  ];
  return [
    pageHead(t('admin.players.player'), t('admin.players.view')),
    tabsEl,
    work([searchRow, whoRow, overview, pane], aside),
  ];
}

// ---------- 概况 ----------
function profile(p, reload, setDirty) {
  const form = new Form();
  // 保存条内联在表单底部（演示页就是 section 底部的「放弃修改 / 核对并保存」）。
  const actions = h('div', { class: 'savebar-inline' });
  savebar(form, {
    inline: actions,
    effect:t('admin.players.online_2'),
    onSave: async (v) => {
      const body = { uid: p.uid };
      if ('name' in v) body.name = v.name;
      for (const key of ['level', 'xp']) if (key in v) body[key] = Number(v[key]);
      for (const key of ['silver', 'gold', 'bank']) if (key in v) body[key] = Math.round(Number(v[key]) * 100);
      const m = +memberField.input.value;
      const exp = m === 1 && expInput.value ? Math.floor(new Date(expInput.value).getTime() / 1000) : 0;
      if ('membership' in v || 'membership_exp' in v) {
        if (m === 1 && (!exp || exp <= Date.now() / 1000)) throw new Error(t('admin.players.time'));
        body.membership = m; body.membership_exp = exp;
      }
      await post('/api/players/update', body);
      setTimeout(() => { if (!form.isDirty()) reload(); }, 0);
    },
  });
  setDirty(() => form.isDirty());
  // 会员：分段选择 + 到期时间
  const memberField = form.field({ key: 'membership', label: t('admin.players.t671'), kind: 'string' }, String(p.membership || 0));
  memberField.input = h('input', { type: 'hidden', value: memberField.original });
  const toLocal = (ts) => { if (!ts) return ''; const d = new Date(ts * 1000); d.setMinutes(d.getMinutes() - d.getTimezoneOffset()); return d.toISOString().slice(0, 16); };
  const expField = form.field({ key: 'membership_exp', label: t('admin.players.t698'), kind: 'string' }, toLocal(p.membership_exp));
  const expInput = h('input', { type: 'datetime-local', class: 'input', value: expField.original, style: { width: '240px' }, oninput: () => form.refresh() });
  expField.input = expInput;
  const expWrap = h('div', { class: 'row', hidden: String(p.membership) !== '1' }, h('span', { class: 'muted small', text: t('admin.players.time_2') }), expInput);
  const seg = segmented([['0', t('admin.players.t675')], ['1', t('admin.players.t673')], ['2', t('admin.players.t674')]], String(p.membership || 0), (v) => { memberField.input.value = v; expWrap.hidden = v !== '1'; form.refresh(); });
  seg.classList.add('membership-options');
  const hh = p.happy_hour || {};
  const hhText = hh.enabled === false ? t('admin.players.rule') : !hh.qualified ? t('admin.players.t685')
    : hh.started === false ? t('admin.happy_hour.ready') : t('admin.happy_hour.active', { minutes: Math.ceil((hh.remaining_seconds || 0) / 60) });
  const memberRow = h('div', { class: 'row' }, h('span', { class: 'lab' },
    h('b', { text: t('admin.players.t671') }), h('small', { text: t('admin.players.t708') })),
    h('span', { class: 'ctrl' }, seg));
  const expRow = h('div', { class: 'row', hidden: String(p.membership) !== '1' }, h('span', { class: 'lab' }, h('b', { text: t('admin.players.t709') })),
    h('span', { class: 'ctrl' }, expInput));
  const hhNote = h('p', { class: 'hint', style: { margin: '0', flex: '1' }, text: hhText });
  const resetHappyHour = btn(t('admin.happy_hour.reset'), async () => {
    if (!(await confirmDialog({ title: t('admin.happy_hour.reset_title', { name: p.name }), desc: t('admin.happy_hour.reset_desc'), confirm: t('admin.happy_hour.reset'), danger: true }))) return;
    try {
      await post('/api/players/happy-hour/reset', { uid: p.uid });
      toast(t('admin.happy_hour.reset_saved'));
      setTimeout(reload, 2300);
    } catch (e) { toast(errText(e), 'bad'); }
  }, 'ghost sm');
  const hhRow = h('div', { class: 'row', style: { margin: '10px 0 0', alignItems: 'center' } }, hhNote, resetHappyHour);
  const resetExp = () => { expRow.hidden = memberField.input.value !== '1'; };
  seg.addEventListener('click', () => setTimeout(resetExp, 0), true);
  resetExp();
  return h('div', { class: 'player-profile-form' },
    h('div', { class: 'rows' },
      form.row({ key: 'name', label: t('admin.players.t665'), kind: 'string', required: true }, p.name),
      form.row({ key: 'level', label: t('admin.players.level'), kind: 'int', min: 1, max: 58, unit: t('admin.players.t712') }, p.level),
      form.row({ key: 'xp', label: t('admin.players.exp_2'), kind: 'int', min: 0, help: t('admin.players.level_3') }, p.xp),
      form.row({ key: 'silver', label: t('admin.players.silver_2'), kind: 'float', min: 0, help: t('admin.players.t716') }, cents(p.silver)),
      form.row({ key: 'gold', label: t('admin.players.gold_2'), kind: 'float', min: 0 }, cents(p.gold)),
      form.row({ key: 'bank', label: t('admin.players.t718'), kind: 'float', min: 0 }, cents(p.bank)),
      memberRow, expRow),
    hhRow,
    actions);
}

// ---------- 背包 ----------
function items(p, reload) {
  let q = '';
  const body = h('tbody');
  const draw = () => {
    const rows = (p.items || []).filter((x) => !q || `${x.item_id} ${x.name} ${x.guid}`.toLowerCase().includes(q));
    body.replaceChildren(...(rows.length ? rows.map((x) => h('tr', {},
      h('td', {}, h('div', { class: 'row', style: { flexWrap: 'nowrap' } }, itemIcon(x.item_id), h('div', {}, h('b', { text: x.name || x.item_id }), h('span', { class: 'sub mono', title: x.guid, text: x.item_id + ' · ' + String(x.guid).slice(-8) })))),
      h('td', { text: x.container === 'equip' ? t('admin.players.t719') : x.container === 'bag' ? t('admin.players.t720') : (x.container || '') }),
      h('td', { class: 'num', text: fmt(x.qty) }),
      h('td', { class: 'num', text: x.durability === undefined || x.durability === null ? '—' : Number(x.durability) <= 1 ? (Number(x.durability) * 100).toFixed(1) + '%' : String(x.durability) }),
      h('td', { class: 'num' },
        ([14, 18, 19, 20, 26, 27, 29, 30, 42, 45, 46, 58].includes(Number(x.category)) ? btn(t('admin.players.item_quantity'), async () => {
          const value = window.prompt(t('admin.players.item_quantity_prompt'), String(x.qty));
          if (value === null) return;
          const qty = Number(value.trim());
          if (!Number.isSafeInteger(qty) || qty < 1 || qty > 1000000000) { toast(t('admin.players.item_quantity_invalid'), 'bad'); return; }
          try { await post('/api/players/items/quantity', { uid: p.uid, guid: x.guid, qty }); toast(t('admin.players.item_quantity_queued')); setTimeout(reload, 700); } catch (e) { toast(errText(e), 'bad'); }
        }, 'ghost sm') : null), btn(t('admin.players.delete'), async () => {
        if (!(await confirmDialog({ title: t('admin.players.delete_item_confirm', { name: x.name || x.item_id }), desc: t('admin.players.delete_item_detail', { name: p.name, uid: p.uid, guid: x.guid, qty: x.qty }), confirm: t('admin.players.delete'), danger: true }))) return;
        try { await post('/api/players/items/delete', { uid: p.uid, guids: [x.guid] }); toast(t('admin.players.delete_4')); setTimeout(reload, 2300); } catch (e) { toast(errText(e), 'bad'); }
      }, 'ghost sm')))) : [h('tr', {}, h('td', { colspan: 5 }, empty(q ? t('admin.players.none_3') : t('admin.players.empty'))))]));
  };
  draw();
  return h('div', { class: 'stack' },
    searchBox(t('admin.players.filter'), (v) => { q = v.toLowerCase(); draw(); }),
    h('div', { class: 'tbl', style: { maxHeight: '62vh', overflow: 'auto' } }, h('table', {},
      h('thead', {}, h('tr', {}, h('th', { text: t('admin.players.t678') }), h('th', { text: t('admin.players.t730') }), h('th', { class: 'num', text: t('admin.players.count_2') }), h('th', { class: 'num', text: t('admin.players.t732') }), h('th', {}))), body)));
}

// ---------- 护鱼网 ----------
function keepnet(p, reload) {
  const rows = p.keepnet || [];
  return h('div', { class: 'stack' },
    h('div', { class: 'row' }, h('span', { class: 'grow muted small', text: t('admin.players.keepnet_summary', { count: rows.length }) }), btn(t('admin.players.t734'), () => addFish(p, reload), 'primary sm', { icon: 'plus' })),
    rows.length ? h('div', { class: 'tbl', style: { maxHeight: '62vh', overflow: 'auto' } }, h('table', {},
      h('thead', {}, h('tr', {}, [t('admin.players.t735'), t('admin.players.t736'), t('admin.players.t737'), t('admin.players.t738'), t('admin.players.t739'), t('admin.players.time_3'), ''].map((t, i) => h('th', { class: i === 1 ? 'num' : '', text: t })))),
      h('tbody', {}, rows.map((x) => h('tr', {},
        h('td', {}, h('b', { text: x.name_zh || x.species }), h('span', { class: 'sub mono', text: x.species })),
        h('td', { class: 'num', text: fmt(x.weight_g) + ' g' }),
        h('td', {}, badge(GRADE[x.cat] || (t('admin.players.grade_number', { grade: x.cat })), x.cat >= 4 ? 'accent' : x.cat >= 3 ? 'warn' : '')),
        h('td', { text: x.keep_level || x.keep_loc || '—' }),
        h('td', { class: 'mono small', text: x.keep_bait || '—' }),
        h('td', { class: 'small muted', text: timeText(x.ts) }),
        h('td', {}, btn(t('admin.players.delete'), async () => {
          if (!(await confirmDialog({ title: t('admin.players.delete_7'), desc: t('admin.players.t744'), confirm: t('admin.players.delete'), danger: true }))) return;
          try { await post('/api/players/keepnet/delete', { uid: p.uid, guids: [x.echo_guid] }); toast(t('admin.players.delete_4')); setTimeout(reload, 2300); } catch (e) { toast(errText(e), 'bad'); }
        }, 'ghost sm'))))))) : h('div', { class: 'card' }, empty(t('admin.players.empty_2'))));
}
function addFish(p, reload) {
  const form = new Form();
  const results = h('div', { class: 'card', style: { maxHeight: '200px', overflow: 'auto' } });
  const species = form.stacked({ key: 'species', label: t('admin.players.fish_2'), kind: 'string', required: true, placeholder: t('admin.players.search_4'), span: true }, '');
  const speciesInput = form.fields.get('species').input;
  let selected = '';
  speciesInput.addEventListener('input', () => { selected = ''; hint.textContent = ''; results.replaceChildren(); });
  const hint = h('div', { class: 'help' });
  speciesInput.addEventListener('input', debounce(async () => {
    const q = speciesInput.value.trim();
    if (!q) { results.replaceChildren(); return; }
    const list = await apiList('/api/fish/pool?limit=30&q=' + encodeURIComponent(q)).catch(() => []);
    if (speciesInput.value.trim() !== q) return;
    results.replaceChildren(list.length ? h('div', { class: 'list' }, list.map((f) => h('button', { type: 'button', class: 'list-item clickable', onclick: () => { selected = speciesInput.value = f.fish_key; hint.textContent = t('admin.players.fish_weight_hint', { name: f.name_zh, min: fmt(f.min_g), max: fmt(f.max_g) }); results.replaceChildren(); } },
      h('div', { class: 'grow' }, h('div', { class: 'title', text: f.name_zh }), h('div', { class: 'sub mono', text: f.fish_key })), h('span', { class: 'muted small', text: `${fmt(f.min_g)}–${fmt(f.max_g)} g` })))) : empty(t('admin.players.none_4'), t('admin.players.t752')));
  }, 250));
  sidePage({
    title: t('admin.players.t753'), beforeClose: () => !form.isDirty() || confirm(t('admin.players.discard')), isDirty: () => form.isDirty(),
    body: h('div', { class: 'stack' }, species, results, hint, h('div', { class: 'form-grid' },
      form.stacked({ key: 'weight_g', label: t('admin.players.t755'), kind: 'int', min: 1 }, '500'),
      form.stacked({ key: 'cat', label: t('admin.players.t737'), kind: 'select', options: [['1', t('admin.players.t675')], ['2', t('admin.players.t613')], ['3', t('admin.players.t759')], ['4', t('admin.players.t615')]] }, '1'),
      form.stacked({ key: 'keep_level', label: t('admin.players.t761'), kind: 'string', placeholder: t('admin.players.t762') }, ''),
      form.stacked({ key: 'keep_loc', label: t('admin.players.t763'), kind: 'string' }, ''),
      form.stacked({ key: 'keep_spot', label: t('admin.players.t764'), kind: 'int', min: 0 }, '0'),
      form.stacked({ key: 'keep_bait', label: t('admin.players.t765'), kind: 'string', placeholder: t('admin.players.t766') }, ''))),
    actions: [{ label: t('admin.players.cancel'), kind: 'ghost' }, {
      label: t('admin.players.t768'), kind: 'primary', onClick: async () => {
        if (!form.validate(['species', 'weight_g', 'keep_spot'])) return true;
        if (!selected || selected !== speciesInput.value) { hint.textContent = t('admin.players.search_5'); speciesInput.focus(); return true; }
        await post('/api/players/keepnet/add', { uid: p.uid, species: selected, weight_g: +form.value('weight_g'), cat: +form.value('cat'), keep_level: form.value('keep_level'), keep_loc: form.value('keep_loc'), keep_spot: +form.value('keep_spot'), keep_bait: form.value('keep_bait') });
        toast(t('admin.players.sec')); setTimeout(reload, 2300);
      },
    }],
  });
}

// ---------- 图鉴补录 ----------
function records(p, reload, setDirty) {
  const box = h('div', {}, loading(5));
  let data = null, level = '', q = '';
  const changes = new Map();
  setDirty(() => changes.size > 0);
  const saveBtn = btn(t('admin.players.save'), async () => {
    const invalid = [...changes.values()].find(c => c.raw && (!/^[1-9]\d*$/.test(c.raw) || !Number.isSafeInteger(Number(c.raw))));
    if (invalid) { toast(t('admin.players.record_weight_error', { fish: invalid.fish_key }), 'bad'); return; }
    saveBtn.disabled = true;
    try {
      const r = await post('/api/players/records', { uid: p.uid, level, changes: [...changes.values()].map(({fish_key, grade, raw}) => ({fish_key, grade, weight_g: Number(raw)})) });
      toast(t('admin.players.records_backup', { backup: r.backup }));
      changes.clear(); await load(level);
    } catch (e) { toast(errText(e), 'bad'); saveBtn.disabled = false; }
  }, 'primary', { disabled: true });
  const sync = () => { saveBtn.disabled = !changes.size; saveBtn.textContent = changes.size ? t('admin.players.save_records_count', { count: changes.size }) : t('admin.players.save'); };
  async function load(lv) {
    box.replaceChildren(loading(5));
    try { data = await api('/api/players/records?uid=' + p.uid + '&level=' + encodeURIComponent(lv || '')); level = data.level; draw(); }
    catch (e) { box.replaceChildren(empty(t('admin.players.fail'), errText(e))); }
  }
  function draw() {
    const mapSel = h('select', { class: 'select', style: { width: '220px' }, onchange: async (e) => {
      if (changes.size && !(await confirmDialog({ title: t('admin.players.update'), desc: t('admin.players.switch_2'), confirm: t('admin.players.discard_2') }))) { e.target.value = level; return; }
      changes.clear(); sync(); load(e.target.value);
    } }, data.maps.map((m) => h('option', { value: m.level, text: m.name, selected: m.level === data.level })));
    const tbody = h('tbody');
    const rows = () => tbody.replaceChildren(...data.fish.filter((f) => !q || `${f.name} ${f.fish_key}`.toLowerCase().includes(q)).map((f) => {
      const c = changes.get(f.fish_key) || { fish_key: f.fish_key, grade: f.restored_grade || 0, weight_g: f.restored_weight_g || 0 };
      const sel = h('select', { class: 'select', style: { height: '30px' } }, [0, 1, 2, 3, 4].map((g) => h('option', { value: g, text: g === 0 ? t('admin.players.t780') : GRADE[g], selected: +c.grade === g })));
      const w = h('input', { class: 'input num', style: { height: '30px', width: '130px' }, placeholder: t('admin.players.t781'), value: c.raw ?? (c.weight_g || '') });
      const edit = () => { changes.set(f.fish_key, { fish_key: f.fish_key, grade: +sel.value, raw: w.value.trim() }); sync(); };
      sel.addEventListener('change', () => { w.value = ''; edit(); });
      w.addEventListener('input', edit);
      return h('tr', {}, h('td', {}, h('b', { text: f.name }), h('span', { class: 'sub mono', text: f.fish_key })),
        h('td', {}, badge(GRADE[f.grade] || t('admin.players.t611'), f.grade >= 4 ? 'accent' : f.grade >= 3 ? 'warn' : f.grade > 0 ? 'ok' : '')),
        h('td', { class: 'num', text: f.weight_g ? fmt(f.weight_g) + ' g' : '—' }), h('td', {}, sel), h('td', {}, w));
    }));
    rows();
    box.replaceChildren(h('div', { class: 'stack' },
      callout('info', t('admin.m3.t043')),
      h('div', { class: 'row records-toolbar' }, mapSel, h('div', { class: 'grow' }, searchBox(t('admin.players.filter_2'), (v) => { q = v.toLowerCase(); rows(); })), saveBtn),
      h('div', { class: 'tbl', style: { maxHeight: '58vh', overflow: 'auto' } }, h('table', {},
        h('thead', {}, h('tr', {}, h('th', { text: t('admin.players.t735') }), h('th', { text: t('admin.players.t786') }), h('th', { class: 'num', text: t('admin.players.t787') }), h('th', { text: t('admin.players.t788') }), h('th', { text: t('admin.players.t789') }))), tbody))));
  }
  load('');
  return box;
}

// ---------- 技能 ----------
function skills(p, reload, setDirty) {
  const list = p.skills || [];
  const avail = Number(p.available_points ?? 0);
  const unsaved = new Set();
  setDirty(() => unsaved.size > 0);
  const points = h('input', { class: 'input num', style: { width: '100px' }, value: avail, oninput: () => { unsaved.add('points'); } });
  return h('div', { class: 'stack' },
    h('div', { class: 'card', style: { padding: '14px 16px', background: 'var(--surface-2)' } }, h('div', { class: 'row' },
      h('div', { class: 'grow' }, h('b', { text: t('admin.players.skill_2') }), h('div', { class: 'muted small', text: t('admin.players.skill_points_summary', { total: p.skill_total ?? 0, spent: p.skill_spent ?? 0 }) })),
      points, btn(t('admin.players.save_5'), async () => {
        const raw = points.value.trim(), value = Number(raw);
        if (!/^\d+$/.test(raw) || value > 1000000) { toast(t('admin.players.skill_3'), 'bad'); points.focus(); return; }
        try { const result = await post('/api/players/skills/points', { uid: p.uid, points: value }); if (points.value.trim() === raw) { points.value = String(result.available_points); unsaved.delete('points'); } toast(t('admin.players.save_6')); } catch (e) { toast(errText(e), 'bad'); }
      }, 'primary sm'))),
    h('p', { class: 'muted small', text: t('admin.players.t795') }),
    h('div', { class: 'grid-2' }, list.map((s) => {
      const name = t(s.name_key, { id: s.skill_id });
      const v = Number(s.points) || 0;
      const out = h('output', { text: v.toFixed(1) + '%' });
      const range = h('input', { type: 'range', min: 0, max: 100, step: 0.1, value: v, oninput: (e) => { out.textContent = Number(e.target.value).toFixed(1) + '%'; save.hidden = false; unsaved.add(s.skill_id); } });
      const save = btn(t('admin.players.save_5'), async () => {
        try { await post('/api/players/skills/update', { uid: p.uid, skill_id: s.skill_id, points: +range.value }); unsaved.delete(s.skill_id); toast(t('admin.players.skill_saved', { name })); save.hidden = true; } catch (e) { toast(errText(e), 'bad'); }
      }, 'primary sm', { hidden: true });
      return h('div', { class: 'card', style: { padding: '12px 14px', background: 'var(--surface-2)' } },
        h('div', { class: 'row', style: { justifyContent: 'space-between' } }, h('b', { text: name }), save),
        h('div', { class: 'range-row', style: { marginTop: '6px' } }, range, out));
    })),
    h('div', {}, btn(t('admin.players.all'), async () => {
      if (!(await confirmDialog({ title: t('admin.players.t799'), desc: t('admin.players.t800'), confirm: t('admin.players.t801'), danger: true }))) return;
      try { for (const s of list) await post('/api/players/skills/update', { uid: p.uid, skill_id: s.skill_id, points: 0 }); unsaved.clear(); toast(t('admin.players.t802')); reload(); } catch (e) { toast(errText(e), 'bad'); }
    }, 'danger sm')));
}

// ---------- 邮箱 ----------
function mail(p, reload) {
  const rows = p.mails || [];
  return h('div', { class: 'stack' },
    h('div', { class: 'row' }, h('span', { class: 'grow muted small', text: t('admin.players.player_14') }), btn(t('admin.players.mail_3'), () => navigate('mail', p.uid), 'primary sm', { icon: 'mail' })),
    rows.length ? h('div', { class: 'tbl', style: { maxHeight: '62vh', overflow: 'auto' } }, h('table', {},
      h('thead', {}, h('tr', {}, h('th', { text: t('admin.players.t805') }), h('th', { text: t('admin.players.type') }), h('th', { text: t('admin.players.status_2') }), h('th', { text: t('admin.players.time_3') }), h('th', {}))),
      h('tbody', {}, rows.map((m) => h('tr', {},
        h('td', { style: { whiteSpace: 'normal', maxWidth: '420px' } }, h('b', { text: m.text || t('admin.players.t809') }), h('span', { class: 'sub mono', text: t('admin.players.mail_number', { id: m.id }) })),
        h('td', { text: m.kind ? t('admin.players.t811') : t('admin.players.t812') }),
        h('td', {}, m.read ? badge(t('admin.players.t813')) : badge(t('admin.players.t814'), 'accent')),
        h('td', { class: 'small muted', title: timeText(m.created_ts), text: relTime(m.created_ts) }),
        h('td', {}, btn(t('admin.players.delete'), async () => {
          if (!(await confirmDialog({ title: t('admin.players.delete_mail_confirm', { id: m.id }), desc: t('admin.players.delete_mail_detail', { name: p.name, uid: p.uid, text: m.text || t('admin.players.mail_attachment_only') }), confirm: t('admin.players.delete'), danger: true }))) return;
          try { await post('/api/players/mail/delete', { uid: p.uid, ids: [m.id] }); toast(t('admin.players.delete_13')); setTimeout(reload, 300); } catch (e) { toast(errText(e), 'bad'); }
        }, 'ghost sm'))))))) : h('div', { class: 'card' }, empty(t('admin.players.empty_4'))));
}
