const state = {
  tab: 'overview',
  subtab: 'accounts',
  chartMode: 'tasks', // tasks | usd
  accFilter: 'all',
  selectedAccs: new Set(),
  accountsCache: [],
  proxiesCache: [],
  activeThreads: [],
  timeseries24h: [],
  logsPaused: false,
  logs: [],
  es: null,
};

const $ = (s) => document.querySelector(s);
const $$ = (s) => Array.from(document.querySelectorAll(s));
const fmtUSD = (micro) => '$' + ((Number(micro) || 0) / 1e6).toFixed(4);
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (m) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[m]));

function toast(msg, ms = 3400) {
  const el = $('#toast-bar');
  el.textContent = msg;
  el.classList.remove('hidden');
  clearTimeout(el._t);
  el._t = setTimeout(() => el.classList.add('hidden'), ms);
}

async function apiReq(url, opts = {}) {
  const res = await fetch(url, {
    credentials: 'same-origin',
    headers: { 'Content-Type': 'application/json', ...(opts.headers || {}) },
    ...opts,
  });
  const data = await res.json().catch(() => ({}));
  if (res.status === 401) {
    showLogin();
    throw new Error('Unauthorized');
  }
  if (!res.ok) throw new Error(data.detail || data.error || `HTTP ${res.status}`);
  return data;
}

function showLogin() {
  $('#app-shell').classList.add('hidden');
  $('#login-view').classList.remove('hidden');
  if (state.es) { state.es.close(); state.es = null; }
}

function showApp() {
  $('#login-view').classList.add('hidden');
  $('#app-shell').classList.remove('hidden');
  connectSSE();
  refreshAll();
}

function switchTab(tab) {
  state.tab = tab;
  $$('.tab-panel').forEach((p) => p.classList.toggle('active', p.id === `tab-${tab}`));
  $$('.nav-btn, .bnav-btn').forEach((b) => b.classList.toggle('active', b.dataset.tab === tab));
  const titles = {
    overview: 'Command Center',
    accounts: 'Accounts & Proxy Pool',
    tasks: 'Tasks & Live Telemetry',
    finance: 'Finance & Withdraw Guard',
    settings: 'Hot-Reload Settings',
  };
  $('#page-title').textContent = titles[tab] || tab;
  if (tab === 'overview') loadOverview();
  if (tab === 'accounts') { loadAccounts(); loadProxies(); }
  if (tab === 'tasks') { loadAssignments(); loadLogs(); }
  if (tab === 'finance') loadFinance();
  if (tab === 'settings') { loadSettings(); loadServices(); }
}

function switchSubtab(sub) {
  state.subtab = sub;
  $$('.subtab-btn').forEach((b) => b.classList.toggle('active', b.dataset.subtab === sub));
  $$('.subtab-panel').forEach((p) => p.classList.toggle('active', p.id === `subtab-${sub}`));
}

async function refreshAll() {
  await Promise.allSettled([
    loadOverview(), loadAccounts(), loadProxies(),
    loadAssignments(), loadLogs(), loadFinance(), loadSettings(), loadServices(),
  ]);
}

function pillHTML(label, tone = 'muted') {
  return `<span class="pill pill-${tone}">${esc(label)}</span>`;
}

function statusPill(st) {
  const tone = {
    idle: 'emerald', working: 'cyan', WARMING: 'cyan', PENDING_CONFIRM: 'amber',
    cooldown: 'amber', checkpoint: 'rose', challenge: 'rose', logged_out: 'rose',
    banned: 'rose', disabled: 'muted', confirmed: 'emerald', waiting: 'amber',
    none: 'muted', active: 'emerald', dead: 'rose', degraded: 'amber',
    settled: 'emerald', reported_on_check: 'cyan', verified_pending_report: 'violet',
    canceled: 'rose', ignored: 'amber', expired: 'rose', report_failed: 'rose',
    withdraw: 'emerald', return_deduction: 'rose',
  }[st] || 'muted';
  return pillHTML(st, tone);
}

function protoPill(scheme) {
  const s = (scheme || 'direct').toLowerCase();
  const tone = s === 'socks5' ? 'emerald' : (s === 'https' ? 'violet' : (s === 'http' ? 'cyan' : 'muted'));
  return pillHTML(s.toUpperCase(), tone);
}

// ==================== OVERVIEW & SVG CHARTS ====================

async function loadOverview() {
  const d = await apiReq('/api/v1/overview');
  const st = d.settings || {};
  const isMock = st.mode === 'mock';
  const maxThreads = st.worker_threads || st.max_concurrency || 10;
  state.activeThreads = d.active_threads || [];
  state.timeseries24h = d.timeseries_24h || [];

  $('#badge-mode').textContent = (st.mode || 'mock').toUpperCase();
  $('#badge-mode').className = `pill ${isMock ? 'pill-amber' : 'pill-emerald'}`;
  $('#sidebar-mode-sub').textContent = isMock ? 'MOCK SANDBOX' : 'LIVE PR.SOCIAL';
  $('#badge-workmode').textContent = (st.work_mode || 'fleets').toUpperCase();
  $('#badge-worker').textContent = d.running ? 'RUNNING' : 'STOPPED';
  $('#badge-worker').className = `pill ${d.running ? 'pill-emerald' : 'pill-muted'}`;
  updateThreadsBadges(state.activeThreads.length, maxThreads);

  // Fleet Health Gauge
  const score = Number(d.fleet_health_score ?? 100);
  renderHealthGauge(score);
  const as = d.accounts_stats || {};
  $('#gauge-chips').innerHTML = `
    <span class="chip chip-emerald">Ready <b>${as.ready || 0}</b></span>
    <span class="chip chip-amber">Confirm <b>${as.pending_confirm || 0}</b></span>
    <span class="chip chip-cyan">Warm <b>${as.warming || 0}</b></span>
    <span class="chip chip-amber">Cool <b>${as.cooldown || 0}</b></span>
    <span class="chip chip-rose">Quar <b>${as.quarantined || 0}</b></span>
  `;

  // KPIs
  const s24 = d.summary_24h || {};
  const ok24 = (s24.likes_ok || 0) + (s24.follows_ok || 0);
  $('#kpi-tasks-24h').textContent = String(ok24);
  $('#kpi-sr-badge').textContent = `${(s24.success_rate_pct ?? 100).toFixed(0)}% OK`;
  $('#kpi-tasks-split').textContent = `Like: ${s24.likes_ok || 0} · Follow: ${s24.follows_ok || 0} · Fail: ${s24.failed || 0}`;

  const led = d.ledger || {};
  $('#kpi-frozen').textContent = fmtUSD(led.frozen_micro_usd);
  $('#kpi-frozen-sub').textContent = `On Check: ${fmtUSD(led.on_check_micro_usd)} · Today: ${fmtUSD(led.today_micro_usd)}`;
  $('#kpi-withdrawable').textContent = fmtUSD(led.withdrawable_net_micro_usd);
  $('#kpi-return-risk').textContent = `Return Risk: ${fmtUSD(led.return_risk_micro_usd)}`;
  $('#kpi-return-badge').classList.toggle('hidden', !(led.return_risk_micro_usd > 0));

  // API Health & Dual Rate Bars
  const h = d.pr_health;
  const apiPill = $('#kpi-api-pill');
  if (h) {
    apiPill.textContent = h.redis ? 'REDIS OK' : 'REDIS DOWN';
    apiPill.className = `pill ${h.redis ? 'pill-emerald' : 'pill-rose'}`;
  } else {
    apiPill.textContent = 'STANDBY';
    apiPill.className = 'pill pill-muted';
  }
  const rg = d.rate_guard || {};
  const wU = rg.work_used_per_min || 0, wC = rg.work_cap_per_min || 55;
  const fU = rg.finish_used_per_min || 0, fC = rg.finish_cap_per_min || 55;
  const dayT = d.today_tasks || 0, dayC = d.daily_task_cap || 25000;
  $('#bar-work').style.width = `${Math.min(100, (wU / wC) * 100)}%`;
  $('#lbl-work').textContent = `${wU}/${wC}`;
  $('#bar-report').style.width = `${Math.min(100, (fU / fC) * 100)}%`;
  $('#lbl-report').textContent = `${fU}/${fC}`;
  $('#bar-daily').style.width = `${Math.min(100, (dayT / dayC) * 100)}%`;
  $('#lbl-daily').textContent = `${dayT}/25k`;

  // Sparklines
  renderSparkline('#spark-tasks', state.timeseries24h.map((p) => (p.likes_ok || 0) + (p.follows_ok || 0)), '#06b6d4');
  renderSparkline('#spark-frozen', (led.daily_series || []).map((p) => p.frozen_micro_usd || 0), '#f59e0b');
  renderSparkline('#spark-earn', state.timeseries24h.map((p) => p.earned_micro_usd || 0), '#10b981');

  // Charts
  renderAreaChart24h();
  renderActionDist(s24);
  render14dChart(led.daily_series || []);
  renderActiveThreads();
  renderAlertsFeed(d.recent_alerts || []);

  // MOCK Panel visibility
  $('#mock-panel').classList.toggle('hidden', !isMock);
  if (d.mock) {
    $('#mock-active-scenario').textContent = d.mock.scenario;
    $('#mock-stats-line').textContent = `Settled: ${d.mock.settled_total} · Canceled: ${d.mock.canceled_total} · Ignored: ${d.mock.ignored_total} · Linked: ${d.mock.linked_accounts}`;
  }
}

