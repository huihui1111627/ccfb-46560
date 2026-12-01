'use strict';

/* ============================ 状态与场景 ============================ */

let dbState = null;
let selectedTable = null;
let running = false;

const PHASE_LABEL = {
  BEFORE_STATEMENT: '语句前',
  BEFORE_ROW: '行改前',
  AFTER_ROW: '行改后',
  AFTER_STATEMENT: '语句后',
};
const OP_LABEL = { INSERT: '插入', UPDATE: '更新', DELETE: '删除', TRUNCATE: '清空', SELECT: '查询', 'CREATE TABLE': '建表', 'CREATE TRIGGER': '建触发器', SIGNAL: '信号' };

const DEFAULT_SCENARIO_SQL =
  "INSERT INTO 收购单 (单号, 户号, 品类, 等级, 重量, 单价, 货款, 状态, 日期)\n" +
  "VALUES ('SG-2026-010', 'H001', '那曲虫草', '特级', 120.0, 260.0, 31200.0, '待质检', '2026-12-02');";

const SCENARIOS = [
  {
    id: 'insert', tag: '五表连锁', cls: 'ok', depth: 32,
    title: '① 新收购单入库 → 库存/货款/质检/溯源/日志',
    desc: '插入一张收购单，T1 触发器一条语句连锁改动 5 张表；质检闸门对 95% 合格率放行（跳过留痕）。',
    sql: DEFAULT_SCENARIO_SQL,
  },
  {
    id: 'update', tag: '差值连锁', cls: 'ok', depth: 32,
    title: '② 修改重量与单价 → 按差值调整库存与货款',
    desc: '重量 +5、单价 +10：T2 用 OLD/NEW 差值调库存，回写货款列又触发 T3 同步货款表。',
    sql: "UPDATE 收购单 SET 重量 = 重量 + 5, 单价 = 单价 + 10 WHERE 单号 = 'SG-2026-001';",
  },
  {
    id: 'sameval', tag: '列过滤/同值', cls: '', depth: 32,
    title: '③ 同值更新 SET 单价=单价（可切换配置）',
    desc: '默认“值没变不算改动”，OF 单价 的触发器全部跳过；勾选右上角“同值修改也算改动”后再执行，触发器即生效。',
    sql: "UPDATE 收购单 SET 单价 = 单价 WHERE 单号 = 'SG-2026-001';",
  },
  {
    id: 'delete', tag: '级联删除', cls: 'danger', depth: 32,
    title: '④ 删除收购户 H003 → 级联删单/货款/质检/溯源',
    desc: 'T4 删户触发删单，T5 逐单级联清理三张子表，T6 用 OLD_ROWS 语句级过渡表留痕——全程一个事务。',
    sql: "DELETE FROM 收购户 WHERE 户号 = 'H003';",
  },
  {
    id: 'trunc', tag: 'TRUNCATE', cls: 'danger', depth: 32,
    title: '⑤ 清空收购单 → 只执行语句级触发器',
    desc: 'TRUNCATE 不逐行触发任何行级触发器；T7/T8 语句级触发器执行，T7 经 OLD_ROWS 逐行留痕，T8 级联清空子表。',
    sql: 'TRUNCATE TABLE 收购单;',
  },
  {
    id: 'qc', tag: '错误链回滚', cls: 'danger', depth: 32,
    title: '⑥ 质检合格率 0.3 → 闸门 SIGNAL，完整触发链回滚',
    desc: 'T9 的 WHEN 命中后 SIGNAL；错误信息带“用户语句→触发器(第 N 行)→体内语句”完整链条，插入全部撤销。',
    sql: "INSERT INTO 质检 (质检号, 单号, 等级, 合格率, 检验员) VALUES ('QC-BAD-01', 'SG-2026-002', '不合格', 0.3, '测试员');",
  },
  {
    id: 'loop', tag: '深度溢出', cls: 'loop', depth: 6,
    title: '⑦ 互踢循环 → 第 7 层超上限，整条回滚',
    desc: 'T10/T11 互相改 互踢甲/互踢乙；本次把深度上限设为 6，轨迹逐层展开，在第 7 层判定溢出并撤销全部 n 增量。',
    sql: 'UPDATE 互踢甲 SET n = n + 1 WHERE id = 1;',
  },
  {
    id: 'select', tag: '只读查询', cls: 'ok', depth: 32,
    title: '⑧ 查询收购单当前内容',
    desc: 'SELECT 不产生连锁；结果表格直接展示。也可以在编辑器里写任意 SELECT。',
    sql: 'SELECT 单号, 户号, 品类, 重量, 单价, 货款, 状态 FROM 收购单;',
  },
];

