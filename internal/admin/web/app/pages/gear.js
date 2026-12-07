// 装备数值：按型号改强度、刹车、传动比，以及这根竿赠送哪些技能几级。
import { h, api, post, toast, errText, pageHead, work, ib, h2s, hint, bullets, badge, empty, loading, searchBox, debounce, sidePage, Form, fmt, render } from '../core.js';

const CATS = [['3', '鱼竿'], ['6', '渔轮'], ['11', '钓线'], ['13', '前导线'], ['15', '钢丝/编织前导'], ['57', '铅芯前导'],
  ['8', '渔轮·线杯'], ['9', '渔轮·摩擦片'], ['52', '渔轮·齿轮组'], ['7', '渔轮·轴承'], ['34', '渔轮·握丸'], ['10', '渔轮·轮油']];
const SCOPE_HINT = {
  client: '会写进你手上那一件，客户端搏鱼／断线按它算。',
  server: '只在服务端结算里用到（抛投距离、能挂多重的饵、资格赛规格）。',
};
// 单独说明的特殊项：它们不按普通属性读写，提示词也不一样。
const KEY_HINT = {
  __rod_xp_bonus__: '钓到鱼结算时按这个百分比额外加经验（25 表示 +25%）。填 0 就是不加；出厂本来没这一项的竿，填正数会补上，档位按竿的硬度自动选。保存后下一条鱼就生效；详情页那行文字要重新进游戏才刷新。',
  __rod_big_reel__: '填 1 就把这根竿的「允许安装的线杯规格」补成船竿那套（4~24 号），电动鼓轮（18 号）、大号鼓轮就能装上；填 0 恢复出厂限制。列表来自物品表，改完要重新进游戏才生效。只放宽装配，不改变竿的承重和抛投手感。',
  // 渔轮这几项存在配件上：写进去的是配件型号的覆盖，会连带所有装同一配件的轮。
  'mlfjkaoicdn.omghfmdfjpc': '这个数其实记在摩擦片上。保存后写进这台轮装的那片摩擦片，装同款摩擦片的轮会一起变；想只改一台就换不了——配件本来就是共用的。',
  'oiaplokhcii.dpgbopbanal': '传动比记在齿轮组上。保存后写进这台轮装的齿轮组，装同款齿轮的轮一起变。',
  'oiaplokhcii.ihpehdcihnk': '副传动比同样记在齿轮组上，写进去会影响所有装这组齿轮的轮。',
  'dlfjnokncfl.djcepbpigpe': '线容量记在线杯上（是公式系数，不是米数）。保存后写进这台轮装的那个线杯，装同款线杯的轮一起变。',
  'dlfjnokncfl.dhlkahnodoo': '线杯自重记在线杯上，写进去会影响所有装这个线杯的轮。',
  'dlfjnokncfl.gkfbafmbpam': '线杯规格编号记在线杯上，写进去会影响所有装这个线杯的轮。',
};
// 列表里那一列「关键值」：渔轮看最大刹车，配件看各自最核心的那个数。
// 值来自后端 search：浮点类在 drag，整数类在 int_value。
const KEYCOL = {
  '6': { title: '最大刹车 (kg)', pick: (it) => num(it.drag) },
  '8': { title: '线容量系数', pick: (it) => num(it.drag, 1) },
  '9': { title: '最大刹车 (kg)', pick: (it) => num(it.drag) },
  '52': { title: '主传动比', pick: (it) => num(it.drag) },
  '7': { title: '轴承品质', pick: (it) => (it.int_value > 0 ? String(it.int_value) : '—') },
  '34': { title: '握丸品质', pick: (it) => (it.int_value > 0 ? String(it.int_value) : '—') },
  '10': { title: '轮油品质', pick: (it) => (it.int_value > 0 ? String(it.int_value) : '—') },
};
// 配件不在「强度/载荷」这列显示任何东西，省得满屏 0。
const PART_CATS = new Set(['8', '9', '52', '7', '34', '10']);
let Q = '', CAT = '3';