function updateThreadsBadges(active, max) {
  $('#badge-threads').textContent = `Threads: ${active} / ${max}`;
  $('#sidebar-threads').textContent = `${active} / ${max}`;
  $('#threads-live-count').textContent = `${active} active`;
}

function renderHealthGauge(score) {
  const clamped = Math.max(0, Math.min(100, score));
  const r = 56, cx = 84, cy = 84;
  const arcLen = Math.PI * r;
  const dash = (clamped / 100) * arcLen;
  const color = clamped >= 80 ? '#10b981' : (clamped >= 50 ? '#f59e0b' : '#f43f5e');
  $('#fleet-health-gauge').innerHTML = `
    <svg viewBox="0 0 168 108" width="168" height="108">
      <defs>
        <linearGradient id="gHealth" x1="0%" y1="0%" x2="100%" y2="0%">
          <stop offset="0%" stop-color="#8b5cf6"/>
          <stop offset="55%" stop-color="#06b6d4"/>
          <stop offset="100%" stop-color="${color}"/>
        </linearGradient>
      </defs>
      <path d="M ${cx - r} ${cy} A ${r} ${r} 0 0 1 ${cx + r} ${cy}" fill="none" stroke="#1e293b" stroke-width="11" stroke-linecap="round"/>
      <path d="M ${cx - r} ${cy} A ${r} ${r} 0 0 1 ${cx + r} ${cy}" fill="none" stroke="url(#gHealth)" stroke-width="11" stroke-linecap="round"
            stroke-dasharray="${dash.toFixed(1)} ${arcLen.toFixed(1)}" style="filter:drop-shadow(0 0 6px ${color}66)"/>
      <text x="${cx}" y="${cy - 14}" text-anchor="middle" fill="#eef2ff" font-size="26" font-weight="800" font-family="var(--mono)">${clamped}%</text>
      <text x="${cx}" y="${cy + 4}" text-anchor="middle" fill="#8b9bb4" font-size="9" font-weight="700" letter-spacing="1.2">FLEET HEALTH</text>
    </svg>`;
}

function renderSparkline(sel, values, stroke) {
  const box = $(sel);
  if (!box) return;
  const arr = values.length >= 2 ? values : [0, 0];
  const max = Math.max(1, ...arr);
  const w = 180, h = 30;
  const pts = arr.map((v, i) => `${((i / (arr.length - 1)) * w).toFixed(1)},${(h - 3 - (v / max) * (h - 6)).toFixed(1)}`).join(' ');
  box.innerHTML = `<svg viewBox="0 0 ${w} ${h}" width="100%" height="${h}" preserveAspectRatio="none">
    <polyline fill="none" stroke="${stroke}" stroke-width="2" points="${pts}" stroke-linecap="round" stroke-linejoin="round" style="filter:drop-shadow(0 0 4px ${stroke}88)"/>
  </svg>`;
}

function renderAreaChart24h() {
  const box = $('#area-chart-24h');
  const pts = state.timeseries24h;
  if (!pts.length) {
    box.innerHTML = '<div class="muted">Belum ada data telemetri 24 jam.</div>';
    return;
  }
  const W = 520, H = 180, padL = 10, padR = 10, padT = 14, padB = 24;
  const plotW = W - padL - padR, plotH = H - padT - padB;
  const isUSD = state.chartMode === 'usd';
  $('#area-chart-sub').textContent = isUSD
    ? 'Emerald = Hourly Earning USD (UTC)'
    : 'Cyan = Tasks Completed · Rose = Errors / Cooldown';

  const s1 = pts.map((p) => isUSD ? (p.earned_micro_usd || 0) : ((p.likes_ok || 0) + (p.follows_ok || 0)));
  const s2 = pts.map((p) => isUSD ? 0 : ((p.failed || 0) + (p.rate_limited || 0)));
  const maxV = Math.max(1, ...s1, ...s2);

  const xy = (arr) => arr.map((v, i) => [
    padL + (i / Math.max(1, arr.length - 1)) * plotW,
    padT + plotH - (v / maxV) * plotH,
  ]);
  const c1 = xy(s1), c2 = xy(s2);
  const linePath = (coords) => coords.map((p, i) => `${i === 0 ? 'M' : 'L'}${p[0].toFixed(1)},${p[1].toFixed(1)}`).join(' ');
  const areaPath = (coords) => `${linePath(coords)} L${coords[coords.length - 1][0].toFixed(1)},${(padT + plotH).toFixed(1)} L${coords[0][0].toFixed(1)},${(padT + plotH).toFixed(1)} Z`;

  const col1 = isUSD ? '#10b981' : '#06b6d4';
  const labels = pts.filter((_, i) => i % 4 === 0 || i === pts.length - 1).map((p) => {
    const idx = pts.indexOf(p);
    const x = padL + (idx / Math.max(1, pts.length - 1)) * plotW;
    return `<text x="${x.toFixed(1)}" y="${H - 5}" text-anchor="middle" fill="#64748b" font-size="9" font-family="var(--mono)">${esc(p.label)}</text>`;
  }).join('');

  box.innerHTML = `<svg viewBox="0 0 ${W} ${H}" width="100%" height="186" preserveAspectRatio="none">
    <defs>
      <linearGradient id="gArea1" x1="0" y1="0" x2="0" y2="1">
        <stop offset="0%" stop-color="${col1}" stop-opacity="0.38"/>
        <stop offset="100%" stop-color="${col1}" stop-opacity="0.01"/>
      </linearGradient>
      <linearGradient id="gArea2" x1="0" y1="0" x2="0" y2="1">
        <stop offset="0%" stop-color="#f43f5e" stop-opacity="0.3"/>
        <stop offset="100%" stop-color="#f43f5e" stop-opacity="0.01"/>
      </linearGradient>
    </defs>
    <line x1="${padL}" y1="${padT + plotH}" x2="${W - padR}" y2="${padT + plotH}" stroke="#1e293b"/>
    <line x1="${padL}" y1="${padT + plotH / 2}" x2="${W - padR}" y2="${padT + plotH / 2}" stroke="#1e293b" stroke-dasharray="3 3"/>
    <path d="${areaPath(c1)}" fill="url(#gArea1)"/>
    <path d="${linePath(c1)}" fill="none" stroke="${col1}" stroke-width="2.4" style="filter:drop-shadow(0 0 5px ${col1}88)"/>
    ${!isUSD ? `<path d="${areaPath(c2)}" fill="url(#gArea2)"/><path d="${linePath(c2)}" fill="none" stroke="#f43f5e" stroke-width="2"/>` : ''}
    ${labels}
  </svg>`;
}