/* ============================ 工具 ============================ */

const $ = (id) => document.getElementById(id);

function escapeHtml(s) {
  return String(s ?? '').replace(/[&<>"']/g, (c) => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
  }[c]));
}

function fmtVal(v) {
  if (v === null || v === undefined) return '<span class="null-val">NULL</span>';
  if (typeof v === 'boolean') return v ? 'true' : 'false';
  return escapeHtml(String(v));
}

function toast(msg, isErr) {
  const t = $('toast');
  t.textContent = msg;
  t.className = 'toast' + (isErr ? ' toast-err' : '');
  t.hidden = false;
  clearTimeout(toast._t);
  toast._t = setTimeout(() => { t.hidden = true; }, 3200);
}

function phaseLabel(p) { return PHASE_LABEL[p] || p; }
function opLabel(op) { return OP_LABEL[op] || op || ''; }

function columnsOf(tableName) {
  if (!dbState) return [];
  const t = dbState.tables.find((x) => x.name === tableName || x.name.toLowerCase() === String(tableName).toLowerCase());
  return t ? t.columns.map((c) => c.name) : [];
}

function currentConfig() {
  const depth = parseInt($('depthLimit').value, 10);
  return {
    maxDepth: Number.isFinite(depth) && depth > 0 ? depth : 32,
    sameValueChange: $('sameValue').checked,
    maxWork: 20000,
  };
}

/* ============================ 场景卡片 ============================ */

function renderScenarios() {
  const box = $('scenarioList');
  box.innerHTML = '';
  for (const sc of SCENARIOS) {
    const btn = document.createElement('button');
    btn.className = 'scenario-card ' + (sc.cls || '');
    btn.innerHTML =
      `<div class="sc-title"><span>${escapeHtml(sc.title)}</span><span class="sc-tag">${escapeHtml(sc.tag)}</span></div>` +
      `<div class="sc-desc">${escapeHtml(sc.desc)}</div>`;
    btn.addEventListener('click', () => {
      $('sqlEditor').value = sc.sql;
      $('depthLimit').value = sc.depth;
      switchTab('trace');
      executeSQL(sc.sql);
    });
    box.appendChild(btn);
  }
}

/* ============================ 执行与渲染 ============================ */

async function executeSQL(sql) {
  if (running) return;
  running = true;
  const runBtn = $('runBtn');
  runBtn.disabled = true;
  runBtn.textContent = '执行中…';
  setBanner('run', '正在执行并展开连锁反应…');
  $('errorChain').hidden = true;

  try {
    const resp = await fetch('/api/script', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ sql, config: currentConfig() }),
    });
    const data = await resp.json();
    if (!resp.ok) {
      setBanner('bad', '请求失败：' + (data.error || resp.status));
      toast(data.error || '执行失败', true);
      return;
    }
    if (data.state) {
      dbState = data.state;
      syncConfigInputs();
      renderState();
    }
    renderResults(data.results || []);
  } catch (e) {
    setBanner('bad', '无法连接服务器：' + e);
    toast('请求异常：' + e.message, true);
  } finally {
    running = false;
    runBtn.disabled = false;
    runBtn.textContent = '▶ 执行语句';
  }
}

