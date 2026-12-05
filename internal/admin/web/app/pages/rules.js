import { t } from '../i18n.js';
// 玩法规则：决定钓鱼「玩起来是什么感觉」。数值微调在「数值调整」页。
import { h, api, post, icon, toast, errText, pageHead, pageTabs, work, ib, pblock, h2s, h3s, hint, note, kv, bullets, pill, callout, badge, Form, savebar, confirmDialog, render, replaceHash, setCrumbTail, navigate } from '../core.js';

const STYLES = [
  ['realistic', t('admin.rules.t821'), t('admin.rules.weather'), t('admin.rules.rule')],
  ['legacy', t('admin.rules.t824'), t('admin.rules.t825'), t('admin.rules.rule_2')],
];
export const RULE_SWITCHES = [
  ['bite_gate_enabled', t('admin.rules.t827'), t('admin.rules.fish'), '0'],
  ['fish_ecology_enabled', t('admin.rules.fish_2'), t('admin.m3.t002'), '0'],
  ['fish_weather_enabled', t('admin.rules.weather_3'), t('admin.rules.weather_4'), '0'],
  ['fish_distribution_enabled', t('admin.rules.t833'), t('admin.rules.region'), '0'],
  ['marine_layer_enabled', t('admin.rules.t835'), t('admin.m3.t028'), '0'],
  ['fish_bait_rules_enabled', t('admin.rules.t837'), t('admin.rules.bait'), '0'],
  ['happy_hour_enabled', t('admin.rules.t839'), t('admin.m3.t014'), '1'],
  ['sonar_echo', t('admin.rules.sonar_echo'), t('admin.rules.t1555'), '1'],
];
const SPAWN = [
  ['grade_ratio', t('admin.rules.t841'), t('admin.rules.t842')],
  ['fish_hunt', t('admin.rules.t843'), t('admin.m3.t037')],
  ['two_stage', t('admin.rules.t845'), t('admin.rules.t846')],
];
const GRADES = [['below', t('admin.rules.t847'), '#7f8b9a'], ['qualified', t('admin.rules.t848'), '#4cb3d4'], ['trophy', t('admin.rules.t849'), '#e0a743'], ['super', t('admin.rules.t850'), '#9d7cf0']];
const GRADE_SETS = {
  grade_ratio: [{ prefix: 'grade_pct_', title: t('admin.rules.t851'), defs: [3, 87.5, 9, 0.5] }],
  two_stage: [
    { prefix: 'two_stage_daily_', title: t('admin.rules.t852'), defs: [10, 86.5, 3, 0.5] },
    { prefix: 'two_stage_baited_', title: t('admin.rules.t853'), defs: [1, 92, 6, 1] },
  ],
};
// 咬断线组：与「张力超过承力」的常规断线是两条独立通路，默认关。
const BITE_OFF = [
  ['bite_off_enabled', t('admin.rules.t854'), t('admin.m3.t039'), '0'],
  ['bite_off_over_pct', t('admin.rules.t856'), t('admin.rules.official'), '20', 'float', '%', 0, 100],
  ['bite_off_under_pct', t('admin.rules.t858'), t('admin.rules.official_2'), '4', 'float', '%', 0, 100],
  ['bite_off_sprint_seconds', t('admin.rules.t860'), t('admin.m3.t030'), '10', 'float', t('admin.rules.sec'), 1, 120],
];
const OTHER = [
  ['condition_health_enabled', t('admin.rules.t863'), t('admin.rules.close_2'), '1'],
  ['condition_fishing_pause_enabled', t('admin.rules.t865'), t('admin.rules.close_3'), '1'],
  ['hook_nibble_enabled', t('admin.rules.t867'), t('admin.rules.close_4'), '0'],
  ['bite_pace_enabled', t('admin.rules.t869'), t('admin.m3.t027'), '0'],
  ['bite_watchdog_enabled', t('admin.rules.bite_watchdog'), t('admin.rules.bite_watchdog_desc'), '1'],
];