function renderActionDist(s24) {
  const lk = s24.likes_ok || 0, fl = s24.follows_ok || 0, fail = s24.failed || 0;
  const tot = Math.max(1, lk + fl + fail);
  $('#action-dist-bar').innerHTML = `
    <div class="dist-track">
      <div class="dist-seg" style="width:${(lk / tot) * 100}%;background:#06b6d4" title="Like: ${lk}"></div>
      <div class="dist-seg" style="width:${(fl / tot) * 100}%;background:#8b5cf6" title="Follow: ${fl}"></div>
      <div class="dist-seg" style="width:${(fail / tot) * 100}%;background:#f43f5e" title="Skip/Fail: ${fail}"></div>
    </div>
    <div class="dist-legend">
      <span><i class="dot dot-cyan"></i>Like: <b class="mono">${lk}</b></span>
      <span><i class="dot dot-violet"></i>Follow: <b class="mono">${fl}</b></span>
      <span><i class="dot dot-rose"></i>Skip/Cancel: <b class="mono">${fail}</b></span>
    </div>`;
}

function render14dChart(series) {
  const box = $('#overview-chart');
  if (!series.length) { box.innerHTML = '<div class="muted">Belum ada data 14 hari UTC.</div>'; return; }
  const maxVal = Math.max(1, ...series.map((p) => (p.frozen_micro_usd || 0) + (p.withdrawable_micro_usd || 0)));
  box.innerHTML = series.map((p) => {
    const fPct = Math.round(((p.frozen_micro_usd || 0) / maxVal) * 100);
    const wPct = Math.round(((p.withdrawable_micro_usd || 0) / maxVal) * 100);
    return `<div class="bar-col" title="${esc(p.utc_date)} | Frozen ${fmtUSD(p.frozen_micro_usd)} | Ready ${fmtUSD(p.withdrawable_micro_usd)}">
      <div class="bar-stack">
        <div class="bar-withdrawable" style="height:${wPct}%"></div>
        <div class="bar-frozen" style="height:${fPct}%"></div>
      </div>
      <div class="bar-lbl">${esc((p.utc_date || '').slice(8))}</div>
    </div>`;
  }).join('');
}

function renderActiveThreads() {
  const box = $('#active-threads-list');
  const list = state.activeThreads || [];
  if (!list.length) {
    box.innerHTML = '<div class="muted">Idle — tidak ada goroutine yang sedang mengeksekusi tugas saat ini.</div>';
    return;
  }
  box.innerHTML = list.map((t) => `
    <div class="thread-row">
      <div class="btn-row">
        <span class="pulse-dot"></span>
        <strong class="mono">#${t.slot_id}</strong>
        <strong>@${esc(t.account_username)}</strong>
        ${pillHTML(t.action_type, t.action_type === 'follow' ? 'violet' : 'cyan')}
        ${protoPill(t.proxy_scheme)}
      </div>
      <div class="btn-row">
        ${pillHTML(t.stage, 'amber')}
        <span class="mono muted">${t.elapsed_ms}ms</span>
      </div>
    </div>`).join('');
}

function renderAlertsFeed(alerts) {
  const box = $('#recent-alerts-feed');
  if (!alerts.length) {
    box.innerHTML = '<div class="muted">Semua sistem normal — tidak ada insiden terbaru.</div>';
    return;
  }
  box.innerHTML = alerts.map((a) => {
    const tone = a.severity === 'CRITICAL' ? 'rose' : (a.severity === 'WARN' ? 'amber' : 'cyan');
    const ts = (a.ts || '').replace('T', ' ').slice(11, 19);
    return `<div class="alert-item">
      ${pillHTML(a.severity, tone)}
      <div class="alert-msg">
        <div><strong>${esc(a.event_code)}</strong> <span class="muted mono">${esc(ts)}</span></div>
        <div class="muted">${esc(a.message)}</div>
      </div>
    </div>`;
  }).join('');
}

// ==================== ACCOUNTS & PROXIES ====================

async function loadAccounts() {
  const d = await apiReq('/api/v1/accounts');
  state.accountsCache = d.accounts || [];
  $('#cnt-sub-acc').textContent = String(state.accountsCache.length);
  renderAccountsGrid();
}

function matchesFilter(a) {
  const f = state.accFilter;
  const q = ($('#acc-search')?.value || '').toLowerCase().trim();
  if (q && !`${a.username} ${a.platform_uid} ${a.proxy_label} ${a.proxy_exit_ip}`.toLowerCase().includes(q)) return false;
  if (f === 'all') return true;
  if (f === 'active') return a.local_status === 'idle' || a.local_status === 'working';
  if (f === 'warming') return a.local_status === 'WARMING' || a.ig_warmup;
  if (f === 'confirm') return a.local_status === 'PENDING_CONFIRM' || a.ig_confirm_state !== 'confirmed';
  if (f === 'cooldown') return a.local_status === 'cooldown';
  if (f === 'challenge') return ['checkpoint', 'challenge', 'logged_out', 'banned'].includes(a.local_status);
  if (f === 'disabled') return !a.enabled || a.local_status === 'disabled';
  return true;
}