function syncConfigInputs() {
  if (!dbState || !dbState.config) return;
  if (document.activeElement !== $('depthLimit')) $('depthLimit').value = dbState.config.maxDepth || 32;
  $('sameValue').checked = !!dbState.config.sameValueChange;
}

function setBanner(kind, text, meta) {
  const b = $('statusBanner');
  b.className = 'banner banner-' + kind;
  $('bannerText').textContent = text;
  let metaEl = b.querySelector('.banner-meta');
  if (meta) {
    if (!metaEl) { metaEl = document.createElement('span'); metaEl.className = 'banner-meta'; b.appendChild(metaEl); }
    metaEl.textContent = meta;
  } else if (metaEl) { metaEl.remove(); }
}

function renderResults(results) {
  const tree = $('traceTree');
  tree.innerHTML = '';
  $('traceEmpty').style.display = 'none';
  $('traceSummary').hidden = true;
  $('errorChain').hidden = true;

  if (!results.length) {
    setBanner('idle', '没有返回结果');
    return;
  }

  const failed = results.find((r) => !r.ok);
  let totalSteps = 0, trigFires = 0, changes = 0, skips = 0;

  results.forEach((r, ri) => {
    const steps = r.trace?.steps || [];
    totalSteps += steps.length;
    trigFires += steps.filter((s) => s.kind === 'trigger' && s.fired).length;
    changes += steps.filter((s) => s.kind === 'change' || s.kind === 'truncate').length;
    skips += steps.filter((s) => s.kind === 'skip').length;

    if (results.length > 1) {
      const div = document.createElement('div');
      div.className = 'result-divider';
      div.innerHTML = `<div class="rd-head ${r.ok ? 'rd-ok' : 'rd-bad'}">语句 ${ri + 1}：${escapeHtml(r.sql || '').slice(0, 120)}
        <span class="badge ${r.ok ? 'badge-status-ok' : 'badge-status-error'}">${r.ok ? '提交' : '回滚'}</span></div>`;
      tree.appendChild(div);
    }
    for (const step of steps) {
      if (step.kind === 'error' || step.kind === 'result') continue;
      tree.appendChild(renderStep(step));
    }
    if (r.columns && r.columns.length) {
      tree.appendChild(renderSelectResult(r));
    }
  });

  // summary chips
  const sum = $('traceSummary');
  sum.hidden = false;
  sum.innerHTML =
    chip('轨迹步骤', totalSteps) + chip('触发器执行', trigFires) +
    chip('行/表变更', changes) + chip('跳过的触发器', skips);

  if (failed) {
    const idx = results.findIndex((r) => !r.ok) + 1;
    setBanner('bad', `第 ${idx} 条语句失败，整条顶层事务已回滚（所有连锁改动撤销）`,
      failed.error?.depthExceeded ? `深度上限 ${failed.error.limit} · 溢出层 ${failed.error.atLayer}`
        : failed.error?.budgetExceeded ? `步数上限 ${failed.error.limit}` : '见错误详情');
    if (failed.error) {
      renderErrorChain(failed.error);
    } else if (failed.parseError) {
      renderParseError(failed.parseError);
    }
  } else {
    const affected = results.reduce((a, r) => a + (r.affected || 0), 0);
    setBanner('ok', results.length > 1 ? `${results.length} 条语句全部提交` : '语句执行成功并已提交',
      `直接影响 ${affected} 行 · 轨迹 ${totalSteps} 步`);
  }
}

function chip(label, val) {
  return `<span class="stat-chip">${escapeHtml(label)}<b>${val}</b></span>`;
}

