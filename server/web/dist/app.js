(() => {
  'use strict';

  const APOLLO_OFFSETS = [
    { name: 'HTTPS', network: 'tcp', delta: -5 },
    { name: 'HTTP', network: 'tcp', delta: 0 },
    { name: 'RTSP', network: 'tcp', delta: 21 },
    { name: 'Video', network: 'udp', delta: 9 },
    { name: 'Control', network: 'udp', delta: 10 },
    { name: 'Audio', network: 'udp', delta: 11 },
  ];
  const SLOT_STRIDE = 100;
  const MAX_RELAY_PORT = 65000;

  function computeRelayPorts(httpPort, slot) {
    const h = Number(httpPort);
    const s = Number(slot);
    if (!Number.isInteger(h) || h < 1029 || h > 65514) {
      return { error: 'Apollo HTTP 端口须在 1029–65514 之间', ports: [] };
    }
    if (!Number.isInteger(s) || s < 0 || s > Math.floor(MAX_RELAY_PORT / SLOT_STRIDE)) {
      return { error: '槽位编号无效', ports: [] };
    }
    const ports = [];
    for (const item of APOLLO_OFFSETS) {
      const hostPort = h + item.delta;
      const relayPort = hostPort + s * SLOT_STRIDE;
      if (hostPort === h + 1 || hostPort === 47990 || relayPort > MAX_RELAY_PORT || relayPort === 47990 || relayPort === h + 1) {
        return { error: '计算出的中转端口超出 65000 上限或落入 47990 管理口禁区', ports: [] };
      }
      ports.push({ name: item.name, network: item.network, hostPort, relayPort });
    }
    return { error: '', ports };
  }

  function detectSlotConflict(hostId, httpPort, slot, hosts, reserved) {
    const calc = computeRelayPorts(httpPort, slot);
    if (calc.error) return { error: calc.error, ports: [] };
    const usedSlots = new Map();
    const usedPorts = new Map();
    for (const h of hosts || []) {
      if (h.host_id === hostId || !h.wg_public_key) continue;
      usedSlots.set(h.port_slot, h.name || h.host_id);
      for (const p of h.ports || []) {
        usedPorts.set(p.relay_port, h.name || h.host_id);
      }
    }
    if (usedSlots.has(Number(slot))) {
      return { error: `Slot ${slot} 已被主机「${usedSlots.get(Number(slot))}」占用（可使用“互换槽位”）`, ports: calc.ports };
    }
    const reservedTCP = new Set((reserved && reserved.tcp) || []);
    const reservedUDP = new Set((reserved && reserved.udp) || []);
    for (const p of calc.ports) {
      if (usedPorts.has(p.relayPort)) {
        return { error: `端口 ${p.relayPort} 与主机「${usedPorts.get(p.relayPort)}」冲突`, ports: calc.ports };
      }
      if ((p.network === 'tcp' && reservedTCP.has(p.relayPort)) || (p.network === 'udp' && reservedUDP.has(p.relayPort))) {
        return { error: `端口 ${p.relayPort} (${p.network.toUpperCase()}) 属于系统保留端口`, ports: calc.ports };
      }
    }
    return { error: '', ports: calc.ports };
  }

  function formatBytes(bytes) {
    const n = Number(bytes || 0);
    if (!Number.isFinite(n) || n <= 0) return '0 B';
    const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
    let v = n;
    let idx = 0;
    while (v >= 1024 && idx < units.length - 1) {
      v /= 1024;
      idx++;
    }
    return `${v >= 100 || idx === 0 ? v.toFixed(0) : v.toFixed(1)} ${units[idx]}`;
  }

  function formatDuration(sec) {
    const s = Math.max(0, Math.floor(Number(sec || 0)));
    const d = Math.floor(s / 86400);
    const h = Math.floor((s % 86400) / 3600);
    const m = Math.floor((s % 3600) / 60);
    if (d > 0) return `${d} 天 ${h} 小时`;
    if (h > 0) return `${h} 小时 ${m} 分钟`;
    if (m > 0) return `${m} 分钟`;
    return `${s} 秒`;
  }

  function formatRouteLabel(route) {
    switch (route) {
      case 'direct': return '局域网直连';
      case 'p2p': return 'P2P 直连';
      case 'relay_ipv6': return 'IPv6 中转';
      case 'relay_ipv4': return 'IPv4 中转';
      default: return route || '未知';
    }
  }

  function formatFirewallText(fw) {
    if (!fw) return '';
    const lines = [
      `TCP 放行端口: ${(fw.all_tcp || []).join(', ') || '无'}`,
      `UDP 放行端口: ${(fw.all_udp || []).join(', ') || '无'}`,
      `阻断管理端口（请勿放行）: ${(fw.blocked_ports || [47990]).join(', ')}`,
    ];
    return lines.join('\n');
  }

  function formatOpsStateLabel(state) {
    switch (state) {
      case 'pending': return { text: '等待执行', cls: 'warn' };
      case 'running': return { text: '执行中', cls: 'warn' };
      case 'succeeded': return { text: '成功', cls: 'ok' };
      case 'failed': return { text: '失败', cls: 'err' };
      default: return { text: '空闲', cls: '' };
    }
  }

  function adminDestination(cfg, currentOrigin) {
    try {
      const caddy = cfg.https_mode === 'caddy';
      let address = cfg.public_url;
      if (!address && caddy && cfg.domain) {
        const host = cfg.domain.replace(/^\[|\]$/g, '');
        address = 'https://' + (host.includes(':') ? '[' + host + ']' : host);
      }
      const dest = new URL(address);
      if (dest.protocol !== 'https:' || dest.username || dest.password) return '';
      if (caddy) dest.port = String(cfg.https_port || 443);
      return dest.origin === currentOrigin ? '' : dest.origin + '/admin/';
    } catch { return ''; }
  }

  function canStartUpgrade(available, target, current, noUpdate) {
    if (!available) return false;
    const tag = target.trim() || 'latest';
    if (tag === 'latest') return !noUpdate;
    const parts = /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.exec(tag);
    if (!parts || !current) return false;
    const base = current.split('-')[0].split('.').map(Number);
    for (let i = 0; i < 3; i++) {
      const n = Number(parts[i + 1]);
      if (n !== base[i]) return n > base[i];
    }
    return current.includes('-');
  }

  function chartOpacity(value) {
    return value == null ? '.2' : '1';
  }

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = {
      adminDestination, canStartUpgrade, chartOpacity,
      computeRelayPorts,
      detectSlotConflict,
      formatBytes,
      formatDuration,
      formatRouteLabel,
      formatFirewallText,
      formatOpsStateLabel,
    };
    return;
  }

  // ---- Browser Application ----
  const $ = (id) => document.getElementById(id);
  const state = {
    overview: null, historyRequest: 0, epoch: 0,
    deployConfig: null,
    deployAvailable: false,
    opsPollTimer: null,
    reconnecting: false,
    confirmAction: null,
  };

  function showToast(msg, kind = 'ok') {
    const el = $('toast');
    el.textContent = msg;
    el.className = `toast ${kind}`;
    el.hidden = false;
    clearTimeout(el._timer);
    el._timer = setTimeout(() => { el.hidden = true; }, 3800);
  }

  function applyTheme(mode) {
    const root = document.documentElement;
    const resolved = mode === 'system'
      ? (window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light')
      : mode;
    root.dataset.theme = resolved;
  }

  function initTheme() {
    const saved = localStorage.getItem('audesk_admin_theme') || 'system';
    $('themeSelect').value = saved;
    applyTheme(saved);
    window.matchMedia('(prefers-color-scheme: dark)').addEventListener('change', () => {
      if (($('themeSelect').value || 'system') === 'system') applyTheme('system');
    });
    $('themeSelect').addEventListener('change', (e) => {
      localStorage.setItem('audesk_admin_theme', e.target.value);
      applyTheme(e.target.value);
    });
  }

  async function api(path, options = {}) {
    const opts = {
      method: options.method || 'GET',
      credentials: 'same-origin',
      headers: Object.assign({}, options.headers || {}),
    };
    if (opts.method !== 'GET' && opts.method !== 'HEAD') {
      opts.headers['X-Audesk-Admin'] = '1';
    }
    if (options.body !== undefined) {
      opts.headers['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(options.body);
    }
    const epoch = state.epoch;
    opts.signal = AbortSignal.timeout(path.startsWith('/upgrade/') ? 25000 : 12000);
    const resp = await fetch(`./api${path}`, opts);
    let data = null;
    try {
      data = await resp.json();
    } catch {
      data = null;
    }
    if (epoch !== state.epoch) throw new Error('登录会话已变更');
    if (resp.status === 401 && path !== '/login' && path !== '/session' && path !== '/password') {
      showLogin();
      throw new Error((data && data.error) || '登录已过期，请重新登录');
    }
    if (!resp.ok) {
      throw new Error((data && data.error) || `请求失败 (HTTP ${resp.status})`);
    }
    return data;
  }

  async function copyText(text, label) {
    if (!text) {
      showToast('没有可复制的内容', 'err');
      return;
    }
    try {
      await navigator.clipboard.writeText(text);
      showToast(`已复制${label}`);
    } catch {
      const ta = document.createElement('textarea');
      ta.value = text;
      document.body.appendChild(ta);
      ta.select();
      document.execCommand('copy');
      ta.remove();
      showToast(`已复制${label}`);
    }
  }

  function formatTime(unixSec) {
    if (!unixSec) return '从未';
    const d = new Date(unixSec * 1000);
    return d.toLocaleString('zh-CN', { hour12: false, timeZone: 'Asia/Shanghai' });
  }

  function openConfirm(title, body, onOk, danger = false) {
    $('confirmTitle').textContent = title;
    $('confirmBody').textContent = body;
    const okBtn = $('btnConfirmOk');
    okBtn.className = danger ? 'btn danger' : 'btn primary';
    state.confirmAction = onOk;
    $('confirmModal').showModal();
  }

  function showLogin(meta) {
    state.meta = meta || state.overview?.server || state.meta;
    meta = state.meta;
    $('loginMeta').textContent = '请登录管理面板';
    $('loginPassword').value = '';
    state.configEdited = state.noUpdate = false;
    state.epoch++;
    state.historyRequest++;
    state.overview = state.series = state.confirmAction = null;
    $('rotatedTokenValue').textContent = '';
    $('rotatedTokenBox').hidden = true;
    $('nextAdmin').hidden = true;
    $('nextAdmin').removeAttribute('href');
    $('passwordForm').reset();
    for (const dialog of document.querySelectorAll('dialog[open]')) dialog.close();
    stopOpsPolling();
    $('appShell').hidden = true;
    $('loginView').hidden = false;
    $('loginError').hidden = true;
    if (meta) {
      $('loginMeta').textContent = `AuDesk Server v${meta.version} (${(meta.revision || '').slice(0, 8)})`;
      $('loginInitialHint').hidden = !meta.initial_password_file;
    }
    $('loginPassword').focus();
  }

  function showApp() {
    $('loginView').hidden = true;
    $('appShell').hidden = false;
    activateTabFromHash();
  }

  function activateTabFromHash() {
    const valid = ['overview', 'hosts', 'history', 'config', 'upgrade'];
    const target = valid.includes(location.hash.slice(1)) ? location.hash.slice(1) : 'overview';
    if (state.overview && target === 'hosts') renderHosts(state.overview);
    if (state.overview && target === 'config' && !state.configEdited) renderRuntimeConfig(state.overview);
    if (state.overview && target === 'history') {
      syncHistoryHosts(state.overview);
      updateHistory();
    }
    if (state.overview && target === 'upgrade') { updateMaintenance(); checkServices(); }
    for (const id of valid) {
      $(id).hidden = id !== target;
    }
    for (const link of document.querySelectorAll('#navMenu a')) {
      const active = link.getAttribute('href') === `#${target}`;
      if (active) link.setAttribute('aria-current', 'page');
      else link.removeAttribute('aria-current');
    }
  }

  function syncHistoryHosts(data) {
    const select = $('historyHost');
    const old = select.value;
    select.replaceChildren(new Option('全部主机', ''));
    for (const h of data.hosts || []) select.add(new Option(h.name, h.host_id));
    select.value = old;
    if (select.selectedIndex < 0) select.selectedIndex = 0;
  }

  async function loadOverview() {
    const data = await api('/overview');
    state.overview = data;
    renderOverview(data);
    syncHistoryHosts(data);
    if (!$('overview').hidden) updateLive();
    if (!$('history').hidden) updateHistory();
    if (!$('upgrade').hidden) { updateMaintenance(); checkServices(); }
    renderHosts(data);
    if (!state.configEdited) renderRuntimeConfig(data);
    syncUpgradeButton();
    renderOpsStatus(data.ops);
    if (data.ops && (data.ops.state === 'pending' || data.ops.state === 'running')) {
      startOpsPolling();
    }
  }

  async function loadDeployConfig() {
    const res = await api('/deploy-config');
    state.deployAvailable = Boolean(res.available);
    state.deployConfig = res.config || {};
    renderDeployConfig(res);
  }

  function renderOverview(data) {
    const srv = data.server;
    const hosts = data.hosts || [];
    const wgOnline = hosts.filter((h) => h.wg_connected).length;
    const activeStreams = hosts.reduce((acc, h) => acc + (h.active_streams || 0), 0);

    $('railVersion').textContent = `v${srv.version}`;
    $('initialPwBanner').hidden = !srv.initial_password_file;
    $('ovHeadline').textContent = srv.wg_stats_available ? `在线 ${wgOnline} / ${hosts.length} 台主机` : 'WireGuard 状态未知';
    $('ovSubline').textContent = `最近 15 秒上报的活跃串流 ${activeStreams} 路`;
    $('ovVersion').textContent = 'v' + srv.version + (srv.revision ? ' (' + srv.revision.slice(0, 8) + ')' : '');
    $('ovUptime').textContent = formatDuration(srv.uptime_sec);
    $('ovWG').textContent = `${srv.wg_interface} · UDP ${srv.wg_port}`;
    $('ovP2P').textContent = srv.p2p_enabled ? '已启用' : '已关闭';
    $('ovEnroll').textContent = srv.allow_enroll ? '允许注册' : '已暂停注册';
    $('ovPublicURL').textContent = srv.public_url || '未设置';
    $('ovRelayV4').textContent = srv.relay_ipv4 || '未启用';
    $('ovRelayV6').textContent = srv.relay_ipv6 || '未启用';
    $('ovWGSubnet').textContent = `${srv.wg_subnet}（网关 ${srv.wg_server_ip}）`;

    $('upCurrentVersion').textContent = `v${srv.version}`;
    $('upCurrentRev').textContent = (srv.revision || '').slice(0, 12);

    const wrap = $('ovHostSummary');
    wrap.replaceChildren();
    if (hosts.length === 0) {
      const empty = document.createElement('div');
      empty.className = 'empty-state';
      empty.textContent = '暂无已注册主机。在 Windows AuDesk 控制中心填入控制面地址和注册令牌即可接入。';
      wrap.appendChild(empty);
      return;
    }

    for (const h of hosts) {
      const row = document.createElement('div');
      row.className = 'summary-row';

      const col1 = document.createElement('div');
      const title = document.createElement('strong');
      title.textContent = h.name;
      const sub = document.createElement('small');
      sub.textContent = `Slot ${h.port_slot} (+${h.relay_port_offset}) · ${h.wg_ip || '无 WG'}`;
      col1.append(title, sub);

      const col2 = document.createElement('div');
      const wgPill = document.createElement('span');
      wgPill.className = `pill ${h.wg_connected ? 'ok' : ''}`;
      wgPill.textContent = !state.overview.server.wg_stats_available ? 'WG 未知' : h.wg_connected ? 'WG 已握手' : 'WG 未握手';
      col2.appendChild(wgPill);

      const col3 = document.createElement('div');
      const traffic = document.createElement('strong');
      traffic.textContent = !srv.wg_stats_available ? '—' : `↓ ${formatBytes(h.wg_rx_bytes)} / ↑ ${formatBytes(h.wg_tx_bytes)}`;
      const hs = document.createElement('small');
      hs.textContent = !srv.wg_stats_available ? '未取得统计' : h.wg_latest_handshake ? `握手：${formatTime(h.wg_latest_handshake)}` : '尚未握手';
      col3.append(traffic, hs);

      const col4 = document.createElement('div');
      const activeClients = (h.clients || []).filter((c) => c.stream);
      if (activeClients.length > 0) {
        for (const client of activeClients) {
          const s = client.stream;
          const stPill = document.createElement('span');
          stPill.className = 'pill ok';
          const extra = [];
          if (s.control_rtt_ms != null) extra.push(`${s.control_rtt_ms}ms`);
          if (s.frame_loss_bp != null) extra.push(`丢帧 ${(s.frame_loss_bp / 100).toFixed(1)}%`);
          stPill.textContent = `${client.device_name || '设备'} · ${formatRouteLabel(s.route)}${extra.length ? ' · ' + extra.join(' / ') : ''}`;
          col4.appendChild(stPill);
        }
      } else {
        const idle = document.createElement('small');
        idle.textContent = `无近期上报 · ${(h.clients || []).length} 台授权设备`;
        col4.appendChild(idle);
      }

      const col5 = document.createElement('div');
      const link = document.createElement('a');
      link.className = 'btn sm';
      link.href = '#hosts';
      link.textContent = '端口';
      col5.appendChild(link);

      row.append(col1, col2, col3, col4, col5);
      wrap.appendChild(row);
    }
  }

  function renderHosts(data) {
    const hosts = data.hosts || [];
    const wgHosts = hosts.filter((h) => h.wg_public_key);
    $('btnOpenSwap').disabled = wgHosts.length < 2;

    const list = $('hostsList');
    list.replaceChildren();
    if (hosts.length === 0) {
      const empty = document.createElement('div');
      empty.className = 'empty-state';
      empty.textContent = '暂无已注册主机。';
      list.appendChild(empty);
    } else {
      for (const h of hosts) {
        list.appendChild(buildHostCard(h));
      }
    }

    const fw = data.firewall || {};
    const controlTCP = [fw.https_tcp].concat(fw.acme_tcp ? [fw.acme_tcp] : []).filter(Boolean);
    $('fwControlTCP').textContent = controlTCP.join(', ') || '--';
    $('fwWGUDP').textContent = fw.wg_udp ? String(fw.wg_udp) : '--';
    $('fwRelayTCP').textContent = (fw.relay_tcp || []).join(', ') || '无';
    $('fwRelayUDP').textContent = (fw.relay_udp || []).join(', ') || '无';
    $('fwBlocked').textContent = (fw.blocked_ports || [47990]).join(', ');
  }

  function buildHostCard(h) {
    const card = document.createElement('article');
    card.className = 'host-card';

    const top = document.createElement('div');
    top.className = 'host-top';

    const left = document.createElement('div');
    const titleRow = document.createElement('div');
    titleRow.className = 'host-title';
    const nameEl = document.createElement('h3');
    nameEl.textContent = h.name;
    const slotPill = document.createElement('span');
    slotPill.className = 'pill';
    slotPill.textContent = `Slot ${h.port_slot} (+${h.relay_port_offset})`;
    const wgPill = document.createElement('span');
    wgPill.className = `pill ${h.wg_connected ? 'ok' : ''}`;
    wgPill.textContent = !state.overview.server.wg_stats_available ? 'WG 未知' : h.wg_connected ? 'WG 已握手' : 'WG 未握手';
    titleRow.append(nameEl, slotPill, wgPill);
    if (h.p2p_ready) {
      const p2pPill = document.createElement('span');
      p2pPill.className = 'pill ok';
      p2pPill.textContent = 'P2P 就绪';
      titleRow.appendChild(p2pPill);
    }
    if (h.active_streams > 0) {
      const stPill = document.createElement('span');
      stPill.className = 'pill warn';
      stPill.textContent = `串流中 (${h.active_streams})`;
      titleRow.appendChild(stPill);
    }

    const meta = document.createElement('div');
    meta.className = 'host-meta';
    meta.innerHTML = '';
    const metaItems = [
      `ID: ${h.host_id}`,
      `WG IP: ${h.wg_ip || '--'}`,
      `Apollo HTTP: ${h.apollo_http_port}`,
      !state.overview.server.wg_stats_available ? '流量未知' : `流量: ↓ ${formatBytes(h.wg_rx_bytes)} / ↑ ${formatBytes(h.wg_tx_bytes)}`,
      `LAN: ${h.lan_available ? h.lan_ipv4 : '未上报'}`,
    ];
    for (const text of metaItems) {
      const sp = document.createElement('span');
      sp.textContent = text;
      meta.appendChild(sp);
    }
    left.append(titleRow, meta);

    const btns = document.createElement('div');
    btns.className = 'actions';
    const btnEdit = document.createElement('button');
    btnEdit.type = 'button';
    btnEdit.className = 'btn sm';
    btnEdit.textContent = '编辑端口 / 名称';
    btnEdit.addEventListener('click', () => openEditHostModal(h));

    const btnDel = document.createElement('button');
    btnDel.type = 'button';
    btnDel.className = 'btn sm danger';
    btnDel.textContent = '注销主机';
    btnDel.addEventListener('click', () => {
      openConfirm(
        `注销主机「${h.name}」`,
        `将移除该主机的 WireGuard 对等端、GOST 端口转发（Slot ${h.port_slot}）及全部客户端控制面授权，操作不可撤销。`,
        async () => {
          await api(`/hosts/${encodeURIComponent(h.host_id)}`, { method: 'DELETE' });
          showToast(`已注销主机 ${h.name}`);
          await loadOverview();
        },
        true,
      );
    });
    btns.append(btnEdit, btnDel);
    top.append(left, btns);

    // 6-port mapping chips
    const portsWrap = document.createElement('div');
    portsWrap.className = 'port-chips';
    for (const p of h.ports || []) {
      const chip = document.createElement('span');
      chip.className = 'port-chip';
      const proto = document.createElement('span');
      proto.className = 'proto';
      proto.textContent = p.network;
      const val = document.createElement('span');
      val.textContent = `${p.name.toUpperCase()} ${p.relay_port}${p.relay_port !== p.host_port ? '→' + p.host_port : ''}`;
      chip.append(proto, val);
      portsWrap.appendChild(chip);
    }
    const blockChip = document.createElement('span');
    blockChip.className = 'port-chip blocked';
    blockChip.textContent = `管理口 ${h.apollo_http_port + 1} 已阻断`;
    portsWrap.appendChild(blockChip);

    // Authorized clients collapsible
    const details = document.createElement('details');
    details.className = 'clients-box';
    const clients = h.clients || [];
    const summary = document.createElement('summary');
    summary.textContent = `已授权控制端设备（${clients.length}）`;
    details.appendChild(summary);

    const clist = document.createElement('div');
    clist.className = 'client-list';
    if (clients.length === 0) {
      const note = document.createElement('p');
      note.className = 'note';
      note.textContent = '尚无已授权 Android 控制端。';
      clist.appendChild(note);
    } else {
      for (const c of clients) {
        const item = document.createElement('div');
        item.className = 'client-item';
        const info = document.createElement('div');
        info.className = 'client-info';
        const dn = document.createElement('strong');
        dn.textContent = c.device_name || '未命名设备';
        const fp = document.createElement('code');
        fp.textContent = (c.client_cert_sha256 || '').slice(0, 12);
        const ts = document.createElement('small');
        ts.textContent = ` · 最近活跃：${formatTime(c.last_seen_at || c.paired_at)}`;
        info.append(dn, fp, ts);
        if (c.stream) {
          const sp = document.createElement('span');
          sp.className = 'pill ok';
          sp.style.marginLeft = '8px';
          sp.textContent = formatRouteLabel(c.stream.route);
          info.appendChild(sp);
        }
        const revokeBtn = document.createElement('button');
        revokeBtn.type = 'button';
        revokeBtn.className = 'btn sm danger';
        revokeBtn.textContent = '吊销';
        revokeBtn.addEventListener('click', () => {
          openConfirm(
            '吊销客户端授权',
            `确定要吊销设备「${c.device_name || c.client_cert_sha256.slice(0, 12)}」对主机「${h.name}」的 AuDesk 控制面授权吗？`,
            async () => {
              await api(`/hosts/${encodeURIComponent(h.host_id)}/clients/${encodeURIComponent(c.client_cert_sha256)}`, { method: 'DELETE' });
              showToast('已吊销客户端授权');
              await loadOverview();
            },
            true,
          );
        });
        item.append(info, revokeBtn);
        clist.appendChild(item);
      }
    }
    details.appendChild(clist);

    card.append(top, portsWrap, details);
    return card;
  }

  function openEditHostModal(h) {
    $('editHostId').value = h.host_id;
    $('editHostName').value = h.name;
    $('editHostSlot').value = String(h.port_slot);
    $('editHostApolloPort').value = String(h.apollo_http_port);
    $('editHostStreamWarn').hidden = !(h.active_streams > 0);
    updateEditPortPreview();
    $('editHostModal').showModal();
  }

  function updateEditPortPreview() {
    const hostId = $('editHostId').value;
    const slot = Number($('editHostSlot').value);
    const httpPort = Number($('editHostApolloPort').value);
    const hosts = (state.overview && state.overview.hosts) || [];
    const reserved = (state.overview && state.overview.reserved_ports) || {};
    const res = detectSlotConflict(hostId, httpPort, slot, hosts, reserved);
    const host = hosts.find(h => h.host_id === hostId);
    if (host?.active_streams > 0 && slot !== host.port_slot) res.error = '串流期间不能更改槽位，可单独修改主机名。';

    const wrap = $('editHostPortPreview');
    wrap.replaceChildren();
    for (const p of res.ports) {
      const chip = document.createElement('span');
      chip.className = 'port-chip';
      chip.textContent = `${p.network.toUpperCase()} ${p.name} ${p.relayPort}`;
      wrap.appendChild(chip);
    }
    const errEl = $('editHostConflict');
    errEl.textContent = res.error;
    errEl.hidden = !res.error;
    $('btnSubmitEditHost').disabled = Boolean(res.error);
    return !res.error;
  }

  function openSwapModal() {
    const hosts = ((state.overview && state.overview.hosts) || []).filter((h) => h.wg_public_key);
    const selA = $('swapHostA');
    const selB = $('swapHostB');
    selA.replaceChildren();
    selB.replaceChildren();
    for (const h of hosts) {
      const label = `${h.name} (Slot ${h.port_slot})`;
      selA.add(new Option(label, h.host_id));
      selB.add(new Option(label, h.host_id));
    }
    if (hosts.length >= 2) selB.selectedIndex = 1;
    $('swapError').hidden = true;
    $('swapModal').showModal();
  }

  function renderRuntimeConfig(data) {
    const srv = data.server;
    $('cfgAllowEnroll').checked = Boolean(srv.allow_enroll);
    $('cfgP2PEnabled').checked = Boolean(srv.p2p_enabled);
    const stuns = srv.p2p_stun || [];
    $('cfgSTUN1').value = stuns[0] || '';
    $('cfgSTUN2').value = stuns[1] || '';
    $('cfgDays').value = srv.history_days || 30;
    $('cfgPairTTL').value = String(srv.default_pair_ttl || 300);

    $('btnRotateEnroll').disabled = Boolean(srv.enroll_token_env_override);
    $('enrollTokenNote').textContent = srv.enroll_token_env_override
      ? '当前已通过环境变量 AUDESK_ENROLL_TOKEN 覆盖，无法在网页轮换。'
      : '当前由 /var/lib/audesk/enroll-token.txt 管理，轮换后旧令牌立即失效。';

    $('passwordEnvNote').hidden = !srv.password_env_override;
    $('passwordForm').hidden = Boolean(srv.password_env_override);
  }

  function renderDeployConfig(res) {
    const cfg = res.config || {};
    const avail = Boolean(res.available);
    $('deployOpsMissing').hidden = avail;
    $('upgradeOpsMissing').hidden = avail;
    $('btnApplyDeployConfig').disabled = !avail;
    syncUpgradeButton();

    $('depHTTPSMode').value = cfg.https_mode || 'caddy';
    $('depMirror').value = cfg.mirror || 'auto';
    $('upMirror').value = cfg.mirror || 'auto';
    $('depPublicURL').value = cfg.public_url || '';
    $('depHTTPPort').value = String(cfg.http_port || 8080);
    $('depDomain').value = cfg.domain || '';
    $('depHTTPSPort').value = cfg.https_port ? String(cfg.https_port) : '';
    if (!cfg.https_port && cfg.https_mode === 'caddy' && cfg.public_url) {
      try { $('depHTTPSPort').value = new URL(cfg.public_url).port || '443'; }
      catch { /* Keep the raw address editable. */ }
    }
    $('depIPHTTPS').checked = Boolean(cfg.ip_https);
    $('depIPv4').value = cfg.ipv4 || 'none';
    $('depIPv6').value = cfg.ipv6 || 'none';
    $('depBindIPv6').value = cfg.bind_ipv6 || '';
    $('depWGCIDR').value = cfg.wg_cidr || '--';
    $('depWGPort').value = cfg.wg_port ? String(cfg.wg_port) : '--';
    syncDeployModeFields();
    if (res.ops) renderOpsStatus(res.ops);
  }

  function syncDeployModeFields() {
    const isCaddy = $('depHTTPSMode').value === 'caddy';
    $('depCaddyFields').hidden = !isCaddy;
    $('depIPHTTPSRow').hidden = !isCaddy;
    $('depHTTPPort').readOnly = !isCaddy;
    $('depHTTPPortHint').textContent = isCaddy
      ? '监听于 127.0.0.1，Caddy 反代上游端口将自动同步更新。'
      : 'proxy 模式下修改内部端口需同步更新外部反代，请在 VPS 终端使用 deploy-vps.sh 修改。';
  }

  function syncUpgradeButton() {
    $('btnStartUpgrade').disabled = !canStartUpgrade(state.deployAvailable, $('upTargetTag').value,
      state.overview?.server.version, state.noUpdate) || $('btnCheckUpdate').disabled;
  }

  function setNextAdmin(url) {
    $('nextAdmin').hidden = !url;
    if (url) $('nextAdmin').href = url;
    else $('nextAdmin').removeAttribute('href');
  }

  function renderOpsStatus(st) {
    if (!st) return;
    if (st.state === 'failed' || st.action === 'upgrade' || st.state === 'idle') setNextAdmin('');
    const badge = formatOpsStateLabel(st.state);
    const pill = $('opsStatePill');
    pill.textContent = badge.text;
    pill.className = `pill ${badge.cls}`;

    const parts = [];
    if (st.message) parts.push(st.message);
    if (st.started_at) parts.push(`开始于 ${formatTime(st.started_at)}`);
    if (st.finished_at) parts.push(`结束于 ${formatTime(st.finished_at)}`);
    $('opsStatusLine').textContent = parts.join(' · ') || '当前空闲';

    const errEl = $('opsErrorLine');
    if (st.error) {
      errEl.textContent = st.error;
      errEl.hidden = false;
    } else {
      errEl.hidden = true;
    }
    const logBox = $('opsLogBox');
    logBox.textContent = st.log_tail || '暂无任务日志。';
    logBox.scrollTop = logBox.scrollHeight;
  }

  function startOpsPolling() {
    if (state.opsPollTimer) return;
    let offlineAt = 0;
    let fetching = false;
    state.opsPollTimer = setInterval(async () => {
      if (fetching) return;
      fetching = true;
      try {
        const st = await api('/ops/status');
        state.reconnecting = false;
        offlineAt = 0;
        renderOpsStatus(st);
        if (st.state === 'succeeded' || st.state === 'failed' || st.state === 'idle') {
          stopOpsPolling();
          if (st.state === 'succeeded') showToast(st.message || 'VPS 任务已完成');
          if (st.state === 'failed') showToast(st.error || 'VPS 任务失败', 'err');
          await Promise.all([loadOverview(), loadDeployConfig()]);
        }
      } catch {
        // Expected briefly while audesk-server restarts during deploy-vps.sh.
        offlineAt ||= Date.now();
        if (Date.now() - offlineAt > 90000) {
          stopOpsPolling();
          $('opsStatusLine').textContent = '自动重连已超时。请核对控制面入口，在新地址重新登录或稍后刷新。';
          return;
        }
        if (!state.reconnecting) {
          state.reconnecting = true;
          $('opsStatusLine').textContent = '服务端正在重启以应用变更，正在自动重连…';
        }
      } finally { fetching = false; }
    }, 1500);
  }

  function stopOpsPolling() {
    if (state.opsPollTimer) {
      clearInterval(state.opsPollTimer);
      state.opsPollTimer = null;
    }
    state.reconnecting = false;
  }

  function element(tag, text, className) {
    const el = document.createElement(tag);
    el.textContent = text;
    if (className) el.className = className;
    return el;
  }

  function meter(label, value, description) {
    const row = element('div', '');
    const bar = document.createElement('progress');
    bar.max = 100;
    bar.value = value ?? 0;
    bar.setAttribute('aria-label', label);
    row.append(element('span', label), bar, element('strong', description));
    return row;
  }

  async function updateLive() {
    const ids = ['todayBytes', 'monthBytes', 'rxRate', 'txRate'];
    try {
      const { Live: live, Fresh: fresh, Today, Month, Since, Days } = await api('/history');
      const stamp = new Date((live.At + 28800) * 1000);
      const partial = Since && (Days < stamp.getUTCDate() || Since > Date.UTC(stamp.getUTCFullYear(), stamp.getUTCMonth(), 1) / 1000 - 28800);
      const rates = fresh && live.WG && live.RatesKnown;
      $('todayBytes').textContent = Since ? formatBytes(Today) : '—';
      $('monthBytes').textContent = Since ? formatBytes(Month) : '—';
      $('rxRate').textContent = rates ? formatBytes(live.RxRate) + '/s' : '—';
      $('txRate').textContent = rates ? formatBytes(live.TxRate) + '/s' : '—';
      $('resources').replaceChildren();
      for (const [key, label] of [['CPU', 'CPU'], ['Memory', '内存'], ['Disk', '磁盘']]) {
        const value = fresh ? live.Resources[key] : null;
        $('resources').append(meter(label, value, value == null ? '—' : Math.round(value) + '%'));
      }
      $('sampleNote').textContent = !fresh ? '采样暂停或数据过期' :
        !live.WG ? '无法读取 WireGuard 计数，流量统计可能不完整' :
          'WireGuard 双向累计 · 北京时间 · 每 5 秒采样 · ' + formatTime(live.At) + ' 更新' + (partial ? ' · 本月仅含已有记录' : '');
    } catch {
      ids.forEach(id => { $(id).textContent = '—'; });
      $('resources').replaceChildren();
      $('sampleNote').textContent = '统计暂不可用，请检查服务端数据目录';
    }
  }

  function renderChart() {
    const series = state.series;
    if (!series) return;
    const key = $('metric').value;
    const fmt = v => v == null ? '暂无样本' : key === 'RTT' ? v.toFixed(1) + ' ms'
      : key === 'Loss' ? v.toFixed(2) + '%' : ['duration', 'Online'].includes(key)
        ? formatDuration(v) : formatBytes(v);
    const labels = series.map(p => {
      const iso = new Date((p.At + 28800) * 1000).toISOString();
      return series.length === 24 ? iso.slice(11, 13) + ':00' : iso.slice(5, 10);
    });
    const peak = Math.max(0, ...series.map(p => p[key] ?? 0));
    $('chart').replaceChildren();
    $('axis').replaceChildren();
    series.forEach((p, i) => {
      const value = p[key];
      const title = labels[i] + '  ·  ' + fmt(value);
      const btn = element('button', '');
      btn.title = title;
      btn.setAttribute('aria-label', title);
      const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
      svg.setAttribute('viewBox', '0 0 20 100');
      svg.setAttribute('preserveAspectRatio', 'none');
      const rect = document.createElementNS(svg.namespaceURI, 'rect');
      const height = value > 0 ? Math.max(2, value / peak * 96) : 1;
      rect.setAttribute('y', 100 - height);
      rect.setAttribute('width', 20);
      rect.setAttribute('height', height);
      rect.setAttribute('rx', 1);
      rect.setAttribute('opacity', chartOpacity(value));
      svg.append(rect);
      btn.append(svg);
      const show = () => {
        $('chartValue').textContent = title;
        $('chart').querySelector('.selected')?.classList.remove('selected');
        btn.classList.add('selected');
      };
      for (const ev of ['focus', 'pointerenter', 'click']) btn.addEventListener(ev, show);
      $('chart').append(btn);
      if (i === series.length - 1) show();
      if ([0, 1, 2, 3, 4].some(x => i === Math.round((series.length - 1) * x / 4))) {
        $('axis').append(element('span', labels[i]));
      }
    });
  }

  async function updateHistory() {
    const request = ++state.historyRequest;
    const query = new URLSearchParams({ host: $('historyHost').value, span: $('historySpan').value });
    $('historyNote').textContent = '正在读取统计…';
    try {
      const data = await api('/history?' + query);
      if (request !== state.historyRequest) return;
      $('trendCard').hidden = $('routeCard').hidden = false;
      $('historyNote').textContent = data.Since ? '最早记录所在时段 ' + formatTime(data.Since) + ' · 保留 ' + data.Days + ' 天' : '暂无历史样本，首次采到有效数据后开始统计。';
      const series = state.series = data.Series;
      for (const p of series) {
        p.traffic = p.Rx + p.Tx;
        p.duration = p.Direct + p.P2P + p.V4 + p.V6;
      }
      const sum = key => series.reduce((n, p) => n + p[key], 0);
      const duration = sum('duration');
      const attempts = sum('Attempts');
      const success = sum('Success');
      const percent = (a, b) => b ? (a * 100 / b).toFixed(1) + '%' : '—';
      $('totals').replaceChildren();
      for (const [label, value] of [
        ['双向流量', formatBytes(sum('traffic'))], ['串流时长', formatDuration(duration)],
        ['在线时长', formatDuration(sum('Online'))],
        ['P2P 信令 · ' + success + '/' + attempts, percent(success, attempts)],
      ]) {
        const tile = element('div', label);
        tile.append(element('strong', value));
        $('totals').append(tile);
      }
      $('routes').replaceChildren();
      for (const [key, label] of [['Direct', '局域网'], ['P2P', 'P2P'], ['V4', 'IPv4 中转'], ['V6', 'IPv6 中转']]) {
        const d = sum(key);
        $('routes').append(meter(label, duration ? 100 * d / duration : 0, formatDuration(d) + ' · ' + percent(d, duration)));
      }
      renderChart();
    } catch (err) {
      if (request !== state.historyRequest) return;
      $('trendCard').hidden = $('routeCard').hidden = true;
      $('historyNote').textContent = err.message;
    }
  }

  async function checkServices() {
    $('refreshChecks').disabled = true;
    try {
      const [overview, history] = await Promise.allSettled([api('/overview'), api('/history')]);
      if ($('appShell').hidden) return;
      const srv = overview.value?.server;
      const active = (overview.value?.hosts || []).reduce((n, h) => n + h.active_streams, 0);
      const sampled = history.value?.Fresh;
      const items = [
        ['控制面', srv, '可访问', '请求失败'],
        ['WireGuard', srv?.wg_stats_available, '统计可读', '统计未知'],
        ['历史采样', sampled, '运行中', '未取得新样本'],
        ['运维助手', srv?.ops_available, '已就绪', '不可用'],
      ];
      $('checks').replaceChildren(...items.map(([name, ok, yes, no]) =>
        element('span', name + ' · ' + (ok ? yes : no), ok ? 'pill ok' : 'pill warn')));
      $('checksTime').textContent = '检查于 ' + formatTime(Date.now() / 1000);
      $('streamWarning').textContent = (active ? '有 ' + active + ' 路活跃串流上报。' : '') +
        '重启或更改端口前，请在宿主机确认 Apollo 空闲且串流 UDP 端口未占用。';
    } finally {
      $('refreshChecks').disabled = false;
    }
  }

  async function updateMaintenance() {
    const names = {
      'password': '修改密码', 'sync': '网络对账', 'runtime-config': '保存运行配置',
      'enroll-token/rotate': '轮换注册令牌', 'upgrade/start': '提交升级', 'deploy-config/apply': '应用部署配置',
      'hosts/swap-slots': '交换槽位', 'backups': '备份运行配置', 'backups/{id}/restore': '恢复运行配置',
      'hosts/{hostId}/clients/{clientId}': '撤销设备授权',
    };
    try {
      const { backups, actions } = await api('/maintenance');
      $('snapshots').textContent = backups.length ? '' : '尚未创建快照';
      $('actionList').textContent = actions.length ? '' : '暂无操作记录';
      for (const item of backups) {
        const row = element('div', '#' + item.ID + ' · ' + formatTime(item.At), 'audit-row');
        const btn = element('button', '恢复', 'btn sm');
        btn.addEventListener('click', () => openConfirm('恢复运行配置 #' + item.ID,
          '将自动保存当前配置并立即应用所选快照。关闭 P2P 可能中断当前连接。请先确认宿主机空闲。', async () => {
            await api('/backups/' + item.ID + '/restore', {method:'POST'});
            await loadOverview();
            state.configEdited = false;
            renderRuntimeConfig(state.overview);
            showToast('已恢复运行配置');
          }, true));
        row.append(btn);
        $('snapshots').append(row);
      }
      for (const a of actions) {
        const route = a.Operation.split('/admin/api/')[1];
        const label = names[route] || (route === 'hosts/{hostId}' ? (a.Operation.startsWith('DELETE') ? '删除主机' : '编辑主机') : '管理操作');
        const row = element('div', formatTime(a.At) + ' · ' + label, 'audit-row');
        row.append(element('span', a.Status === 202 ? '已受理' : a.Status < 300 ? '完成' : '失败 ' + a.Status, 'pill' + (a.Status < 300 ? ' ok' : '')));
        $('actionList').append(row);
      }
    } catch (err) {
      $('snapshots').textContent = $('actionList').textContent = err.message;
    }
  }

  function bindStats() {
    $('historyHost').onchange = $('historySpan').onchange = $('historyRefresh').onclick = updateHistory;
    $('metric').onchange = renderChart;
    $('refreshActions').onclick = updateMaintenance;
    $('refreshChecks').onclick = checkServices;
    $('saveSnapshot').onclick = async () => {
      $('saveSnapshot').disabled = true;
      try {
        await api('/backups', {method:'POST'});
        await updateMaintenance();
        showToast('运行配置已备份');
      } catch (err) { showToast(err.message, 'err'); }
      finally { $('saveSnapshot').disabled = false; }
    };
    let pending = false;
    setInterval(async () => {
      if (pending || document.hidden || $('appShell').hidden || $('overview').hidden || !state.overview) return;
      pending = true;
      try {
        const data = await api('/overview');
        if ($('appShell').hidden) return;
        state.overview = data;
        renderOverview(data);
        if (!$('hosts').hidden) renderHosts(data);
        if (!$('history').hidden) syncHistoryHosts(data);
        await updateLive();
      } catch {
        $('ovHeadline').textContent = '暂时无法刷新，当前为上次数据';
      } finally { pending = false; }
    }, 5000);
  }

  function bindEvents() {
    bindStats();
    window.addEventListener('hashchange', activateTabFromHash);

    for (const btn of document.querySelectorAll('[data-close-modal]')) {
      btn.addEventListener('click', () => {
        const dlg = btn.closest('dialog');
        if (dlg) dlg.close();
      });
    }

    $('btnConfirmOk').addEventListener('click', async () => {
      const fn = state.confirmAction;
      $('confirmModal').close();
      if (!fn) return;
      try {
        await fn();
      } catch (err) {
        showToast(err.message, 'err');
      }
    });

    $('loginForm').addEventListener('submit', async (e) => {
      e.preventDefault();
      if ($('btnLogin').disabled) return;
      $('loginError').hidden = true;
      $('retryLogout').hidden = true;
      $('btnLogin').disabled = true;
      try {
        await api('/login', { method: 'POST', body: { password: $('loginPassword').value } });
        $('loginPassword').value = '';
        showApp();
        await Promise.all([loadOverview(), loadDeployConfig()]);
      } catch (err) {
        $('loginError').textContent = err.message;
        $('loginError').hidden = false;
      } finally {
        $('btnLogin').disabled = false;
      }
    });

    async function logout() {
      showLogin();
      $('btnLogin').disabled = true;
      $('retryLogout').hidden = true;
      try {
        await api('/logout', { method: 'POST' });
      } catch {
        $('loginError').textContent = '未确认服务端会话已注销，请重试。';
        $('loginError').hidden = false;
        $('retryLogout').hidden = false;
      } finally { $('btnLogin').disabled = false; }
    }
    $('btnLogout').addEventListener('click', logout);
    $('retryLogout').addEventListener('click', logout);

    $('btnRefreshOverview').addEventListener('click', () => loadOverview().then(() => showToast('状态已刷新')).catch((e) => showToast(e.message, 'err')));
    $('btnRefreshHosts').addEventListener('click', () => loadOverview().then(() => showToast('主机列表已刷新')).catch((e) => showToast(e.message, 'err')));

    $('btnSyncNetwork').addEventListener('click', async () => {
      $('btnSyncNetwork').disabled = true;
      try {
        await api('/sync', { method: 'POST' });
        await loadOverview();
        showToast('已完成 WireGuard 与 GOST 全量对账');
      } catch (err) {
        showToast(err.message, 'err');
      } finally {
        $('btnSyncNetwork').disabled = false;
      }
    });

    $('editHostSlot').addEventListener('input', updateEditPortPreview);
    $('editHostForm').addEventListener('submit', async (e) => {
      e.preventDefault();
      if (!updateEditPortPreview()) return;
      const hostId = $('editHostId').value;
      const body = {
        name: $('editHostName').value.trim(),
        port_slot: Number($('editHostSlot').value),
      };
      if (state.overview.hosts.find(h => h.host_id === hostId)?.port_slot !== body.port_slot &&
          !confirm('请确认宿主机的 Apollo 为空闲且无串流 UDP 占用。继续修改端口槽位？')) return;
      $('btnSubmitEditHost').disabled = true;
      try {
        await api(`/hosts/${encodeURIComponent(hostId)}`, { method: 'PATCH', body });
        $('editHostModal').close();
        showToast('主机配置已热更新');
        await loadOverview();
      } catch (err) {
        $('editHostConflict').textContent = err.message;
        $('editHostConflict').hidden = false;
      } finally {
        $('btnSubmitEditHost').disabled = false;
      }
    });

    $('btnOpenSwap').addEventListener('click', openSwapModal);
    $('swapForm').addEventListener('submit', async (e) => {
      e.preventDefault();
      const a = $('swapHostA').value;
      const b = $('swapHostB').value;
      if (a === b) {
        $('swapError').textContent = '请选择两台不同的主机';
        $('swapError').hidden = false;
        return;
      }
      if (!confirm('请确认两台宿主机的 Apollo 均为空闲且无串流 UDP 占用。继续交换端口槽位？')) return;
      $('btnSubmitSwap').disabled = true;
      try {
        await api('/hosts/swap-slots', { method: 'POST', body: { host_id_a: a, host_id_b: b } });
        $('swapModal').close();
        showToast('已完成槽位互换并热更新 GOST');
        await loadOverview();
      } catch (err) {
        $('swapError').textContent = err.message;
        $('swapError').hidden = false;
      } finally {
        $('btnSubmitSwap').disabled = false;
      }
    });

    $('btnCopyTCP').addEventListener('click', () => copyText(((state.overview && state.overview.firewall && state.overview.firewall.all_tcp) || []).join(','), ' TCP 端口'));
    $('btnCopyUDP').addEventListener('click', () => copyText(((state.overview && state.overview.firewall && state.overview.firewall.all_udp) || []).join(','), ' UDP 端口'));
    $('btnCopyFirewall').addEventListener('click', () => copyText(formatFirewallText(state.overview && state.overview.firewall), '完整防火墙清单'));

    $('runtimeConfigForm').addEventListener('input', () => { state.configEdited = true; });
    $('runtimeConfigForm').addEventListener('submit', async (e) => {
      e.preventDefault();
      const stun1 = $('cfgSTUN1').value.trim();
      const stun2 = $('cfgSTUN2').value.trim();
      const p2pStun = (stun1 || stun2) ? [stun1, stun2].filter(Boolean) : [];
      $('btnSaveRuntime').disabled = true;
      try {
        await api('/runtime-config', {
          method: 'PUT',
          body: {
            allow_enroll: $('cfgAllowEnroll').checked,
            p2p_enabled: $('cfgP2PEnabled').checked,
            p2p_stun: p2pStun,
            history_days: Number($('cfgDays').value),
            default_pair_ttl: Number($('cfgPairTTL').value) || 300,
          },
        });
        state.configEdited = false;
        showToast('热配置已保存并立即生效');
        await loadOverview();
      } catch (err) {
        showToast(err.message, 'err');
      } finally {
        $('btnSaveRuntime').disabled = false;
      }
    });

    $('btnRotateEnroll').addEventListener('click', () => {
      openConfirm(
        '轮换主机注册令牌',
        '将立即生成新的 enroll-token 并覆盖 /var/lib/audesk/enroll-token.txt，旧令牌作废（不影响已注册主机）。',
        async () => {
          const res = await api('/enroll-token/rotate', { method: 'POST' });
          $('rotatedTokenValue').textContent = res.enroll_token;
          $('rotatedTokenBox').hidden = false;
          showToast('已生成新的注册令牌');
        },
      );
    });
    $('btnCopyRotatedToken').addEventListener('click', () => copyText($('rotatedTokenValue').textContent, '新注册令牌'));

    $('passwordForm').addEventListener('submit', async (e) => {
      e.preventDefault();
      const next = $('pwNext').value;
      if (next !== $('pwConfirm').value) {
        showToast('两次输入的新密码不一致', 'err');
        return;
      }
      $('btnChangePassword').disabled = true;
      try {
        await api('/password', {
          method: 'POST',
          body: { current_password: $('pwCurrent').value, new_password: next },
        });
        $('passwordForm').reset();
        $('initialPwBanner').hidden = true;
        showToast('管理员密码已修改');
      } catch (err) {
        showToast(err.message, 'err');
      } finally {
        $('btnChangePassword').disabled = false;
      }
    });

    $('depPublicURL').addEventListener('change', () => {
      if ($('depHTTPSMode').value !== 'caddy') return;
      try {
        const url = new URL($('depPublicURL').value.trim());
        $('depHTTPSPort').value = url.port || '443';
      } catch { /* Validate on submit. */ }
    });
    $('depHTTPSPort').addEventListener('change', () => {
      if ($('depHTTPSMode').value !== 'caddy') return;
      try {
        const url = new URL($('depPublicURL').value.trim());
        url.port = $('depHTTPSPort').value || '443';
        $('depPublicURL').value = url.href.replace(/\/$/, '');
      } catch { /* A domain alone is also valid. */ }
    });
    $('depHTTPSMode').addEventListener('change', syncDeployModeFields);
    $('deployConfigForm').addEventListener('submit', (e) => {
      e.preventDefault();
      const cfg = {
        https_mode: $('depHTTPSMode').value,
        mirror: $('depMirror').value,
        public_url: $('depPublicURL').value.trim(),
        http_port: Number($('depHTTPPort').value),
        domain: $('depDomain').value.trim(),
        https_port: $('depHTTPSMode').value === 'caddy' ? Number($('depHTTPSPort').value || 443) : 0,
        ip_https: $('depIPHTTPS').checked,
        ipv4: $('depIPv4').value.trim() || 'none',
        ipv6: $('depIPv6').value.trim() || 'none',
        bind_ipv6: $('depBindIPv6').value.trim(),
      };
      openConfirm(
        '应用 VPS 部署配置',
        '将通过本地运维助手执行部署脚本以应用新配置，期间控制面会短暂重启 1–2 秒；若健康检查失败将自动回滚。确认继续？',
        async () => {
          const st = await api('/deploy-config/apply', { method: 'POST', body: { config: cfg } });
          setNextAdmin(adminDestination(cfg, location.origin));
          location.hash = '#upgrade';
          renderOpsStatus(st);
          startOpsPolling();
          showToast('已提交部署配置变更任务');
        },
      );
    });

    $('upTargetTag').addEventListener('input', syncUpgradeButton);
    $('upMirror').addEventListener('change', () => {
      state.noUpdate = false;
      $('updateCheckResult').hidden = true;
      syncUpgradeButton();
    });
    $('btnCheckUpdate').addEventListener('click', async () => {
      $('btnCheckUpdate').disabled = true;
      syncUpgradeButton();
      const box = $('updateCheckResult');
      box.hidden = false;
      box.textContent = '正在查询最新 Release…';
      try {
        const mirror = $('upMirror').value;
        const info = await api(`/upgrade/check?mirror=${encodeURIComponent(mirror)}`);
        if (mirror !== $('upMirror').value) return;
        state.noUpdate = !info.available;
        $('upTargetTag').value = info.available ? info.tag : 'latest';
        box.replaceChildren();
        const line1 = document.createElement('strong');
        line1.textContent = info.available
          ? `发现新版本 ${info.tag}（来源：${info.source}）`
          : `未发现更新的稳定版（来源版本：${info.tag}，来源：${info.source}）`;
        const line2 = document.createElement('small');
        line2.className = 'hint';
        line2.textContent = `SHA-256: ${info.sha256 || '--'}`;
        box.append(line1, line2);
      } catch (err) {
        box.textContent = `检查更新失败：${err.message}`;
        showToast(err.message, 'err');
      } finally {
        $('btnCheckUpdate').disabled = false;
        syncUpgradeButton();
      }
    });

    $('btnStartUpgrade').addEventListener('click', () => {
      const tag = $('upTargetTag').value.trim() || 'latest';
      const mirror = $('upMirror').value;
      openConfirm(
        `升级整个 VPS 至 ${tag}`,
        `将下载并 SHA-256 校验目标版本服务端，提取其内嵌部署脚本执行整机升级（服务端、GOST、防火墙、systemd 单元及 Caddy 配置）。期间控制面会短暂重启，失败自动回滚。确认立即执行？`,
        async () => {
          setNextAdmin('');
          const st = await api('/upgrade/start', { method: 'POST', body: { target_tag: tag, mirror } });
          renderOpsStatus(st);
          startOpsPolling();
          showToast('已启动整机升级任务');
        },
      );
    });

    $('btnRefreshOps').addEventListener('click', async () => {
      try {
        const st = await api('/ops/status');
        renderOpsStatus(st);
      } catch (err) {
        showToast(err.message, 'err');
      }
    });
  }

  async function boot() {
    initTheme();
    bindEvents();
    try {
      const sess = await api('/session');
      state.meta = sess;
      if (sess.authenticated) {
        showApp();
        await Promise.all([loadOverview(), loadDeployConfig()]);
      } else {
        showLogin(sess);
      }
    } catch (err) {
      showLogin();
      $('loginMeta').textContent = '无法连接服务端';
      $('loginError').textContent = err.message;
      $('loginError').hidden = false;
    }
  }

  document.addEventListener('DOMContentLoaded', boot);
})();