function renderAccountsGrid() {
  const box = $('#accounts-cards-grid');
  const activeSet = new Set((state.activeThreads || []).map((t) => t.account_id));
  const filtered = state.accountsCache.filter(matchesFilter);
  updateSelectedCount();

  if (!filtered.length) {
    box.innerHTML = '<div class="glass-card muted">Tidak ada akun yang cocok. Tambah akun atau klik Seed 3 Akun Demo di Overview.</div>';
    return;
  }

  box.innerHTML = filtered.map((a) => {
    const isWorking = activeSet.has(a.id);
    const checked = state.selectedAccs.has(a.id) ? 'checked' : '';
    const sr = a.total_tasks > 0 ? Math.round((a.success_tasks / a.total_tasks) * 100) : 100;
    const likePct = Math.min(100, Math.round(((a.like_day_used || 0) / Math.max(1, a.like_day_cap || 40)) * 100));
    const folPct = Math.min(100, Math.round(((a.follow_day_used || 0) / Math.max(1, a.follow_day_cap || 20)) * 100));
    const proxyBadge = a.proxy_id
      ? `${protoPill(a.proxy_scheme || 'http')} <span class="mono muted">${a.proxy_latency_ms || 0}ms${a.proxy_exit_ip ? ' · ' + esc(a.proxy_exit_ip) : ''}</span>`
      : pillHTML('DIRECT', 'muted');
    const claimOK = a.ig_www_claim && a.ig_www_claim !== '0';

    return `<div class="acc-card ${isWorking ? 'acc-working' : ''}">
      <div class="acc-head">
        <div class="acc-ident">
          <input type="checkbox" ${checked} onchange="toggleSelectAcc(${a.id}, this.checked)">
          <div>
            <div class="acc-user">
              ${isWorking ? '<span class="pulse-dot"></span>' : ''}
              <span>@${esc(a.username)}</span>
              ${statusPill(a.local_status)}
            </div>
            <div class="muted mono">UID ${esc(a.platform_uid || '-')} · ${esc(a.tls_profile)}</div>
          </div>
        </div>
        ${a.is_private ? pillHTML('PRIVATE WARN', 'rose') : pillHTML('PUBLIC OK', 'emerald')}
      </div>

      <div class="acc-badges">
        ${statusPill(a.ig_confirm_state)}
        ${a.ig_warmup ? pillHTML('WARMUP 50%', 'amber') : pillHTML('FULL CAP', 'emerald')}
        ${claimOK ? pillHTML('www-claim OK', 'violet') : pillHTML('claim:0', 'muted')}
        ${proxyBadge}
      </div>

      <div class="acc-quotas">
        <div class="quota-item">
          <div><span>Like Day</span><b class="mono">${a.like_day_used}/${a.like_day_cap}</b></div>
          <div class="prog-track"><div class="prog-fill prog-cyan" style="width:${likePct}%"></div></div>
        </div>
        <div class="quota-item">
          <div><span>Follow Day</span><b class="mono">${a.follow_day_used}/${a.follow_day_cap}</b></div>
          <div class="prog-track"><div class="prog-fill prog-violet" style="width:${folPct}%"></div></div>
        </div>
      </div>

      <div class="acc-metrics">
        <div><span>Tasks</span><strong>${a.total_tasks}</strong></div>
        <div><span>Success</span><strong class="text-emerald">${sr}%</strong></div>
        <div><span>Earned</span><strong class="text-cyan">${fmtUSD(a.earned_micro_usd)}</strong></div>
      </div>

      ${a.last_error ? `<div class="acc-err">${esc(a.last_error)}</div>` : ''}

      <div class="btn-row">
        <button class="btn btn-cyan btn-xs" onclick="testIGSession(${a.id})">Test IG</button>
        <button class="btn btn-ghost btn-xs" onclick="confirmIG(${a.id})">Confirm</button>
        <button class="btn btn-ghost btn-xs" onclick="toggleAccount(${a.id}, ${!a.enabled})">${a.enabled ? 'Pause' : 'Run'}</button>
        <button class="btn btn-ghost btn-xs" onclick="openAccountDetail(${a.id})">Detail</button>
        <button class="btn btn-rose btn-xs" onclick="delAccount(${a.id})">Hapus</button>
      </div>
    </div>`;
  }).join('');
}

window.toggleSelectAcc = (id, checked) => {
  if (checked) state.selectedAccs.add(id); else state.selectedAccs.delete(id);
  updateSelectedCount();
};

function updateSelectedCount() {
  const el = $('#acc-selected-count');
  if (el) el.textContent = `${state.selectedAccs.size} dipilih`;
}

window.openAccountDetail = (id) => {
  const a = state.accountsCache.find((x) => x.id === id);
  if (!a) return;
  $('#detail-acc-title').textContent = `@${a.username} (ID #${a.id})`;
  const proxyOpts = ['<option value="0">Direct (Tanpa Proxy)</option>']
    .concat(state.proxiesCache.map((p) => `<option value="${p.id}" ${a.proxy_id === p.id ? 'selected' : ''}>${esc(p.scheme.toUpperCase())} ${esc(p.host)}:${p.port} (${esc(p.status)})</option>`)).join('');
  $('#detail-acc-body').innerHTML = `
    <div class="acc-badges">
      ${statusPill(a.local_status)} ${statusPill(a.pr_link_status)} ${statusPill(a.ig_confirm_state)}
      ${a.has_cookies ? pillHTML('COOKIE ENCRYPTED', 'emerald') : pillHTML('NO COOKIE', 'rose')}
    </div>
    <div class="muted mono">UID: ${esc(a.platform_uid || '-')} · TLS: ${esc(a.tls_profile)} · www-claim: ${a.ig_www_claim && a.ig_www_claim !== '0' ? 'ACTIVE' : '0'}</div>
    <div class="muted">Last Action: ${esc(a.last_action_at || '-')} · Last Alive: ${esc(a.last_seen_alive_at || '-')}</div>
    <form id="edit-acc-modal-form" class="detail-body">
      <label class="field"><span>Update Sticky Proxy</span><select id="edit-acc-proxy">${proxyOpts}</select></label>
      <label class="field"><span>Ganti Cookie (Write-Only, kosongkan jika tidak diubah)</span><input type="password" id="edit-acc-cookie" placeholder="sessionid=...; csrftoken=..."></label>
      <label class="field"><span>Umur Akun (hari)</span><input type="number" id="edit-acc-age" value="${a.account_age_days || 0}" min="0"></label>
      <button type="submit" class="btn btn-violet btn-sm">Simpan Perubahan Akun</button>
    </form>`;
  $('#account-detail-modal').classList.remove('hidden');
  $('#edit-acc-modal-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const body = {
      proxy_id: parseInt($('#edit-acc-proxy').value, 10),
      account_age_days: parseInt($('#edit-acc-age').value || '0', 10),
    };
    const ck = $('#edit-acc-cookie').value.trim();
    if (ck) body.cookie_string = ck;
    try {
      await apiReq(`/api/v1/accounts/${id}`, { method: 'PATCH', body: JSON.stringify(body) });
      $('#account-detail-modal').classList.add('hidden');
      toast(`Akun @${a.username} diperbarui (TLS pool invalidated)`);
      loadAccounts();
    } catch (err) { toast(err.message); }
  });
};

window.testIGSession = async (id) => {
  try {
    const r = await apiReq(`/api/v1/accounts/${id}/test-session`, { method: 'POST' });
    toast(r.is_private ? `PERINGATAN PRIVAT: ${r.warning}` : `Session ${r.status} (alive=${r.alive}, ${r.latency_ms}ms)`);
    loadAccounts();
  } catch (e) { toast(`Test IG gagal: ${e.message}`); }
};

window.confirmIG = async (id) => {
  try {
    const a = await apiReq(`/api/v1/accounts/${id}/confirm-post`, { method: 'POST' });
    toast(`Confirm @${a.username}: ${a.ig_confirm_state}`);
    loadAccounts(); loadOverview();
  } catch (e) { toast(`Confirm gagal: ${e.message}`); }
};

window.toggleAccount = async (id, enable) => {
  await apiReq(`/api/v1/accounts/${id}/${enable ? 'start' : 'stop'}`, { method: 'POST' });
  loadAccounts(); loadOverview();
};

window.delAccount = async (id) => {
  if (!confirm('Hapus akun ini dari fleet lokal?')) return;
  await apiReq(`/api/v1/accounts/${id}`, { method: 'DELETE' });
  state.selectedAccs.delete(id);
  loadAccounts(); loadOverview();
};