function renderErrorChain(err) {
  const box = $('errorChain');
  if (!err) { box.hidden = true; return; }
  box.hidden = false;
  let links = '';
  (err.chain || []).forEach((l) => {
    const kindClass = l.kind || '';
    const kindLabel = {
      'user-stmt': '用户语句', 'trigger-stmt': '触发器内语句', trigger: '触发器',
      row: '行', depth: '深度溢出', budget: '步数预算',
    }[l.kind] || l.kind;
    let body = '';
    if (l.kind === 'user-stmt' || l.kind === 'trigger-stmt') {
      body = `<span class="cl-sql">${escapeHtml(l.statement || '')}</span>`;
    } else if (l.kind === 'trigger') {
      body = `<b>${escapeHtml(l.trigger || '')}</b> · ${escapeHtml(phaseLabel(l.phase))} ${escapeHtml(l.event || '')} ON ${escapeHtml(l.table || '')}` +
        ` · ORDER=${l.order}` + (l.rid ? ` · <b>第 ${l.rid} 行</b>` : '');
    } else if (l.kind === 'row') {
      body = `<span class="cl-note">${escapeHtml(l.note || '')} · 表 ${escapeHtml(l.table || '')} · 第 ${l.rid} 行</span>`;
    } else {
      body = `<span class="cl-note">${escapeHtml(l.note || err.message)}</span>`;
    }
    const fatal = (l.kind === 'depth' || l.kind === 'budget');
    links += `<li class="chain-link ${fatal ? 'fatal' : ''}">
      <span class="cl-kind ${kindClass}">${escapeHtml(kindLabel)}</span>${body}</li>`;
  });
  box.innerHTML =
    `<h3>⛔ 错误触发链（完整因果路径，顶层已回滚）</h3>
     <div style="color:#ffb4b4;font-size:13px;margin-bottom:8px;">${escapeHtml(err.message)}</div>
     <ul class="chain-list">${links}</ul>`;
  box.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
}

function renderParseError(msg) {
  const box = $('errorChain');
  box.hidden = false;
  box.innerHTML =
    `<h3>⛔ 语句解析失败（未执行，无任何改动）</h3>
     <div style="color:#ffb4b4;font-size:13px;line-height:1.7;font-family:var(--mono);white-space:pre-wrap;">${escapeHtml(msg)}</div>`;
}

/* ============================ 单步渲染 ============================ */