export default async function rules(params, scope) {
  const [tunables, mode] = await Promise.all([api('/api/tunables'), api('/api/fish/bite_mode').catch(() => ({}))]);
  if (!scope.isCurrent()) return [];
  const val = (k, d) => (tunables[k] === undefined || tunables[k] === '' ? d : tunables[k]);
  const form = new Form();
  const status = h('p', { class: 'hint', role: 'status', hidden: true });
  let saving = false;
  savebar(form, {
    effect:t('admin.rules.login'),
    onSave: async (values) => {
      for (const set of GRADE_SETS[spawnMode] || []) {
        const keys = GRADES.map(([g]) => set.prefix + g);
        if (form.fields.has(keys[0]) && !keys.some(k => Number(form.value(k)) > 0)) throw new Error(t('admin.rules.weight_error', { group: set.title }));
      }
      // 逐键 API：先写正权重，避免换档时短暂出现整组为零。
      const entries = Object.entries(values).sort((a, b) => (Number(a[1]) === 0) - (Number(b[1]) === 0));
      const applied = [];
      saving = true;
      try {
        for (const [key, value] of entries) {
          await post('/api/tunables', { key, value: String(value) });
          form.commit({ [key]: value });
          applied.push(form.fields.get(key).spec.label);
        }
      } catch (e) {
        const pending = form.dirtyKeys().map(k => form.fields.get(k).spec.label);
        status.hidden = false;
        status.textContent = t('admin.rules.partial_save', { saved: applied.join(t('admin.common.list_separator')) || t('admin.bait.t191'), pending: pending.join(t('admin.common.list_separator')), error: errText(e) });
        throw e;
      } finally { saving = false; }
      if (status.isConnected && !form.isDirty()) render();
    },
  });
  scope.setLeaveGuard(() => form.isDirty());

  // 玩法风格
  const cur = mode.mode;
  const styleCards = h('div', { style: { display: 'grid', gridTemplateColumns: 'repeat(auto-fit,minmax(240px,1fr))', gap: '10px' } }, STYLES.map(([m, title, desc, note]) => {
    const on = cur === m;
    return h('button', {
      type: 'button', class: 'stylecard' + (on ? ' on' : ''), style: { cursor: on ? 'default' : 'pointer' },
      onclick: async () => {
        if (on || saving) return;
        const ok = await confirmDialog({ title: t('admin.rules.switch_confirm', { title }), desc: t(form.isDirty() ? 'admin.rules.switch_detail_dirty' : 'admin.rules.switch_detail', { note }), confirm: t('admin.rules.switch_2') });
        if (!ok) return;
        try { await post('/api/fish/bite_mode', { mode: m }); toast(t('admin.rules.switched', { title })); render(); } catch (e) { toast(errText(e), 'bad'); }
      },
    }, h('div', { class: 'row', style: { justifyContent: 'space-between', gap: '10px', borderBottom: '0', padding: '0' } }, h('b', { text: title }), on ? badge(t('admin.rules.t878'), 'accent') : null),
    h('p', { class: 'hint', style: { margin: '4px 0 0' }, text: desc }));
  }));

  // 出鱼方式
  const spawnMode = val('grade_ratio_enabled', '1') === '1' ? 'grade_ratio' : val('two_stage_hunt_enabled', '0') === '1' ? 'two_stage' : val('fish_hunt_enabled', '0') === '1' ? 'fish_hunt' : '';
  const spawnCards = h('div', { style: { display: 'grid', gridTemplateColumns: 'repeat(auto-fit,minmax(210px,1fr))', gap: '10px' } }, SPAWN.map(([m, title, desc]) => {
    const on = spawnMode === m;
    return h('button', {
      type: 'button', class: 'stylecard' + (on ? ' on' : ''), style: { cursor: on ? 'default' : 'pointer' },
      onclick: async () => {
        if (on || saving) return;
        if (form.isDirty() && !(await confirmDialog({ title: t('admin.rules.update'), desc: t('admin.rules.switch_4'), confirm: t('admin.rules.switch_5') }))) return;
        try { await post('/api/fish/spawn_mode', { mode: m }); toast(t('admin.rules.spawn_switched', { title })); render(); } catch (e) { toast(errText(e), 'bad'); }
      },
    }, h('div', { class: 'row', style: { justifyContent: 'space-between', gap: '10px', borderBottom: '0', padding: '0' } }, h('b', { text: title }), on ? badge(t('admin.rules.t878'), 'accent') : null),
    h('p', { class: 'hint', style: { margin: '4px 0 0' }, text: desc }));
  }));

  // 三个二级页签，和演示页「钓场与鱼口」的拆法一致
  const TABS = [['switches', t('admin.rules.t884')], ['grade', t('admin.rules.t885')], ['other', t('admin.rules.t886')]];
  let SUB = 'switches';
  if (params[0] && TABS.some(([k]) => k === params[0])) SUB = params[0];
  const tabsEl = pageTabs(TABS, SUB, async (k) => {
    if (k === SUB) return;
    if (saving || (form.isDirty() && !(await confirmDialog({ title: t('admin.rules.update'), desc: t('admin.rules.switch_7'), confirm: t('admin.rules.discard') })))) {
      queueMicrotask(() => tabsEl.querySelectorAll('a').forEach(a => {
        if (a.hash === '#rules/' + SUB) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
      }));
      return;
    }
    replaceHash('#rules/' + k); render();
  });
  setCrumbTail((TABS.find(([k]) => k === SUB) || [])[1] || '');

  const DESC = {
    switches: t('admin.rules.official_4'),
    grade: t('admin.rules.switch_8'),
    other: t('admin.rules.t892'),
  };
  let blocks = [];
  if (SUB === 'switches') {
    blocks = [
      h2s(t('admin.rules.t884')),
      hint(DESC.switches),
      h3s(t('admin.rules.t894')),
      styleCards,
      hint(cur === 'mixed' ? t('admin.rules.custom_summary') : STYLES.some(([k]) => k === cur) ? t('admin.rules.preset_summary', { preset: STYLES.find(([k]) => k === cur)[1] }) : t('admin.rules.unknown_summary')),
      h3s(t('admin.rules.rule_3')),
      ...RULE_SWITCHES.map(([k, l, d, def]) => form.row({ key: k, label: l, help: d, kind: 'bool', def }, val(k, def))),
    ];
  } else if (SUB === 'grade') {
    blocks = [
      pblock(1, t('admin.rules.t900'), t('admin.rules.switch_9'), spawnCards, { id: 'pg-spawn' }),
      ...(GRADE_SETS[spawnMode] || []).map((set, i) => pblock(i + 2, set.title, t('admin.rules.count'), gradeEditor(form, set, tunables, spawnMode === 'grade_ratio'), { id: 'pg-grade-' + i })),
      spawnMode === 'fish_hunt' ? note(t('admin.rules.none'), t('admin.rules.player')) : null,
      !spawnMode ? note(t('admin.rules.none_2'), t('admin.rules.rule_4')) : null,
    ].filter(Boolean);
  } else {
    blocks = [
      pblock(1, t('admin.rules.t886'), t('admin.rules.t908'), [
        ...OTHER.map(([k, l, d, def]) => form.row({ key: k, label: l, help: d, kind: 'bool', def }, val(k, def))),
        ...BITE_OFF.map(([k, l, d, def, kind, unit, min, max]) => form.row(
          kind ? { key: k, label: l, help: d, kind, unit, min, max, def } : { key: k, label: l, help: d, kind: 'bool', def }, val(k, def))),
        form.row({ key: 'hook_spawn_match_strength', label: t('admin.rules.t909'), help: t('admin.m3.t001'), kind: 'float', min: 0, max: 2, def: '0' }, val('hook_spawn_match_strength', '0')),
      ], { id: 'pg-other' }),
      pblock(2, t('admin.rules.time'), t('admin.rules.t912'), bullets([
        t('admin.rules.t913'),
        t('admin.rules.tuning'),
        t('admin.rules.waters'),
      ]), { id: 'pg-links' }),
    ];
  }
  const aside = [
    ib(t('admin.rules.t916'), t('admin.rules.t917'), kv([
      [t('admin.rules.t918'), cur === 'mixed' ? t('admin.rules.t919') : (STYLES.find(([m]) => m === cur) || [])[1] || '—'],
      [t('admin.rules.rule_5'), String(RULE_SWITCHES.filter(([k, , , d]) => val(k, d) === '1').length) + ' / ' + RULE_SWITCHES.length],
      [t('admin.rules.t900'), (SPAWN.find(([m]) => m === spawnMode) || [])[1] || t('admin.rules.rule_6')],
    ]), hint(t('admin.m3.t060'))),
    ib(t('admin.rules.t924'), null, h('div', { class: 'pills' },
      h('a', { class: 'pill', href: '#bait', text: t('admin.rules.t925') }),
      h('a', { class: 'pill', href: '#tuning/gameplay', text: t('admin.rules.tuning_2') }),
      h('a', { class: 'pill', href: '#waters', text: t('admin.rules.waters_2') }))),
    ib(t('admin.rules.t928'), null, hint(t('admin.rules.save_2'))),
  ];
  return [
    pageHead(t('admin.rules.bite'), DESC[SUB] || DESC.switches),
    tabsEl,
    work([status, ...blocks], aside),
  ];
}
// 四档比例编辑：输入相对权重，实时显示换算后的百分比
function gradeEditor(form, set, tunables, interactive) {
  const bar = h('div', { style: { display: 'flex', height: '10px', borderRadius: '6px', overflow: 'hidden', background: 'var(--line-soft)' } });
  const legend = h('div', { class: 'row small', style: { gap: '16px', borderBottom: '0', padding: '0', flexWrap: 'wrap' } });
  const fields = GRADES.map(([g, label], i) => {
    const key = set.prefix + g;
    return { key, label, f: form.field({ key, label: set.title + ' · ' + label, kind: 'float', min: 0, max: 100 }, tunables[key] ?? String(set.defs[i])) };
  });
  const track = h('div', { class: interactive ? 'grade-ratio-track' : null }, bar);
  const hint = h('span', { class: 'muted small' });
  const readWeights = () => fields.map(({ key }) => Math.max(0, Number(form.value(key)) || 0));
  const handles = interactive ? GRADES.slice(1).map((_, i) =>
    ratioHandle(i, fields, readWeights, track, () => form.refresh())) : [];
  track.append(...handles);
  const update = () => {
    const list = readWeights();
    const sum = list.reduce((a, b) => a + b, 0) || 1;
    const valid = fields.every(({ key }) => {
      const raw = form.value(key), n = Number(raw);
      return raw !== '' && Number.isFinite(n) && n >= 0 && n <= 100;
    });
    let cumulative = 0;
    handles.forEach((handle, i) => {
      cumulative += list[i] / sum * 100;
      track.style.setProperty('--boundary-' + i, cumulative + '%');
      const pair = list[i] + list[i + 1];
      const min = Math.max(0, pair - 100), max = Math.min(100, pair);
      handle.disabled = !valid || min >= max;
      handle.setAttribute('aria-valuemin', min);
      handle.setAttribute('aria-valuemax', max);
      handle.setAttribute('aria-valuenow', list[i]);
      handle.setAttribute('aria-valuetext', GRADES[i][1] + ' ' + (list[i] / sum * 100).toFixed(1) + '%');
    });
    hint.textContent = list.every(n => n === 0) ? t('admin.rules.weight_2') : interactive ? t('admin.rules.weight_3') : t('admin.rules.weight_4');
    bar.replaceChildren(...list.map((n, i) => h('div', { style: { width: (n / sum * 100) + '%', background: GRADES[i][2] } })));
    legend.replaceChildren(...list.map((n, i) => h('span', {}, h('span', { style: { display: 'inline-block', width: '8px', height: '8px', borderRadius: '2px', background: GRADES[i][2], marginRight: '6px' } }),
      GRADES[i][1] + ' ', h('b', { text: (n / sum * 100).toFixed(1) + '%' }))));
    fields.forEach(({ f }, i) => {
      if (f.slider) f.slider.value = String(list[i]);
      if (f.pct) f.pct.textContent = t('admin.rules.percentage', { percent: (list[i] / sum * 100).toFixed(1) });
    });
  };
  const inputs = h('div', { class: 'grid-4' }, fields.map(({ label, f }) => {
    f.input = h('input', { type: 'number', class: 'input num', min: 0, max: 100, step: 'any', value: f.original, 'aria-label': t('admin.rules.weight_label', { grade: label }), oninput: () => form.refresh() });
    f.slider = h('input', { type: 'range', class: 'grade-slider', min: 0, max: 100, step: '0.01', 'aria-label': t('admin.rules.slider_label', { grade: label }), oninput: () => { f.input.value = f.slider.value; form.refresh(); } });
    f.errEl = h('div', { class: 'help', hidden: true });
    f.pct = h('span', { class: 'grade-percent' });
    f.row = h('div', { class: 'field' }, h('label', {}, label, f.input), f.slider, f.pct, f.errEl);
    return f.row;
  }));
  const previous = form.onChange;
  form.onChange = () => { previous(form); update(); };
  const reset = h('button', { class: 'btn ghost sm', type: 'button', onclick: () => {
    fields.forEach(({ f }, i) => { f.input.value = set.defs[i]; }); form.refresh();
  } }, t('admin.rules.t937'));
  update();
  return h('div', {}, h('div', { class: 'row' }, hint, reset), inputs,
    h('div', { style: { margin: interactive ? '18px 0 12px' : '12px 0 6px' } }, track), legend);
}