async function loadProxies() {
  const d = await apiReq('/api/v1/proxies');
  const rows = d.proxies || [];
  state.proxiesCache = rows;
  $('#cnt-sub-proxy').textContent = String(rows.length);

  // Sync proxy selector in bulk bar
  const sel = $('#bulk-assign-proxy-select');
  if (sel) {
    sel.innerHTML = '<option value="">Assign Proxy...</option><option value="0">Direct (Lepas Proxy)</option>' +
      rows.map((p) => `<option value="${p.id}">${esc(p.scheme.toUpperCase())} ${esc(p.host)}:${p.port}</option>`).join('');
  }

  $('#proxies-tbody').innerHTML = rows.length ? rows.map((p) => {
    const lat = Number(p.last_latency_ms || 0);
    const latClass = p.status === 'dead' || lat >= 800 ? 'text-rose' : (lat >= 300 ? 'text-amber' : 'text-emerald');
    return `<tr>
      <td>${protoPill(p.scheme)}</td>
      <td><code>${esc(p.host)}:${p.port}</code> ${p.has_auth ? pillHTML('AUTH', 'violet') : ''} <span class="muted">${esc(p.country || '')}</span></td>
      <td><code class="mono">${esc(p.last_exit_ip || '-')}</code></td>
      <td>
        ${statusPill(p.status)}
        <span class="mono ${latClass}">${lat}ms</span>
        ${p.last_error ? `<div class="muted text-rose">${esc(p.last_error)}</div>` : ''}
      </td>
      <td class="mono">${p.assigned_count} / ${p.max_accounts}</td>
      <td>
        <div class="btn-row">
          <button class="btn btn-cyan btn-xs" onclick="testSingleProxy(${p.id})">Test</button>
          <button class="btn btn-rose btn-xs" onclick="delProxy(${p.id})">Hapus</button>
        </div>
      </td>
    </tr>`;
  }).join('') : '<tr><td colspan="6" class="muted">Belum ada proxy. Tambah proxy HTTP, HTTPS, atau SOCKS5 di atas.</td></tr>';
}

window.testSingleProxy = async (id) => {
  try {
    toast('Menguji tunnel proxy...');
    const r = await apiReq(`/api/v1/proxies/${id}/test`, { method: 'POST' });
    toast(r.ok ? `${r.protocol.toUpperCase()} OK · Exit ${r.exit_ip || 'ok'} (${r.latency_ms}ms)` : `Proxy gagal: ${r.error_code} (${r.error})`);
    loadProxies(); loadAccounts();
  } catch (e) { toast(e.message); }
};

window.delProxy = async (id) => {
  await apiReq(`/api/v1/proxies/${id}`, { method: 'DELETE' });
  loadProxies(); loadAccounts();
};

// ==================== TASKS & LIVE LOGS ====================

async function loadAssignments() {
  const d = await apiReq('/api/v1/assignments?limit=60');
  const rows = d.assignments || [];
  const now = Date.now();
  $('#assignments-tbody').innerHTML = rows.length ? rows.map((a) => {
    const expMs = new Date(a.expires_at).getTime() - now;
    const ttlTxt = expMs > 0 ? `${Math.floor(expMs / 1000)}s` : 'expired';
    const actTone = a.action === 'follow' ? 'violet' : 'cyan';
    return `<tr>
      <td><code>#${a.order_id}</code></td>
      <td><strong>@${esc(a.account_username || a.account_id)}</strong></td>
      <td>${pillHTML(a.action, actTone)} <code>${esc(a.target_url)}</code></td>
      <td class="mono">${fmtUSD(a.reward_micro_usd)}</td>
      <td>${statusPill(a.state)}</td>
      <td class="mono muted">${esc(ttlTxt)}</td>
    </tr>`;
  }).join('') : '<tr><td colspan="6" class="muted">Belum ada assignment.</td></tr>';
}

async function loadLogs() {
  const d = await apiReq('/api/v1/logs?limit=150');
  state.logs = (d.logs || []).reverse();
  renderLogs();
}

function renderLogs() {
  const comp = $('#log-comp-filter').value;
  const lvl = $('#log-level-filter').value;
  const q = ($('#log-search').value || '').toLowerCase();
  const box = $('#live-log-console');
  const filtered = state.logs.filter((l) =>
    (!comp || l.component === comp) &&
    (!lvl || l.level === lvl) &&
    (!q || `${l.component} ${l.event_code} ${l.message}`.toLowerCase().includes(q))
  );
  box.innerHTML = filtered.slice(-220).map((l, idx) => {
    const ts = (l.ts || '').replace('T', ' ').slice(11, 19);
    return `<div class="log-row" onclick="inspectLog(${l.id || idx})">
      <span class="log-ts">${esc(ts)}</span>
      <span class="log-${esc(l.level)}">[${esc(l.level.toUpperCase())}]</span>
      <span class="pill pill-muted">${esc(l.component)}</span>
      <span>${esc(l.message)}</span>
    </div>`;
  }).join('');
  if (!state.logsPaused) box.scrollTop = box.scrollHeight;
}

window.inspectLog = (id) => {
  const entry = state.logs.find((l, i) => (l.id || i) === id);
  if (!entry) return;
  $('#log-detail-pre').textContent = JSON.stringify(entry, null, 2);
  $('#log-detail-modal').classList.remove('hidden');
};

// ==================== FINANCE & WITHDRAW GUARD ====================

async function loadFinance() {
  const [sum, accs, payouts] = await Promise.all([
    apiReq('/api/v1/ledger/summary?days=14'),
    apiReq('/api/v1/ledger/accounts'),
    apiReq('/api/v1/ledger/payouts'),
  ]);
  $('#fin-utc-dates').textContent = `Today UTC: ${sum.today_utc} · Yesterday UTC: ${sum.yesterday_utc} (Hold 24–48h)`;
  $('#fin-total-unpaid').textContent = `Total Unpaid: ${fmtUSD(sum.total_unpaid_micro_usd)}`;
  $('#fin-today').textContent = fmtUSD(sum.today_micro_usd);
  $('#fin-yest').textContent = fmtUSD(sum.yesterday_micro_usd);
  $('#fin-withdrawable').textContent = fmtUSD(sum.withdrawable_net_micro_usd);
  $('#fin-return-risk').textContent = fmtUSD(sum.return_risk_micro_usd);
  $('#fin-paid-out').textContent = fmtUSD(sum.total_paid_out_micro_usd);

  const tot = Math.max(1, (sum.today_micro_usd || 0) + (sum.yesterday_micro_usd || 0) + (sum.withdrawable_net_micro_usd || 0));
  $('#hold-seg-today').style.width = `${((sum.today_micro_usd || 0) / tot) * 100}%`;
  $('#hold-seg-yest').style.width = `${((sum.yesterday_micro_usd || 0) / tot) * 100}%`;
  $('#hold-seg-ready').style.width = `${((sum.withdrawable_net_micro_usd || 0) / tot) * 100}%`;

  const banner = $('#withdraw-status-banner');
  if (sum.return_risk_micro_usd > 0) {
    banner.className = 'withdraw-banner banner-danger';
    $('#withdraw-banner-title').textContent = `TAHAN WITHDRAW — Eksposur SOFTWARE_RETURN_NEEDED ${fmtUSD(sum.return_risk_micro_usd)}`;
    $('#withdraw-banner-desc').textContent = 'Ada akun penyumbang yang bermasalah/mati. Lakukan Return di PR.SOCIAL Dashboard lalu klik Tandai Return Akun.';
  } else if (sum.withdrawable_net_micro_usd > 0) {
    banner.className = 'withdraw-banner banner-ok';
    $('#withdraw-banner-title').textContent = `AMAN WITHDRAW — Estimasi Siap Tarik ${fmtUSD(sum.withdrawable_net_micro_usd)}`;
    $('#withdraw-banner-desc').textContent = 'Disarankan tetap klik Run Pre-Withdraw Check (Paralel) sesaat sebelum menarik saldo.';
  } else {
    banner.className = 'withdraw-banner banner-warn';
    $('#withdraw-banner-title').textContent = 'Saldo Masih Dalam 24–48h UTC SOFTWARE_HOLD';
    $('#withdraw-banner-desc').textContent = 'Earning hari ini & kemarin UTC akan otomatis masuk Withdrawable setelah hari UTC berikutnya berakhir.';
  }

  const rows = accs.accounts || [];
  $('#finance-accounts-tbody').innerHTML = rows.length ? rows.map((a) => {
    const tone = a.risk_category === 'return_needed' ? 'rose' : (a.risk_category === 'checking_risk' ? 'amber' : 'emerald');
    return `<tr>
      <td><strong>@${esc(a.username)}</strong></td>
      <td>${statusPill(a.local_status)}</td>
      <td><strong class="mono">${fmtUSD(a.unpaid_micro_usd)}</strong> <span class="muted">(${a.tasks_since_payout} tasks)</span></td>
      <td>${pillHTML(a.risk_category, tone)} <span class="muted">${esc(a.risk_reason)}</span></td>
      <td><button class="btn btn-rose btn-xs" onclick="markReturnAccount(${a.account_id}, '${esc(a.username)}')">Tandai Return Akun</button></td>
    </tr>`;
  }).join('') : '<tr><td colspan="5" class="muted">Belum ada akun penyumbang earning pada siklus ini.</td></tr>';

  const plist = payouts.payouts || [];
  $('#payouts-tbody').innerHTML = plist.length ? plist.map((p) => `
    <tr>
      <td class="mono">#${p.id}</td>
      <td>${statusPill(p.kind)}</td>
      <td class="mono"><strong>${fmtUSD(p.settled_micro_usd)}</strong></td>
      <td>${esc(p.note || '-')}</td>
      <td class="mono muted">${esc((p.created_at || '').replace('T', ' ').slice(0, 19))}</td>
    </tr>`).join('') : '<tr><td colspan="5" class="muted">Belum ada riwayat payout/return.</td></tr>';
}