function renderStep(s) {
  const wrap = document.createElement('div');
  wrap.className = 'step kind-' + s.kind;
  wrap.style.marginLeft = Math.min(s.level || 0, 12) * 18 + 'px';

  const icon = {
    statement: s.source === 'trigger' ? '🔗' : '📄',
    trigger: '⚡', skip: '⏭️', change: changeIcon(s.op), truncate: '🧹',
    note: 'ℹ️', result: '✅', error: '❌',
  }[s.kind] || '•';

  let badges = '';
  if (s.layer) badges += `<span class="badge badge-layer">L${s.layer}</span>`;
  if (s.op) badges += `<span class="badge badge-op">${escapeHtml(opLabel(s.op) || s.op)}</span>`;
  if (s.kind === 'trigger' && s.order !== undefined) badges += `<span class="badge badge-order">ORDER ${s.order}</span>`;
  if (s.status === 'skipped') badges += `<span class="badge badge-status-skip">跳过</span>`;
  if (s.status === 'error') badges += `<span class="badge badge-status-error">出错</span>`;
  if (s.status === 'ok' && s.kind === 'statement' && s.source === 'trigger') badges += `<span class="badge badge-status-ok">完成</span>`;

  let sub = '';
  if (s.kind === 'trigger') {
    sub = `${escapeHtml(phaseLabel(s.phase))} · ${escapeHtml(s.event || '')} · 表 ${escapeHtml(s.table || '')}` +
      (s.rid ? ` · 第 ${s.rid} 行` : '') +
      ((s.columns && s.columns.length) ? ` · OF ${s.columns.map(escapeHtml).join(', ')}` : '') +
      (s.when ? ` · WHEN ${escapeHtml(s.when)}` : '');
  } else if (s.kind === 'change') {
    sub = `表 ${escapeHtml(s.table || '')} · 内部行号 rid=${s.rid}`;
  } else if (s.kind === 'truncate') {
    sub = `表 ${escapeHtml(s.table || '')} · 移除 ${(s.removed || []).length} 行（不触发行级触发器）`;
  } else if (s.kind === 'statement' && s.table) {
    sub = (s.source === 'trigger' ? '触发器体内语句' : '用户顶层语句') + ` · 表 ${escapeHtml(s.table)}` +
      (s.affected ? ` · 影响 ${s.affected} 行` : '');
  }

  wrap.innerHTML =
    `<div class="step-head">
       <span class="step-icon">${icon}</span>
       <div style="min-width:0">
         <div class="step-title">${escapeHtml(s.title || '')}</div>
         ${sub ? `<div class="step-sub">${sub}</div>` : ''}
       </div>
       <div class="step-badges">${badges}</div>
     </div>`;

  const body = document.createElement('div');
  body.className = 'step-body';

  if (s.kind === 'statement' && s.sql) {
    const pre = document.createElement('div');
    pre.className = 'step-sql';
    pre.textContent = s.sql;
    body.appendChild(pre);
  }
  if (s.kind === 'skip' && s.skipReason) {
    const d = document.createElement('div');
    d.className = 'skip-reason';
    d.textContent = '原因：' + s.skipReason;
    body.appendChild(d);
  }
  if (s.kind === 'change') {
    body.appendChild(renderDiff(s));
  }
  if (s.kind === 'truncate' && s.removed && s.removed.length) {
    const list = document.createElement('div');
    list.className = 'removed-list';
    const cols = columnsOf(s.table);
    const shown = s.removed.slice(0, 12);
    for (const row of shown) {
      const parts = (cols.length ? cols : Object.keys(row)).map((c) => `${c}=${modelFmt(row[c])}`);
      const d = document.createElement('div');
      d.className = 'removed-row';
      d.textContent = parts.join('  ');
      list.appendChild(d);
    }
    if (s.removed.length > shown.length) {
      const more = document.createElement('div');
      more.className = 'removed-row';
      more.textContent = `… 其余 ${s.removed.length - shown.length} 行从略`;
      list.appendChild(more);
    }
    body.appendChild(list);
  }
  if (s.kind === 'note' && s.detail) {
    const d = document.createElement('div');
    d.className = 'skip-reason';
    d.textContent = s.detail;
    body.appendChild(d);
  }
  if (body.children.length) wrap.appendChild(body);
  return wrap;
}

function changeIcon(op) {
  if (op === 'INSERT') return '➕';
  if (op === 'DELETE') return '🗑️';
  if (op === 'TRUNCATE') return '🧹';
  return '✏️';
}

function renderSelectResult(r) {
  const card = document.createElement('div');
  card.className = 'step kind-statement';
  card.style.marginLeft = '0px';
  const rows = r.rows || [];
  let html = `<div class="step-head"><span class="step-icon">🔎</span>
    <div style="min-width:0"><div class="step-title">SELECT 结果（${rows.length} 行）</div></div>
    <div class="step-badges"><span class="badge badge-op">只读</span></div></div>
    <div class="step-body"><div class="diff-wrap" style="margin-top:0">
      <table class="diff"><thead><tr>${r.columns.map((c) => `<th>${escapeHtml(c)}</th>`).join('')}</tr></thead><tbody>`;
  for (const row of rows.slice(0, 200)) {
    html += '<tr>' + r.columns.map((c) => `<td>${fmtVal(row[c])}</td>`).join('') + '</tr>';
  }
  html += '</tbody></table></div>';
  if (rows.length > 200) html += `<div class="skip-reason" style="margin-top:6px">结果超过 200 行，仅展示前 200 行；完整数据见“表数据”页签。</div>`;
  html += '</div>';
  card.innerHTML = html;
  return card;
}

function modelFmt(v) {
  if (v === null || v === undefined) return 'NULL';
  if (typeof v === 'boolean') return v ? 'true' : 'false';
  return String(v);
}