const COLS = () => (KEYCOL[CAT] ? 5 : 4);
const num = (v, digits = 2) => (Number(v) > 0 ? Number(v).toFixed(digits).replace(/\.0+$/, '') : '—');
const round = (v) => Math.round(Number(v) * 1000) / 1000;

export default async function gear(params = []) {
  if (CAT === '12') CAT = '3';
  const tbody = h('tbody');
  const count = h('span', { class: 'muted small' });
  const changed = h('span', { class: 'muted small' });
  const catSel = h('select', { class: 'select', style: { width: '140px' }, onchange: (e) => { CAT = e.target.value; load(); loadRecent(); } },
    CATS.map(([k, l]) => h('option', { value: k, text: l, selected: k === CAT })));
  let seq = 0;

  // 最近改过的型号：连着调同一批竿时不必每次重搜，选一个直接进面板。
  let lastRecent = [];
  const recent = h('select', {
    class: 'select', style: { width: '210px' }, disabled: true,
    onchange: (e) => {
      const id = e.target.value;
      e.target.value = '';
      const it = lastRecent.find((x) => x.item_id === id);
      if (it) edit(it, () => { load(); loadRecent(); });
    },
  }, h('option', { value: '', text: '读取中…' }));

  function whenLabel(ts) {
    const d = new Date(ts * 1000);
    if (!Number.isFinite(d.getTime())) return '';
    const now = new Date();
    const hm = String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0');
    if (d.toDateString() === now.toDateString()) return '今天 ' + hm;
    return (d.getMonth() + 1) + '-' + d.getDate() + ' ' + hm;
  }

  async function loadRecent() {
    try {
      const list = await api(`/api/gear/recent?category=${CAT}`);
      lastRecent = Array.isArray(list) ? list : [];
      recent.disabled = false;
      recent.replaceChildren(
        h('option', { value: '', text: lastRecent.length ? '最近改过 (' + lastRecent.length + ')' : '还没有改过这个类别' }),
        ...lastRecent.map((x) => h('option', { value: x.item_id, text: (x.name || x.item_id) + ' · ' + whenLabel(x.ts) })));
    } catch (e) {
      lastRecent = [];
      recent.disabled = true;
      recent.replaceChildren(h('option', { value: '', text: '最近记录读取失败' }));
    }
  }

  async function load() {
    const request = ++seq;
    count.textContent = '读取中';
    tbody.replaceChildren(h('tr', {}, h('td', { colspan: COLS() }, loading(4))));
    try {
      const list = await api(`/api/gear/search?category=${CAT}&q=${encodeURIComponent(Q)}`);
      if (request !== seq) return;
      if (!Array.isArray(list)) throw new Error('型号列表不完整');
      const dirty = list.filter((it) => it.overridden).length;
      count.textContent = `${fmt(list.length)} 个型号`;
      changed.textContent = dirty ? `其中 ${fmt(dirty)} 个改过` : '没有改动';
      tbody.replaceChildren(...(list.length ? list.map(row) : [h('tr', {}, h('td', { colspan: COLS() }, empty('没有匹配的型号')))]));
    } catch (e) {
      if (request !== seq) return;
      tbody.replaceChildren(h('tr', {}, h('td', { colspan: COLS() }, errText(e))));
      count.textContent = '读取失败';
    }
  }

  function row(it) {
    const key = KEYCOL[CAT];
    return h('tr', {},
      h('td', {}, h('div', { class: 'cell-main', text: it.name || it.item_id }),
        h('div', { class: 'muted small', text: it.item_id + (it.series ? ' · ' + it.series : '') })),
      h('td', { class: 'muted small', text: it.brand || '—' }),
      h('td', { class: 'num', title: '额定强度／载荷（kg）', text: PART_CATS.has(CAT) ? '—' : num(it.strength) }),
      key ? h('td', { class: 'num', title: key.title, text: key.pick(it) }) : null,
      h('td', { class: 'num' }, it.overridden ? badge('已调整', 'ok') : '', ' ', h('button', {
        class: 'btn small', text: '调整', onclick: () => edit(it, () => { load(); loadRecent(); }),
      })));
  }

  const tableMaxH = compact ? 'calc(100vh - 330px)' : 'calc(100vh - 320px)';
  const scheduleLoad = debounce(load, 260);
  load();
  loadRecent();

  const gearWork = work([
      h2s('型号'),
      h('div', { style: { display: 'flex', gap: '8px', alignItems: 'center', flexWrap: 'wrap', margin: '0 0 12px' } },
        h('div', { style: { flex: '1 1 200px', minWidth: '160px', maxWidth: '320px' } },
          searchBox('搜名字或型号，例如 master、segun、turion', (v) => { Q = v; scheduleLoad(); }, Q)),
        catSel, recent, h('span', { style: { flex: '1 1 auto' } }), count, changed),
      h('div', { class: 'tbl', style: { maxHeight: tableMaxH, overflow: 'auto' } }, h('table', {},
        h('thead', {}, h('tr', {},
          h('th', { text: '型号' }), h('th', { text: '品牌' }),
          h('th', { class: 'num', text: PART_CATS.has(CAT) ? '' : '强度/载荷' }),
          KEYCOL[CAT] ? h('th', { class: 'num', text: KEYCOL[CAT].title }) : null, h('th', { class: 'num', text: '' }))), tbody)),
      hint('列表里显示的是当前生效值：没改过的是游戏自带数据，改过的是你设定的数。'),
    ], [
      ib('这一页管什么', '同一型号共用一套数值，改一次对该型号全部生效', bullets([
        '改完点保存就生效，不用重启服务、不用重新登录。',
        '详情页的数字要重新进入游戏才会刷新：客户端只在启动时拉那张物品表。',
        '鱼竿和渔轮的详情页已经接上了（竿的 Test／调性／硬度／刚度／MaxLoad／灵敏度／竿长／自重，轮的最大刹车／传动比／线容量／自重／基础制动力）。',
        '渔轮的参数其实在配件上：最大刹车在摩擦片、传动比在齿轮组、线容量在线杯。类别里选「渔轮·线杯」这类直接改配件，或者打开渔轮后点「这台轮装的配件」里的名字跳过去——改一件配件，所有装它的轮一起变。',
        '鱼钩、钓线的详情页还是出厂值，改了只影响判定。',
        '已经在你背包、钓组、房屋里的同型号装备会一起更新。',
        '鱼竿还能改「赠送技能」：装上用哪根竿就送哪些技能几级，详情页的技能列表也会一起更新（重进游戏后可见）。',
        '鱼竿的「经验加成」也在这一页：填 0 表示不加；出厂没这一项的竿，填个正数就补上。',
        '还能改「送钓法熟练度」：例如水底钓鱼 +10，游戏里装备只送过 5／7／10 这三档。',
        '想改回原来的数，点「恢复默认」。',
        '要在游戏里看真实数值：给「钓具助手」发 4，它会回一张当前渔具的数值表。',
      ])),
      ib('改了在游戏里体现为什么', null, bullets([
        '随装备下发的（额定强度、轮根强度、钩／线／前导拉力）：客户端算搏鱼极限和断线阈值用它——鱼更拉得出、线也更不断。',
        '只进服务端的（竿长、自重、硬度、调性、测试曲线、线径）：影响抛投距离、能挂多重的饵、资格赛的竿规格。',
        '经验加成：钓到鱼结算时按比例额外加经验，保存后下一条鱼就生效，不用重进游戏。',
        '详情页的数字、技能列表、经验加成文字都来自客户端启动时拉的物品表，改完重进游戏会一起刷新（鱼竿、渔轮已接入）。',
      ])),
      ib('不管什么', null, bullets([
        '不改单件装备的耐久和磨损，那是每件自己的状态。',
        '不改商店价格与库存，那些在「商店与库存」页。',
      ])),
    ]);
  return [
    pageHead('装备数值', '按型号改判定用的数值和竿赠送的技能。保存后背包里那一件一起更新；鱼竿和渔轮的详情页数值也会跟着变，重新进入游戏就能看到——它们都来自客户端启动时拉取的物品表。'),
    gearWork,
  ];
}