window.markReturnAccount = async (accountId, username) => {
  if (!confirm(`Tandai SOFTWARE_RETURN_NEEDED selesai untuk @${username}?`)) return;
  await apiReq('/api/v1/ledger/return-account', {
    method: 'POST',
    body: JSON.stringify({ account_id: accountId, note: `Manual return recorded for @${username}` }),
  });
  toast(`Return akun @${username} tercatat`);
  loadFinance(); loadOverview(); loadAccounts();
};

// ==================== SETTINGS & SERVICES ====================

async function loadSettings() {
  const s = await apiReq('/api/v1/settings');
  $('#set-mode').value = s.mode || 'mock';
  $('#set-work-mode').value = s.work_mode || 'fleets';
  $('#set-token-mask').textContent = s.has_api_token ? s.api_token_masked : 'belum diisi';
  $('#set-api-token').value = '';
  $('#set-base-url').value = s.prsocial_base_url || 'https://api.pr.social/api/v1';
  $('#set-worker-threads').value = s.worker_threads || s.max_concurrency || 10;
  $('#set-health-threads').value = s.healthcheck_threads || 15;
  $('#set-batch').value = s.batch_size || 50;
  $('#set-flush-size').value = s.report_flush_size || 25;
  $('#set-flush-sec').value = s.report_flush_sec || 4;
  $('#set-poll').value = s.poll_interval_sec || 10;
  $('#set-per-sec').value = s.global_per_sec_limit || 10;
  $('#set-delay-min').value = s.min_action_delay_sec;
  $('#set-delay-max').value = s.max_action_delay_sec;
  $('#set-like-h').value = s.like_hour_cap;
  $('#set-like-d').value = s.like_day_cap;
  $('#set-follow-h').value = s.follow_hour_cap;
  $('#set-follow-d').value = s.follow_day_cap;
  $('#set-warmup-days').value = s.warmup_days;
  $('#set-warmup-pct').value = s.warmup_factor_percent;
  $('#set-cooldown-min').value = s.cooldown_minutes || 15;
  $('#set-like-ver').value = s.like_verify_minutes;
  $('#set-follow-ver').value = s.follow_verify_hours;
  $('#set-auto-confirm').checked = !!s.auto_confirm_ig;
  $('#set-proxy-scheme').value = s.default_proxy_scheme || 'http';
  $('#set-proxy-timeout').value = s.proxy_timeout_sec || 10;
  $('#set-proxy-fail').value = s.proxy_fail_threshold || 3;
  $('#set-tg-status').textContent = s.has_telegram_token ? 'terkonfigurasi' : 'tidak aktif';
  $('#set-tg-token').value = '';
  $('#set-tg-chat').value = s.telegram_chat_id || '';
}

async function loadServices() {
  const d = await apiReq('/api/v1/services');
  const rows = d.services || [];
  $('#services-tbody').innerHTML = rows.length ? rows.map((sv) => `
    <tr>
      <td><code>${sv.service_id}</code></td>
      <td>${esc(sv.platform)} / ${pillHTML(sv.action, sv.action === 'follow' ? 'violet' : 'cyan')}</td>
      <td>${esc(sv.name)}</td>
      <td class="mono">${fmtUSD(sv.reward_micro_usd)}</td>
      <td class="mono">${sv.available}</td>
      <td>
        ${!sv.software_allowed
          ? pillHTML('NOT FOR SOFTWARE', 'rose')
          : `<button class="btn btn-xs ${sv.enabled ? 'btn-emerald' : 'btn-ghost'}" onclick="toggleService(${sv.service_id}, ${!sv.enabled})">${sv.enabled ? 'Aktif' : 'Nonaktif'}</button>`}
      </td>
    </tr>`).join('') : '<tr><td colspan="6" class="muted">Klik Sync /services untuk memuat layanan.</td></tr>';
}

window.toggleService = async (id, enabled) => {
  try {
    await apiReq(`/api/v1/services/${id}`, { method: 'PATCH', body: JSON.stringify({ enabled }) });
    loadServices();
  } catch (e) { toast(e.message); }
};

// ==================== SSE STREAM ====================

function connectSSE() {
  if (state.es) state.es.close();
  const es = new EventSource('/api/v1/stream');
  state.es = es;
  es.addEventListener('connected', () => {
    $('#sse-indicator').textContent = 'LIVE';
    $('#sse-indicator').className = 'pill pill-emerald';
    $('#live-sse-text').textContent = 'SSE LIVE';
  });
  es.addEventListener('log', (ev) => {
    try {
      const parsed = JSON.parse(ev.data);
      if (parsed.payload) {
        state.logs.push(parsed.payload);
        if (state.logs.length > 320) state.logs.shift();
        renderLogs();
      }
    } catch {}
  });
  es.addEventListener('threads', (ev) => {
    try {
      const p = JSON.parse(ev.data).payload || {};
      state.activeThreads = p.active || [];
      updateThreadsBadges(state.activeThreads.length, p.threads || 10);
      if (state.tab === 'overview') renderActiveThreads();
      if (state.tab === 'accounts') renderAccountsGrid();
    } catch {}
  });
  es.addEventListener('bulk_progress', (ev) => {
    try {
      const p = JSON.parse(ev.data).payload || {};
      const pct = Math.round(((p.done || 0) / Math.max(1, p.total || 1)) * 100);
      const bar = $('#bulk-progress-bar');
      bar.classList.remove('hidden');
      $('#bulk-progress-label').textContent = `Paralel ${p.op}: ${p.done}/${p.total} (${p.username || ('proxy #' + p.proxy_id)})`;
      $('#bulk-progress-pct').textContent = `${pct}%`;
      $('#bulk-progress-fill').style.width = `${pct}%`;
      if (p.done >= p.total) {
        clearTimeout(bar._hideT);
        bar._hideT = setTimeout(() => bar.classList.add('hidden'), 2400);
      }
    } catch {}
  });
  es.addEventListener('kpi', () => {
    loadOverview().catch(() => {});
    if (state.tab === 'tasks') loadAssignments().catch(() => {});
    if (state.tab === 'accounts') loadAccounts().catch(() => {});
    if (state.tab === 'finance') loadFinance().catch(() => {});
  });
  es.onerror = () => {
    $('#sse-indicator').textContent = 'RECONNECTING';
    $('#sse-indicator').className = 'pill pill-amber';
    $('#live-sse-text').textContent = 'RECONNECT';
  };
}