function renderDiff(s) {
  const wrap = document.createElement('div');
  wrap.className = 'diff-wrap';
  const cols = columnsOf(s.table);
  const keySet = new Set(cols);
  for (const k of Object.keys(s.old || {})) keySet.add(k);
  for (const k of Object.keys(s.new || {})) keySet.add(k);
  const ordered = [...cols, ...[...keySet].filter((k) => !cols.includes(k))];

  const table = document.createElement('table');
  table.className = 'diff';
  table.innerHTML =
    `<thead><tr><th>列</th><th>改前 OLD</th><th></th><th>改后 NEW</th></tr></thead>`;
  const tb = document.createElement('tbody');
  for (const c of ordered) {
    const ov = s.old ? s.old[c] : undefined;
    const nv = s.new ? s.new[c] : undefined;
    const oNull = ov === undefined || ov === null;
    const nNull = nv === undefined || nv === null;
    const same = !oNull && !nNull && looseEqual(ov, nv);
    const tr = document.createElement('tr');
    tr.innerHTML =
      `<td class="col-name">${escapeHtml(c)}</td>` +
      `<td class="${oNull ? '' : (same ? 'val-same' : 'val-old')}">${fmtVal(oNull ? null : ov)}</td>` +
      `<td class="arrow">→</td>` +
      `<td class="${nNull ? '' : (same ? 'val-same' : 'val-new')}">${fmtVal(nNull ? null : nv)}</td>`;
    tb.appendChild(tr);
  }
  table.appendChild(tb);
  wrap.appendChild(table);
  return wrap;
}

function looseEqual(a, b) {
  if (a === null || b === null || a === undefined || b === undefined) return a === b;
  if (typeof a === 'number' && typeof b === 'number') return a === b;
  if ((typeof a === 'number' || typeof a === 'bigint') && typeof b === 'number') return Number(a) === b;
  return String(a) === String(b);
}

/* ============================ 状态/表/触发器/WAL 视图 ============================ */

function renderState() {
  if (!dbState) return;
  $('tableCount').textContent = dbState.tables.length;
  $('trigCount').textContent = dbState.triggers.length;

  // table tabs
  const tt = $('tableTabs');
  tt.innerHTML = '';
  if (!selectedTable || !dbState.tables.some((t) => t.name === selectedTable)) {
    selectedTable = dbState.tables[0]?.name || null;
  }
  for (const t of dbState.tables) {
    const b = document.createElement('button');
    b.className = 'table-tab' + (t.name === selectedTable ? ' active' : '');
    b.textContent = `${t.name} (${(t.rows || []).length})`;
    b.addEventListener('click', () => { selectedTable = t.name; renderState(); });
    tt.appendChild(b);
  }
  renderTableView();
  renderTriggerList();
}

function renderTableView() {
  const view = $('tableView');
  const t = dbState.tables.find((x) => x.name === selectedTable);
  if (!t) { view.innerHTML = '<div class="empty-hint">没有表</div>'; return; }
  const rows = t.rows || [];
  const cols = t.columns.map((c) => c.name);
  let html = '<table class="data"><thead><tr><th>#rid</th>';
  for (const c of t.columns) html += `<th>${escapeHtml(c.name)} <span style="color:#6f80a8">${escapeHtml(c.type)}</span></th>`;
  html += '</tr></thead><tbody>';
  for (const row of rows) {
    const vals = row.vals || row;
    html += `<tr><td class="row-rid">${row.rid ?? ''}</td>`;
    for (const cn of cols) html += `<td>${fmtVal(vals[cn])}</td>`;
    html += '</tr>';
  }
  html += '</tbody></table>';
  if (!rows.length) html += '<div class="empty-hint">（空表）</div>';
  view.innerHTML = html;
}

