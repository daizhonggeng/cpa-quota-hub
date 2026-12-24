package main

func renderPanelHTML() string {
	return `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>CPA Quota Hub</title>
<style>
  :root { color-scheme: dark light; --bg:#0f172a; --card:#1e293b; --fg:#e2e8f0; --muted:#94a3b8; --ok:#22c55e; --warn:#f59e0b; --err:#ef4444; --border:#334155; }
  @media (prefers-color-scheme: light) { :root { --bg:#f8fafc; --card:#ffffff; --fg:#0f172a; --muted:#64748b; --border:#e2e8f0; } }
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; background: var(--bg); color: var(--fg); margin: 0; padding: 24px; }
  .wrap { max-width: 1080px; margin: 0 auto; }
  .header { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 12px; margin-bottom: 20px; }
  .controls { display: flex; gap: 8px; flex-wrap: wrap; align-items: center; }
  input, select, button { padding: 8px 12px; border-radius: 8px; border: 1px solid var(--border); background: var(--card); color: var(--fg); font-size: 13px; }
  button { cursor: pointer; font-weight: 600; }
  .grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(290px, 1fr)); gap: 14px; margin-top: 16px; }
  .card { background: var(--card); border: 1px solid var(--border); border-radius: 12px; padding: 16px; }
  .title { display: flex; justify-content: space-between; align-items: center; margin-bottom: 10px; font-weight: 600; }
  .badge { font-size: 11px; padding: 2px 8px; border-radius: 999px; text-transform: uppercase; }
  .available { background: rgba(34,197,94,.18); color: var(--ok); }
  .exhausted { background: rgba(245,158,11,.18); color: var(--warn); }
  .error, .disabled, .unsupported { background: rgba(239,68,68,.18); color: var(--err); }
  .bar-row { margin: 8px 0; }
  .bar-meta { display: flex; justify-content: space-between; font-size: 12px; color: var(--muted); margin-bottom: 4px; }
  .track { height: 7px; border-radius: 999px; background: var(--border); overflow: hidden; }
  .fill { height: 100%; background: var(--ok); transition: width .2s; }
  .fill.low { background: var(--warn); }
  .fill.zero { background: var(--err); }
  .meta { font-size: 12px; color: var(--muted); }
  pre { background: var(--card); border: 1px solid var(--border); border-radius: 10px; padding: 12px; overflow: auto; font-size: 12px; }
</style>
</head>
<body>
<div class="wrap">
  <div class="header">
    <div>
      <h2 style="margin:0;">CPA Quota Hub</h2>
      <div class="meta" id="subtitle">Unified multi-channel quota overview</div>
    </div>
    <div class="controls">
      <select id="mode">
        <option value="management">Management Key</option>
        <option value="readonly">Read-Only Token</option>
      </select>
      <input id="token" type="password" placeholder="Key or Read-Only Token" />
      <button id="loadBtn">Load</button>
      <button id="refreshBtn">Force Refresh</button>
    </div>
  </div>
  <div id="status" class="meta"></div>
  <div id="cards" class="grid"></div>
</div>
<script>
(function(){
  const modeEl = document.getElementById('mode');
  const tokenEl = document.getElementById('token');
  const statusEl = document.getElementById('status');
  const cardsEl = document.getElementById('cards');
  const subtitleEl = document.getElementById('subtitle');

  function detectManagementKey() {
    try {
      const keys = ['cpa_management_key', 'managementKey', 'management_key', 'cpamp_management_key'];
      for (const k of keys) {
        const v = localStorage.getItem(k);
        if (v && v.trim()) return v.trim();
      }
      for (let i = 0; i < localStorage.length; i++) {
        const k = localStorage.key(i) || '';
        if (k.toLowerCase().includes('management') || k.toLowerCase().includes('auth')) {
          const raw = localStorage.getItem(k) || '';
          try {
            const parsed = JSON.parse(raw);
            const candidate = parsed && (parsed.managementKey || parsed.secretKey || parsed.state && parsed.state.managementKey);
            if (typeof candidate === 'string' && candidate.trim()) return candidate.trim();
          } catch (_) {}
        }
      }
    } catch (_) {}
    return '';
  }

  function esc(s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
  }

  async function fetchQuotas(force) {
    const mode = modeEl.value;
    const tok = tokenEl.value.trim();
    if (!tok) {
      statusEl.textContent = 'Enter a CPA Management Key or Read-Only Token to load quotas.';
      return;
    }
    const url = mode === 'management'
      ? '/v0/management/plugins/cpa-quota-hub/v1/quotas' + (force ? '?refresh=true' : '')
      : '/v0/resource/plugins/cpa-quota-hub/api/v1/quotas' + (force ? '?refresh=true' : '');
    statusEl.textContent = 'Loading...';
    try {
      const resp = await fetch(url, { headers: { 'Authorization': 'Bearer ' + tok, 'Accept': 'application/json' } });
      const data = await resp.json();
      if (!resp.ok) {
        statusEl.textContent = 'Error HTTP ' + resp.status + ': ' + (data.error && data.error.message ? data.error.message : JSON.stringify(data));
        cardsEl.innerHTML = '';
        return;
      }
      subtitleEl.textContent = (data.instance && (data.instance.label || data.instance.id) ? (data.instance.label || data.instance.id) + ' · ' : '')
        + 'Fetched ' + (data.fetched_at || '') + (data.cache && data.cache.hit ? ' (cached)' : ' (live)');
      const s = data.summary || {};
      statusEl.textContent = 'Accounts: ' + (s.total_accounts || 0) + ' total · ' + (s.available_accounts || 0) + ' available · ' + (s.exhausted_accounts || 0) + ' exhausted · ' + (s.error_accounts || 0) + ' error';
      renderAccounts(data.accounts || []);
    } catch (e) {
      statusEl.textContent = 'Request failed: ' + e.message;
    }
  }

  function renderAccounts(accounts) {
    if (!accounts.length) {
      cardsEl.innerHTML = '<div class="card">No active accounts found.</div>';
      return;
    }
    cardsEl.innerHTML = accounts.map(acc => {
      const wins = (acc.windows || []).map(w => {
        const rem = typeof w.remaining_percent === 'number' ? w.remaining_percent : null;
        const cls = rem === null ? '' : (rem <= 0 ? 'zero' : (rem < 20 ? 'low' : ''));
        const resetTxt = w.reset_at ? (' · resets ' + new Date(w.reset_at).toLocaleString()) : '';
        return '<div class="bar-row">'
          + '<div class="bar-meta"><span>' + esc(w.label || w.id) + '</span><span>' + (rem === null ? 'N/A' : rem.toFixed(1) + '% left') + '</span></div>'
          + '<div class="track"><div class="fill ' + cls + '" style="width:' + (rem === null ? 0 : Math.max(0, Math.min(100, rem))) + '%"></div></div>'
          + (resetTxt ? '<div class="meta">' + esc(resetTxt.slice(3)) + '</div>' : '')
          + '</div>';
      }).join('');
      const errHtml = acc.error ? '<div class="meta" style="color:var(--err);margin-top:8px;">' + esc(acc.error.code + ': ' + acc.error.message) + '</div>' : '';
      return '<div class="card">'
        + '<div class="title"><span>' + esc(acc.channel) + ' · ' + esc(acc.label) + '</span><span class="badge ' + esc(acc.status) + '">' + esc(acc.status) + '</span></div>'
        + '<div class="meta">' + esc([acc.plan, acc.tier, acc.source].filter(Boolean).join(' · ')) + '</div>'
        + (wins || '<div class="meta" style="margin-top:8px;">No quota windows reported.</div>')
        + errHtml
        + '</div>';
    }).join('');
  }

  document.getElementById('loadBtn').addEventListener('click', () => fetchQuotas(false));
  document.getElementById('refreshBtn').addEventListener('click', () => fetchQuotas(true));

  const autoKey = detectManagementKey();
  if (autoKey) {
    tokenEl.value = autoKey;
    fetchQuotas(false);
  }
})();
</script>
</body>
</html>`
}