// ==================== EVENT BINDINGS ====================

$$('.nav-btn, .bnav-btn').forEach((b) => b.addEventListener('click', () => switchTab(b.dataset.tab)));
$$('.subtab-btn').forEach((b) => b.addEventListener('click', () => switchSubtab(b.dataset.subtab)));

$('#btn-chart-tasks').addEventListener('click', () => {
  state.chartMode = 'tasks';
  $('#btn-chart-tasks').classList.add('active');
  $('#btn-chart-usd').classList.remove('active');
  renderAreaChart24h();
});
$('#btn-chart-usd').addEventListener('click', () => {
  state.chartMode = 'usd';
  $('#btn-chart-usd').classList.add('active');
  $('#btn-chart-tasks').classList.remove('active');
  renderAreaChart24h();
});

$('#login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  $('#login-err').classList.add('hidden');
  try {
    await apiReq('/api/v1/auth/login', {
      method: 'POST',
      body: JSON.stringify({ username: $('#login-user').value, password: $('#login-pass').value }),
    });
    showApp();
  } catch (err) {
    $('#login-err').textContent = err.message;
    $('#login-err').classList.remove('hidden');
  }
});

$('#btn-logout').addEventListener('click', async () => {
  await fetch('/api/v1/auth/logout', { method: 'POST' });
  showLogin();
});

$('#btn-global-start').addEventListener('click', async () => {
  await apiReq('/api/v1/worker/start', { method: 'POST' });
  toast('Parallel Fleet Worker dimulai');
  loadOverview();
});
$('#btn-global-stop').addEventListener('click', async () => {
  await apiReq('/api/v1/worker/stop', { method: 'POST' });
  toast('Worker dihentikan & micro-batch /report di-flush');
  loadOverview();
});
$('#btn-refresh-alerts').addEventListener('click', () => loadOverview());

// MOCK Panel
$('#btn-mock-seed').addEventListener('click', async () => {
  try {
    const r = await apiReq('/api/v1/mock/seed', { method: 'POST' });
    toast(`Seed selesai (${r.created} akun demo ditambahkan)`);
    refreshAll();
  } catch (e) { toast(e.message); }
});
$('#btn-mock-tick').addEventListener('click', async () => {
  try {
    await apiReq('/api/v1/worker/tick', { method: 'POST' });
    toast('1 siklus Fleets selesai dieksekusi');
    refreshAll();
  } catch (e) { toast(e.message); }
});
$$('.mock-sc-btn').forEach((btn) => btn.addEventListener('click', async () => {
  try {
    await apiReq('/api/v1/mock/scenario', { method: 'POST', body: JSON.stringify({ scenario: btn.dataset.sc, retry_after: 5 }) });
    toast(`Skenario MOCK: ${btn.dataset.sc}`);
    loadOverview();
  } catch (e) { toast(e.message); }
}));

// Accounts & Bulk Bar
$$('#acc-filter-pills .fpill').forEach((b) => b.addEventListener('click', () => {
  state.accFilter = b.dataset.filter;
  $$('#acc-filter-pills .fpill').forEach((x) => x.classList.toggle('active', x === b));
  renderAccountsGrid();
}));
$('#acc-search').addEventListener('input', renderAccountsGrid);
$('#acc-select-all').addEventListener('change', (e) => {
  const filtered = state.accountsCache.filter(matchesFilter);
  if (e.target.checked) filtered.forEach((a) => state.selectedAccs.add(a.id));
  else state.selectedAccs.clear();
  renderAccountsGrid();
});

$('#btn-bulk-test-ig').addEventListener('click', async () => {
  try {
    const ids = Array.from(state.selectedAccs);
    const r = await apiReq('/api/v1/accounts/bulk-test', { method: 'POST', body: JSON.stringify({ account_ids: ids }) });
    toast(`Bulk Test IG selesai: ${r.alive}/${r.tested} hidup (${r.private_warning} privat)`);
    loadAccounts(); loadOverview();
  } catch (e) { toast(e.message); }
});
$('#btn-bulk-resume').addEventListener('click', async () => {
  const ids = Array.from(state.selectedAccs);
  if (!ids.length) return toast('Pilih akun terlebih dahulu');
  const r = await apiReq('/api/v1/accounts/bulk-action', { method: 'POST', body: JSON.stringify({ account_ids: ids, action: 'resume' }) });
  toast(`${r.updated} akun dilanjutkan`);
  loadAccounts();
});
$('#btn-bulk-pause').addEventListener('click', async () => {
  const ids = Array.from(state.selectedAccs);
  if (!ids.length) return toast('Pilih akun terlebih dahulu');
  const r = await apiReq('/api/v1/accounts/bulk-action', { method: 'POST', body: JSON.stringify({ account_ids: ids, action: 'pause' }) });
  toast(`${r.updated} akun dijeda`);
  loadAccounts();
});
$('#btn-bulk-assign-proxy').addEventListener('click', async () => {
  const ids = Array.from(state.selectedAccs);
  const pidRaw = $('#bulk-assign-proxy-select').value;
  if (!ids.length || pidRaw === '') return toast('Pilih akun dan proxy terlebih dahulu');
  const r = await apiReq('/api/v1/accounts/bulk-action', { method: 'POST', body: JSON.stringify({ account_ids: ids, action: 'assign_proxy', proxy_id: parseInt(pidRaw, 10) }) });
  toast(`Proxy diterapkan ke ${r.updated} akun`);
  loadAccounts(); loadProxies();
});

$('#add-account-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    await apiReq('/api/v1/accounts', {
      method: 'POST',
      body: JSON.stringify({
        platform: 'instagram',
        username: $('#acc-username').value,
        cookie_string: $('#acc-cookie').value,
        proxy_string: $('#acc-proxy').value,
        default_proxy_scheme: $('#acc-proxy-scheme').value,
        country: $('#acc-country').value,
        account_age_days: parseInt($('#acc-age').value || '0', 10),
      }),
    });
    e.target.reset();
    toast('Akun ditambahkan & terenkripsi AES-256-GCM');
    loadAccounts(); loadProxies(); loadOverview();
  } catch (err) { toast(`Gagal: ${err.message}`); }
});

$('#add-proxy-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    await apiReq('/api/v1/proxies', {
      method: 'POST',
      body: JSON.stringify({
        proxy_string: $('#proxy-str').value,
        default_scheme: $('#proxy-scheme').value,
        country: $('#proxy-country').value,
        label: $('#proxy-label').value,
        max_accounts: 1,
      }),
    });
    e.target.reset();
    toast('Proxy berhasil ditambahkan');
    loadProxies();
  } catch (err) { toast(`Gagal: ${err.message}`); }
});

$('#btn-sync-prsocial').addEventListener('click', async () => {
  try {
    const r = await apiReq('/api/v1/accounts/sync-prsocial', { method: 'POST' });
    const parts = [`added=${r.added || 0}`, `active=${r.total_active || 0}`];
    if (r.on_site && r.on_site.length) parts.push(`DITOLAK on_site=${r.on_site.join(',')}`);
    if (r.taken && r.taken.length) parts.push(`taken=${r.taken.join(',')}`);
    if (r.invalid && r.invalid.length) parts.push(`invalid=${r.invalid.join(',')}`);
    toast(`Sync PR.SOCIAL: ${parts.join(' · ')}`, 6000);
    loadAccounts(); loadOverview();
  } catch (e) { toast(e.message); }
});

$('#btn-check-proxies').addEventListener('click', async () => {
  try {
    const r = await apiReq('/api/v1/proxies/bulk-test', { method: 'POST', body: JSON.stringify({}) });
    toast(`Parallel Test Proxy: ${r.active}/${r.checked} aktif, ${r.dead} bermasalah`);
    loadProxies(); loadAccounts();
  } catch (e) { toast(e.message); }
});