function renderTriggerList() {
  const box = $('triggerList');
  box.innerHTML = '';
  if (!dbState.triggers.length) {
    box.innerHTML = '<div class="empty-hint">还没有触发器</div>';
    return;
  }
  for (const tr of dbState.triggers) {
    const card = document.createElement('div');
    card.className = 'trig-card';
    const cols = (tr.columns || []).length ? ` OF ${tr.columns.map(escapeHtml).join(', ')}` : '';
    card.innerHTML =
      `<div class="trig-head">
         <span class="trig-name">${escapeHtml(tr.name)}</span>
         <span class="badge badge-order">ORDER ${tr.order}</span>
         <span class="badge badge-layer">${escapeHtml(phaseLabel(tr.phase))}</span>
         <span class="badge badge-op">${escapeHtml(tr.event)}</span>
         <span class="trig-meta">ON ${escapeHtml(tr.table)}${cols}</span>
       </div>` +
      (tr.when ? `<div class="trig-when">WHEN ${escapeHtml(tr.when)}</div>` : '');
    const body = document.createElement('div');
    body.className = 'trig-body';
    for (const b of tr.body || []) {
      const pre = document.createElement('pre');
      pre.textContent = b.text;
      body.appendChild(pre);
    }
    card.appendChild(body);
    box.appendChild(card);
  }
}

async function loadWal() {
  try {
    const resp = await fetch('/api/wal');
    const data = await resp.json();
    $('walPath').textContent = data.path || '';
    const list = $('walList');
    list.innerHTML = '';
    const recs = (data.records || []).slice().reverse();
    if (!recs.length) { list.innerHTML = '<div class="empty-hint">WAL 为空</div>'; return; }
    for (const r of recs) {
      const d = document.createElement('div');
      d.className = 'wal-rec';
      d.innerHTML = `<span class="wal-seq">#${r.seq}</span><span class="wal-sql"></span>`;
      d.querySelector('.wal-sql').textContent = r.sql;
      list.appendChild(d);
    }
  } catch (e) {
    $('walList').innerHTML = '<div class="empty-hint">读取 WAL 失败：' + escapeHtml(e.message) + '</div>';
  }
}

/* ============================ Tabs / 初始化 ============================ */

function switchTab(name) {
  document.querySelectorAll('.tab').forEach((t) => t.classList.toggle('active', t.dataset.tab === name));
  document.querySelectorAll('.tab-pane').forEach((p) => p.classList.toggle('active', p.id === 'tab-' + name));
  if (name === 'wal') loadWal();
}

document.querySelectorAll('.tab').forEach((t) => t.addEventListener('click', () => switchTab(t.dataset.tab)));

$('runBtn').addEventListener('click', () => executeSQL($('sqlEditor').value));
$('sqlEditor').addEventListener('keydown', (e) => {
  if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') { e.preventDefault(); executeSQL($('sqlEditor').value); }
});
$('refreshWal').addEventListener('click', loadWal);
$('resetBtn').addEventListener('click', async () => {
  if (!confirm('重置演示数据？将删除 WAL 日志并重新载入虫草收购站种子（你在网页上做过的改动会全部清除）。')) return;
  try {
    const resp = await fetch('/api/reset', { method: 'POST' });
    const data = await resp.json();
    if (!resp.ok) { toast('重置失败：' + (data.error || resp.status), true); return; }
    dbState = data.state;
    selectedTable = null;
    syncConfigInputs();
    renderState();
    $('traceTree').innerHTML = '';
    $('traceSummary').hidden = true;
    $('errorChain').hidden = true;
    $('traceEmpty').style.display = 'block';
    setBanner('idle', '演示数据已重置 —— 选择左侧场景开始');
    toast('演示数据已重置');
  } catch (e) {
    toast('重置请求异常：' + e.message, true);
  }
});

(async function init() {
  renderScenarios();
  $('sqlEditor').value = DEFAULT_SCENARIO_SQL;
  try {
    const resp = await fetch('/api/state');
    dbState = await resp.json();
    syncConfigInputs();
    renderState();
  } catch (e) {
    setBanner('bad', '无法加载数据库状态：' + e);
  }
})();