async function edit(item, reload) {
  // 面板是异步组装的：中途任何异常都会变成「点了没反应」，对着空白面板根本猜不出原因。
  try {
    await editPanel(item, reload);
  } catch (e) {
    toast('打开装备面板失败：' + (e && e.message ? e.message : String(e)));
  }
}

async function editPanel(item, reload) {
  const q = encodeURIComponent(item.item_id);
  const [d, g] = await Promise.all([
    api(`/api/gear/attrs?item_id=${q}`),
    api(`/api/gear/granted?item_id=${q}`).catch(() => null),
  ]);
  const attrs = Array.isArray(d.attrs) ? d.attrs : [];
  const parts = Array.isArray(d.parts) ? d.parts : [];
  const pool = g && Array.isArray(g.pool) ? g.pool : [];
  const mPool = g && Array.isArray(g.mastery_pool) ? g.mastery_pool : [];
  let grants = g && Array.isArray(g.granted) ? g.granted.map((x) => ({ node_id: x.node_id, level: x.level })) : [];
  let mastery = g && Array.isArray(g.masteries) ? g.masteries.map((x) => ({ cat: x.cat, pct: x.pct })) : [];
  const baseGrants = JSON.stringify(grants);
  const baseMastery = JSON.stringify(mastery);
  if (!attrs.length && !pool.length) { toast('这个型号没有可改的数值'); return; }

  const form = new Form();
  const attrKeys = [];
  const baseOf = {};
  const body = h('div', { class: 'stack' });

  // —— 赠送技能：选哪些技能、各送几级 ——
  const maxOf = (id) => { const e = pool.find((p) => p.node_id === id); return e && e.max_level ? e.max_level : 9; };
  const grantBox = h('div', { class: 'stack small' });

  function renderGrants() {
    if (!grants.length) {
      grantBox.replaceChildren(h('span', { class: 'muted small', text: '不赠送任何技能（清空后保存即生效）。' }));
      return;
    }
    grantBox.replaceChildren(...grants.map((row, i) => {
      const cap = maxOf(row.node_id);
      const sel = h('select', {
        class: 'select', style: { flex: '1 1 180px', minWidth: '150px' },
        onchange: (e) => {
          row.node_id = Number(e.target.value);
          row.level = Math.min(row.level, maxOf(row.node_id));
          renderGrants();
        },
      }, pool.map((p) => h('option', { value: p.node_id, text: p.name_zh, selected: p.node_id === row.node_id })));
      const inp = h('input', {
        class: 'input num', type: 'number', min: 1, max: cap, value: row.level,
        style: { width: '64px' }, title: `1 – ${cap} 级`,
        oninput: (e) => { row.level = Math.max(1, Math.min(cap, Number(e.target.value) || 1)); },
      });
      return h('div', { style: { display: 'flex', gap: '6px', alignItems: 'center' } },
        sel, inp, h('span', { class: 'muted small', text: `/ ${cap}` }),
        h('button', { class: 'btn small ghost', text: '删除', onclick: () => { grants.splice(i, 1); renderGrants(); } }));
    }));
  }

  if (pool.length) {
    body.append(h('div', { class: 'group-title' }, h('b', { text: '赠送技能' }),
      h('span', { class: 'muted small', text: '装上这件装备就送这些技能这么多级，不用玩家自己点' })),
      grantBox,
      h('button', { class: 'btn small', text: '+ 添加技能', onclick: () => {
        const used = new Set(grants.map((x) => x.node_id));
        const next = pool.find((p) => !used.has(p.node_id));
        if (!next) { toast('可选的技能都加上了'); return; }
        grants.push({ node_id: next.node_id, level: Math.min(3, maxOf(next.node_id)) });
        renderGrants();
      } }),
      g.has_other ? h('span', { class: 'muted small', text: '这件装备还带其它赠送项（例如直接送某个属性），保存时自动保留。' }) : null);
    renderGrants();
  }

  // —— 送钓法熟练度：给哪个钓法加几个百分点 ——
  const mCapOf = (cat) => { const e = mPool.find((p) => p.cat === cat); return e && e.max_pct ? e.max_pct : 110; };
  const mSeenOf = (cat) => { const e = mPool.find((p) => p.cat === cat); return e && e.seen ? e.seen.join(' / ') : ''; };
  const masteryBox = h('div', { class: 'stack small' });

  function renderMastery() {
    if (!mastery.length) {
      masteryBox.replaceChildren(h('span', { class: 'muted small', text: '不送钓法熟练度（清空后保存即生效）。' }));
      return;
    }
    masteryBox.replaceChildren(...mastery.map((row, i) => {
      const cap = mCapOf(row.cat);
      const sel = h('select', {
        class: 'select', style: { flex: '1 1 180px', minWidth: '150px' },
        onchange: (e) => { row.cat = Number(e.target.value); renderMastery(); },
      }, mPool.map((p) => h('option', { value: p.cat, text: p.name_zh, selected: p.cat === row.cat })));
      const inp = h('input', {
        class: 'input num', type: 'number', min: 0, max: cap, value: row.pct,
        style: { width: '72px' }, title: `0 – ${cap} 个百分点`,
        oninput: (e) => { row.pct = Math.max(0, Math.min(cap, Number(e.target.value) || 0)); },
      });
      return h('div', { style: { display: 'flex', gap: '6px', alignItems: 'center' } },
        sel, inp, h('span', { class: 'muted small', text: '%' }),
        h('span', { class: 'muted small', title: '静态目录里这一档装备实际送过的数值', text: '游戏里常见 ' + mSeenOf(row.cat) }),
        h('button', { class: 'btn small ghost', text: '删除', onclick: () => { mastery.splice(i, 1); renderMastery(); } }));
    }));
  }

  if (mPool.length) {
    body.append(h('div', { class: 'group-title' }, h('b', { text: '送钓法熟练度' }),
      h('span', { class: 'muted small', text: '装上这件装备就给该钓法加这么多熟练度，不用玩家自己攒' })),
      masteryBox,
      h('button', { class: 'btn small', text: '+ 添加钓法', onclick: () => {
        const used = new Set(mastery.map((x) => x.cat));
        const next = mPool.find((p) => !used.has(p.cat));
        if (!next) { toast('可选的钓法都加上了'); return; }
        const seen = next.seen && next.seen.length ? next.seen : [5];
        mastery.push({ cat: next.cat, pct: seen[seen.length - 1] });
        renderMastery();
      } }),
      h('span', { class: 'muted small', text: '游戏里每件装备最多只送一个钓法，多加是服务端累加后的结果。' }));
    renderMastery();
  }

  // —— 这台轮上装的配件：参数其实都在配件上，点名字就跳去改那一件 ——
  if (parts.length) {
    body.append(h('div', { class: 'group-title' }, h('b', { text: '这台轮装的配件' }),
      h('span', { class: 'muted small', text: '渔轮本身只是个壳：最大刹车在摩擦片上、传动比在齿轮组上、线容量在线杯上。点配件名直接改那件配件——所有装它的轮会一起变。' })));
    const list = h('div', { class: 'stack small' });
    for (const p of parts) {
      list.append(h('div', { style: { display: 'flex', gap: '8px', alignItems: 'center' } },
        h('span', { class: 'muted small', style: { width: '54px', flex: '0 0 54px' }, text: p.label }),
        h('button', {
          class: 'btn small', text: p.name ? p.name + '（' + p.item_id + '）' : p.item_id,
          title: '打开这个配件的参数',
          onclick: () => edit({ item_id: p.item_id, name: p.name, category: p.category }, () => {}),
        }),
        p.overridden ? badge('已调整', 'ok') : h('span', { class: 'muted small', text: '出厂值' }),
        p.shared_with > 1
          ? h('span', { class: 'muted small', title: '配件是共用的：改它会连带这些轮', text: '共 ' + p.shared_with + ' 台轮在用' })
          : null));
    }
    body.append(list);
  }

  if (attrs.length) {
    body.append(h('div', { class: 'group-title' }, h('b', { text: '装备数值' })));
    for (const a of attrs) {
      attrKeys.push(a.key);
      baseOf[a.key] = a.static_known ? round(a.static_value) : null;
      const base = a.static_known ? round(a.static_value) : '';
      const note = a.overridden ? `当前已改为 ${round(a.current_value)}。`
        : (a.static_known ? '' : '留空表示沿用游戏自带的数值。');
      body.append(form.row({
        key: a.key, label: a.label, unit: a.unit, kind: 'float', def: String(base),
        min: a.min, max: a.max,
        help: (KEY_HINT[a.key] || SCOPE_HINT[a.scope] || '') + note,
      }, a.overridden ? round(a.current_value) : base));
    }
  }

  const error = h('p', { role: 'alert', hidden: true });
  body.append(error);
  const dirtyGrants = () => JSON.stringify(grants) !== baseGrants || JSON.stringify(mastery) !== baseMastery;

  sidePage({
    title: d.name || d.item_id,
    desc: d.item_id + (d.brand ? ' · ' + d.brand : ''),
    effect: '保存后立刻生效：同型号的装备会一起更新，赠送技能变化会重推技能树，经验加成下一条鱼就按新比例算。不用重启服务；游戏详情页上的数值、技能列表会在下次进入游戏时更新。',
    isDirty: () => form.isDirty() || dirtyGrants(),
    beforeClose: () => !form.isDirty() && !dirtyGrants() || confirm('放弃未保存的修改？'),
    body,
    actions: [
      { label: '恢复默认', kind: 'ghost', onClick: async () => {
        error.hidden = true;
        try {
          await post('/api/gear/attrs/reset', { item_id: d.item_id });
          await post('/api/gear/granted/reset', { item_id: d.item_id });
        } catch (e) { error.textContent = errText(e); error.hidden = false; return true; }
        toast('已恢复游戏自带数值'); render(); reload();
      } },
      { label: '取消', kind: 'ghost' },
      { label: '保存', kind: 'primary', onClick: async () => {
        error.hidden = true;
        if (attrKeys.length && !form.validate(attrKeys)) {
          body.querySelector('[aria-invalid="true"]')?.focus();
          return true;
        }
        const v = attrKeys.length ? form.values(attrKeys) : {};
        const values = {};
        for (const key of attrKeys) {
          const raw = String(v[key] ?? '').trim();
          if (raw === '') continue;
          const n = Number(raw);
          if (!Number.isFinite(n)) { error.textContent = `「${key}」不是数字`; error.hidden = false; return true; }
          if (baseOf[key] !== null && n === baseOf[key]) continue;
          values[key] = n;
        }
        const seen = new Set();
        for (const row of grants) {
          if (seen.has(row.node_id)) { error.textContent = '同一个技能重复添加了'; error.hidden = false; return true; }
          seen.add(row.node_id);
        }
        const seenCat = new Set();
        for (const row of mastery) {
          if (seenCat.has(row.cat)) { error.textContent = '同一个钓法重复添加了'; error.hidden = false; return true; }
          seenCat.add(row.cat);
        }
        try {
          if (Object.keys(values).length) await post('/api/gear/attrs', { item_id: d.item_id, values });
          if ((pool.length || mPool.length) && dirtyGrants()) {
            await post('/api/gear/granted', { item_id: d.item_id, skills: grants, masteries: mastery });
          }
        } catch (e) { error.textContent = errText(e); error.hidden = false; return true; }
        toast('已保存；经验加成下一条鱼生效，详情页的数值与技能列表重进游戏后更新'); render(); reload();
      } },
    ],
  });
}