// Modals
$('#btn-open-bulk').addEventListener('click', () => $('#bulk-modal').classList.remove('hidden'));
$('#btn-close-bulk').addEventListener('click', () => $('#bulk-modal').classList.add('hidden'));
$('#btn-open-bulk-proxy').addEventListener('click', () => $('#bulk-proxy-modal').classList.remove('hidden'));
$('#btn-close-bulk-proxy').addEventListener('click', () => $('#bulk-proxy-modal').classList.add('hidden'));
$('#btn-close-detail').addEventListener('click', () => $('#account-detail-modal').classList.add('hidden'));
$('#btn-close-log-detail').addEventListener('click', () => $('#log-detail-modal').classList.add('hidden'));
$('#btn-open-withdraw').addEventListener('click', () => $('#withdraw-modal').classList.remove('hidden'));
$('#btn-close-withdraw').addEventListener('click', () => $('#withdraw-modal').classList.add('hidden'));

async function runBulk(dryRun) {
  const r = await apiReq('/api/v1/accounts/bulk-import', {
    method: 'POST',
    body: JSON.stringify({
      text: $('#bulk-text').value,
      default_proxy_scheme: $('#bulk-proxy-scheme').value,
      dry_run: dryRun,
    }),
  });
  $('#bulk-preview-wrap').classList.remove('hidden');
  $('#bulk-preview-tbody').innerHTML = (r.results || []).map((row) => `
    <tr>
      <td class="mono">${row.line}</td>
      <td>@${esc(row.username || '-')}</td>
      <td class="mono">${esc(row.platform_uid || '-')}</td>
      <td>${row.has_session && row.has_csrf ? pillHTML('OK', 'emerald') : pillHTML('ERR', 'rose')}</td>
      <td>${row.proxy_label ? `${protoPill(row.proxy_protocol)} <code>${esc(row.proxy_label)}</code>` : '<span class="muted">Direct</span>'}</td>
      <td>${row.ok ? pillHTML(dryRun ? 'VALID' : 'IMPORTED', 'emerald') : `<span class="text-rose">${esc(row.error)}</span>`}</td>
    </tr>`).join('');
  if (!dryRun) {
    loadAccounts(); loadProxies(); loadOverview();
    toast(`Bulk Import selesai: ${r.ok} sukses, ${r.failed} gagal`);
  }
}
$('#btn-bulk-dryrun').addEventListener('click', () => runBulk(true));
$('#btn-bulk-commit').addEventListener('click', () => runBulk(false));

$('#btn-bulk-proxy-commit').addEventListener('click', async () => {
  const r = await apiReq('/api/v1/proxies/bulk-import', {
    method: 'POST',
    body: JSON.stringify({
      text: $('#bulk-proxy-text').value,
      default_scheme: $('#bulk-proxy-only-scheme').value,
      country: $('#bulk-proxy-only-country').value,
    }),
  });
  $('#bulk-proxy-modal').classList.add('hidden');
  toast(`Bulk Proxy: ${r.added} ditambah, ${r.failed} gagal`);
  loadProxies();
});

// Logs & Finance
$('#btn-refresh-tasks').addEventListener('click', () => { loadAssignments(); loadLogs(); });
$('#log-comp-filter').addEventListener('change', renderLogs);
$('#log-level-filter').addEventListener('change', renderLogs);
$('#log-search').addEventListener('input', renderLogs);
$('#btn-pause-logs').addEventListener('click', () => {
  state.logsPaused = !state.logsPaused;
  $('#btn-pause-logs').textContent = state.logsPaused ? 'Resume Auto-Scroll' : 'Pause Auto-Scroll';
});

$('#btn-pre-withdraw').addEventListener('click', async () => {
  try {
    const r = await apiReq('/api/v1/ledger/pre-withdraw-check', { method: 'POST' });
    toast(r.recommendation, 5500);
    loadFinance(); loadAccounts(); loadOverview();
  } catch (e) { toast(e.message); }
});

$('#withdraw-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    await apiReq('/api/v1/ledger/payouts', {
      method: 'POST',
      body: JSON.stringify({ amount_usd: parseFloat($('#withdraw-usd').value || '0'), note: $('#withdraw-note').value }),
    });
    $('#withdraw-modal').classList.add('hidden');
    toast('Siklus withdraw ditutup');
    loadFinance(); loadOverview();
  } catch (err) { toast(err.message); }
});

// Settings
$('#btn-test-api-health').addEventListener('click', async () => {
  try {
    const h = await apiReq('/api/v1/api-health');
    toast(`PR.SOCIAL API OK · v${h.version} · Redis=${h.redis}`);
  } catch (e) { toast(`API Health gagal: ${e.message}`); }
});

$('#settings-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const payload = {
    mode: $('#set-mode').value,
    work_mode: $('#set-work-mode').value,
    prsocial_base_url: $('#set-base-url').value,
    worker_threads: parseInt($('#set-worker-threads').value, 10),
    healthcheck_threads: parseInt($('#set-health-threads').value, 10),
    batch_size: parseInt($('#set-batch').value, 10),
    report_flush_size: parseInt($('#set-flush-size').value, 10),
    report_flush_sec: parseInt($('#set-flush-sec').value, 10),
    poll_interval_sec: parseInt($('#set-poll').value, 10),
    global_per_sec_limit: parseInt($('#set-per-sec').value, 10),
    min_action_delay_sec: parseInt($('#set-delay-min').value, 10),
    max_action_delay_sec: parseInt($('#set-delay-max').value, 10),
    like_hour_cap: parseInt($('#set-like-h').value, 10),
    like_day_cap: parseInt($('#set-like-d').value, 10),
    follow_hour_cap: parseInt($('#set-follow-h').value, 10),
    follow_day_cap: parseInt($('#set-follow-d').value, 10),
    warmup_days: parseInt($('#set-warmup-days').value, 10),
    warmup_factor_percent: parseInt($('#set-warmup-pct').value, 10),
    cooldown_minutes: parseInt($('#set-cooldown-min').value, 10),
    like_verify_minutes: parseInt($('#set-like-ver').value, 10),
    follow_verify_hours: parseInt($('#set-follow-ver').value, 10),
    auto_confirm_ig: $('#set-auto-confirm').checked,
    default_proxy_scheme: $('#set-proxy-scheme').value,
    proxy_timeout_sec: parseInt($('#set-proxy-timeout').value, 10),
    proxy_fail_threshold: parseInt($('#set-proxy-fail').value, 10),
    telegram_chat_id: $('#set-tg-chat').value.trim(),
  };
  const tok = $('#set-api-token').value.trim();
  if (tok) payload.api_token = tok;
  const tgTok = $('#set-tg-token').value.trim();
  if (tgTok) payload.telegram_bot_token = tgTok;
  try {
    await apiReq('/api/v1/settings', { method: 'PATCH', body: JSON.stringify(payload) });
    toast('Pengaturan disimpan & langsung aktif (hot-reload)');
    loadSettings(); loadOverview();
  } catch (err) { toast(err.message); }
});

$('#btn-sync-services').addEventListener('click', async () => {
  try {
    await apiReq('/api/v1/services/sync', { method: 'POST' });
    toast('Katalog /services tersinkron');
    loadServices();
  } catch (e) { toast(e.message); }
});

(async function init() {
  try {
    const me = await fetch('/api/v1/auth/me', { credentials: 'same-origin' }).then((r) => r.json());
    if (me.authenticated) showApp(); else showLogin();
  } catch {
    showLogin();
  }
})();