// Each gesture uses the starting weights so rounding never accumulates across moves.
function ratioHandle(i, fields, readWeights, track, refresh) {
  const label = GRADES[i][1] + ' / ' + GRADES[i + 1][1];
  const handle = h('button', { type: 'button', class: 'grade-ratio-handle', role: 'slider',
    'aria-label': label, title: t('admin.rules.boundary_hint', { label }) });
  function transfer(weights, delta) {
    const left = weights[i], pair = left + weights[i + 1];
    const next = Math.max(0, pair - 100, Math.min(100, pair, left + delta));
    [next, pair - next].forEach((v, j) => {
      const f = fields[i + j].f;
      f.slider.value = Number(v.toPrecision(15)); f.input.value = f.slider.value;
    });
    refresh();
  }
  let drag;
  handle.onpointerdown = e => {
    if (!e.isPrimary || e.button !== 0 || drag) return;
    drag = { id: e.pointerId, x: e.clientX, width: track.getBoundingClientRect().width, weights: readWeights() };
    handle.setPointerCapture(e.pointerId);
  };
  handle.onpointermove = e => {
    if (drag?.id !== e.pointerId || !drag.width) return;
    const total = drag.weights.reduce((a, b) => a + b, 0);
    const tenths = Math.round((e.clientX - drag.x) / drag.width * 1000);
    transfer(drag.weights, total * tenths / 1000);
  };
  handle.onlostpointercapture = () => { drag = null; };
  handle.onkeydown = e => {
    const weights = readWeights();
    const step = weights.reduce((a, b) => a + b, 0) / 100;
    const deltas = { ArrowLeft: -step, ArrowDown: -step, ArrowRight: step, ArrowUp: step,
      Home: -weights[i], End: weights[i + 1] };
    if (!Object.hasOwn(deltas, e.key)) return;
    e.preventDefault();
    transfer(weights, deltas[e.key]);
  };
  return handle;
}
