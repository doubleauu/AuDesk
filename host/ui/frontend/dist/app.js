(() => {
  const api = () => window.go && window.go.main && window.go.main.App;

  let currentDash = null;
  let allLogs = [];
  let logError = '';
  let qrTimer = null;
  let qrExpiresAt = 0;
  let qrRequest = 0;
  let qrBusy = false;
  let appliedCfgVersion = -1;
  let settingsDirty = false;
  let enrollDirty = false;
  let familyDirty = false;
  let settingsEditVersion = 0;
  let enrollEditVersion = 0;
  let familyEditVersion = 0;
  let familyHostID = '';
  let wgBusy = false;
  let enrollmentBusy = false;
  let enrollmentEpoch = 0;
  let dashboardRequest = 0;
  let dashboardApplied = 0;
  let clientRequest = 0;
  let activePage = 'overview';

  const $ = (id) => document.getElementById(id);

  function showToast(msg, isErr = false) {
    const el = $('toast');
    el.textContent = msg;
    el.classList.toggle('err', isErr);
    el.hidden = false;
    clearTimeout(showToast._t);
    showToast._t = setTimeout(() => { el.hidden = true; }, 3600);
  }

  function setStatus(id, text, kind = '') {
    const el = $(id);
    el.textContent = text;
    el.className = kind ? `status ${kind}` : 'status';
  }

  function setMessage(id, message = '') {
    $(id).textContent = message;
    $(id).hidden = !message;
  }

  function openDialog(id) {
    const dialog = $(id);
    if (!dialog.open) dialog.showModal();
  }

  function closeDialog(id) {
    const dialog = $(id);
    if (dialog.open) dialog.close();
  }

  function shortHash(h) {
    if (!h) return '--';
    return h.length > 16 ? h.slice(0, 12) + '...' + h.slice(-6) : h;
  }

  function fmtTime(unixSec) {
    if (!unixSec) return '--';
    return new Date(unixSec * 1000).toLocaleString('zh-CN', { hour12: false });
  }

  function bindTheme() {
    const system = window.matchMedia('(prefers-color-scheme: dark)');
    const radios = document.querySelectorAll('input[name="theme"]');
    const key = 'audesk-host-theme';
    const nativeThemes = {
      system: 'WindowSetSystemDefaultTheme',
      light: 'WindowSetLightTheme',
      dark: 'WindowSetDarkTheme',
    };
    let choice = 'system';
    try {
      const saved = window.localStorage.getItem(key);
      if (Object.hasOwn(nativeThemes, saved)) choice = saved;
    } catch {
      // Embedded previews can run with storage disabled.
    }
    function applyTheme() {
      document.documentElement.dataset.theme = choice === 'system' ? (system.matches ? 'dark' : 'light') : choice;
      for (const radio of radios) radio.checked = radio.value === choice;
      window.runtime?.[nativeThemes[choice]]?.();
    }
    for (const radio of radios) {
      radio.addEventListener('change', () => {
        choice = radio.value;
        try { window.localStorage.setItem(key, choice); } catch { /* Session-only theme. */ }
        applyTheme();
      });
    }
    system.addEventListener('change', applyTheme);
    applyTheme();
  }

  const views = [...document.querySelectorAll('.page-view')];
  const navigation = document.querySelectorAll('#navMenu a');
  function navigate(focusPage = false) {
    const requested = window.location.hash.slice(1);
    activePage = views.some((view) => view.id === requested) ? requested : 'overview';
    for (const view of views) view.hidden = view.id !== activePage;
    for (const link of navigation) {
      if (link.hash === '#' + activePage) link.setAttribute('aria-current', 'page');
      else link.removeAttribute('aria-current');
    }
    const main = document.querySelector('.main');
    if (main) main.scrollTop = 0;
    if (focusPage) $(activePage).focus({ preventScroll: true });
    if (activePage === 'devices') refreshClients();
    if (activePage === 'logs') refreshLogs();
  }
  window.addEventListener('hashchange', () => navigate(true));
  document.querySelectorAll('[data-close]').forEach((button) => {
    button.addEventListener('click', () => closeDialog(button.dataset.close));
  });

  function streamState(apollo) {
    if (apollo.stream_state === 'unknown') return 'unknown';
    return apollo.stream_active ? 'active' : apollo.stream_state || 'unknown';
  }

  function relayFamilies(config) {
    if (config.relay_ipv6 && config.relay_ipv4) return 'IPv6 与 IPv4 已配置';
    if (config.relay_ipv6) return 'IPv6 已配置';
    if (config.relay_ipv4) return 'IPv4 已配置';
    return '--';
  }

  function elapsed(unixSec) {
    if (!unixSec) return '--';
    const seconds = Math.max(0, Math.floor(Date.now() / 1000) - unixSec);
    return seconds < 60 ? `${seconds} 秒前` : fmtTime(unixSec);
  }

  function setControlsDisabled(ids, disabled) {
    ids.forEach((id) => {
      $(id).disabled = disabled;
    });
  }

  async function refreshDashboard() {
    if (!api()) return;
    const epoch = enrollmentEpoch;
    const request = ++dashboardRequest;
    try {
      const dash = await api().GetDashboard();
      if (epoch !== enrollmentEpoch || request <= dashboardApplied) return;
      dashboardApplied = request;
      const previous = currentDash?.status?.agent?.config;
      const config = dash.status?.agent?.config;
      const becameAvailable = !currentDash?.service_connected || previous?.host_id !== config?.host_id;
      if (dash.service_connected && previous?.enrolled &&
          (!config?.enrolled || previous.host_id !== config.host_id || previous.server_url !== config.server_url)) {
        resetInvite();
        closeDialog('inviteDialog');
      }
      currentDash = dash;
      renderDashboard(dash);
      if (activePage === 'devices' && becameAvailable && dash.service_connected) refreshClients();
    } catch (e) {
      showToast('状态获取失败: ' + e, true);
    }
  }

  function renderDashboard(dash) {
    const st = dash.status || {};
    const agent = st.agent || {};
    const cfg = agent.config || {};
    const apollo = st.apollo || {};
    const lan = agent.lan || {};
    const connected = !!dash.service_connected;
    setStatus('svcBadge', connected ? (agent.sandbox_mode ? '后台服务在线（沙箱）' : '后台服务运行中') : '后台服务未连接',
      connected ? 'ok' : 'warn');
    $('degradedBanner').hidden = connected;

    const serviceLabels = {
      running: '运行中', stopped: '已停止', starting: '启动中', stopping: '停止中', missing: '服务未注册', unknown: '状态未知',
    };
    setStatus('badgeApollo', serviceLabels[apollo.service_state] || '状态未知', apollo.service_state === 'running' ? 'ok' : 'warn');
    $('valApolloInstalled').textContent = apollo.installed ? '已安装' : '未检测到';
    const stream = streamState(apollo);
    if (stream === 'active') {
      const ports = apollo.active_udp_ports?.join('、');
      $('valApolloStream').textContent = '串流进行中';
      $('valStreamDetail').textContent = ports ? `检测到串流 UDP 端口 ${ports}，本次线路未识别。` : '本次线路未识别。';
    } else if (stream === 'idle') {
      $('valApolloStream').textContent = '串流空闲';
      $('valStreamDetail').textContent = '当前未检测到串流使用的 UDP 端口。';
    } else {
      $('valApolloStream').textContent = '串流状态未知';
      $('valStreamDetail').textContent = '执行恢复操作前请确认当前连接状态。';
    }
    $('valHostName').textContent = cfg.host_name || '本机';
    $('valApolloCert').textContent = shortHash(apollo.cert_sha256);
    $('valApolloCert').title = apollo.cert_sha256 || '';
    if (!dash.lock_info || !dash.lock_info.known) {
      $('valDesktopLock').textContent = '未知';
    } else {
      $('valDesktopLock').textContent = dash.lock_info.locked
        ? '已锁屏'
        : '已解锁 (Session ' + dash.lock_info.session_id + ')';
    }

    if (!cfg.enrolled) {
      setStatus('badgeServer', '未接入');
      setStatus('badgeEnrolled', '未注册');
    } else if (agent.server_online) {
      setStatus('badgeServer', '在线', 'ok');
      setStatus('badgeEnrolled', '已注册', 'ok');
    } else {
      setStatus('badgeServer', connected ? '离线重连中' : '状态未知', 'warn');
      setStatus('badgeEnrolled', '已注册（离线）', 'warn');
    }
    $('valServerURL').textContent = cfg.server_url || '未接入';
    $('valHostID').textContent = cfg.host_id || '--';
    $('valServerPorts').textContent = cfg.wg_assigned_ip ? "WireGuard + GOST" : "--";
    $('valServerRTT').textContent = agent.server_rtt_ms ? `${agent.server_rtt_ms} ms` : '--';
    $('valRelayFamily').textContent = relayFamilies(cfg);
    $('valEnrollHost').textContent = cfg.host_name || '本机';
    $('valEnrollAddress').textContent = cfg.server_url || '注册后可生成绑定邀请。';
    $('btnOpenEnroll').textContent = cfg.enrolled ? '管理接入' : 'VPS 设备注册';
    $('enrollTitle').textContent = cfg.enrolled ? '管理 VPS 接入' : 'VPS 设备注册';
    $('enrollDescription').textContent = cfg.enrolled ? '更新本机的注册信息。更换 VPS 前需先注销此主机。' : '让这台电脑接入你的 AuDesk 服务端。';
    $('btnUnenroll').hidden = !cfg.enrolled;
    $('enrollTokenField').hidden = !!cfg.enrolled;
    $('inEnrollToken').required = !cfg.enrolled;
    if (!qrExpiresAt) $('valInviteState').textContent = cfg.enrolled ? '尚未生成邀请' : '等待 VPS 注册';

    setStatus('badgeLAN', lan.active ? '探测就绪' : (connected ? '未监听' : '状态未知'), lan.active ? 'ok' : '');
    $('valLANIface').textContent = lan.interface_name || '--';
    $('valLANIP').textContent = lan.ipv4 ? `${lan.ipv4}/${lan.prefix}` : '--';
    $('valLANPort').textContent = lan.udp_port ? `UDP ${lan.udp_port}` : '--';
    $('valLANPublished').textContent = lan.last_published ? elapsed(lan.last_published) : (lan.last_error || '--');
    $('valLANPublished').title = fmtTime(lan.last_published);

    const wg = agent.wireguard || {};
    setStatus('badgeWG', wg.connected ? '已握手' : wg.running ? '等待握手' : (connected ? '未运行' : '状态未知'),
      wg.connected ? 'ok' : 'warn');
    $('valWGIP').textContent = cfg.wg_assigned_ip || '--';
    $('valWGEndpoint').textContent = wg.endpoint || '--';
    $('valWGHandshake').textContent = elapsed(wg.last_handshake);
    $('valWGHandshake').title = fmtTime(wg.last_handshake);
    $('valWGRx').textContent = wg.running ? formatBytes(wg.rx_bytes) : '--';
    $('valWGTx').textContent = wg.running ? formatBytes(wg.tx_bytes) : '--';
    $('valRelayV6').textContent = cfg.relay_ipv6 || '--';
    $('valRelayV4').textContent = cfg.relay_ipv4 || '--';
    $('valRelayOffset').textContent = cfg.wg_assigned_ip ? '+' + (cfg.relay_port_offset ?? 0) : '--';
    setMessage('valWGError', wg.error);

    setControlsDisabled(['btnOpenReconnect', 'btnWGReconnect'], !connected || !cfg.wg_assigned_ip || wgBusy);
    setControlsDisabled(['btnOpenEnroll', 'btnEnroll'], !connected || enrollmentBusy);
    $('btnCancelEnroll').disabled = enrollmentBusy;
    $('btnUnenroll').disabled = !connected || !cfg.enrolled || enrollmentBusy;
    $('btnRefreshClients').disabled = !connected || !cfg.enrolled || enrollmentBusy;
    $('btnProbeServer').disabled = !connected || !cfg.server_url;
    $('btnSaveSettings').disabled = !connected;
    updateInviteControls();
    setControlsDisabled(['btnRestartApollo', 'btnRestartApolloIdle', 'btnResetVDD'], !connected || agent.sandbox_mode);
    document.querySelectorAll('[data-recover-display]').forEach((button) => {
      button.disabled = !!agent.sandbox_mode;
    });
    $('recoveryNotice').hidden = stream === 'idle' || !connected || !!agent.sandbox_mode;
    $('recoveryNoticeTitle').textContent = stream === 'unknown' ? '无法确认串流状态' : '检测到活跃串流';
    $('btnRestartApollo').textContent = stream === 'idle' ? '立即重启' : '重启选项';
    $('btnResetVDD').textContent = stream === 'idle' ? '重置虚拟屏' : '重置选项';
    const family = $('selWGFamily');
    const endpoints = { ipv6: cfg.wg_endpoint_ipv6, ipv4: cfg.wg_endpoint_ipv4 };
    for (const option of family.options) {
      if (option.value in endpoints) option.disabled = !endpoints[option.value];
    }
    const hostID = cfg.host_id || '';
    if (familyHostID !== hostID || (family.value in endpoints && !endpoints[family.value])) {
      familyDirty = false;
    }
    familyHostID = hostID;
    if (!familyDirty) {
      const saved = cfg.wg_endpoint_family || 'auto';
      family.value = saved in endpoints && !endpoints[saved] ? 'auto' : saved;
    }
    family.disabled = wgBusy;

    // Dynamically sync WLAN dropdown options (both additions and removals, #40)
    const sel = $('selWlanAlias');
    const prevSel = sel.value;
    const ifaces = st.lan_interfaces || [];
    const targetList = [''].concat(ifaces);
    if (cfg.wlan_alias && !targetList.includes(cfg.wlan_alias)) {
      targetList.push(cfg.wlan_alias);
    }
    const curOpts = Array.from(sel.options).map((o) => o.value);
    if (curOpts.length !== targetList.length || curOpts.some((v, idx) => v !== targetList[idx])) {
      sel.textContent = '';
      targetList.forEach((val) => {
        const opt = document.createElement('option');
        opt.value = val;
        opt.textContent = val === '' ? '自动选择（优先 Wi-Fi / 物理网卡）' : val;
        sel.appendChild(opt);
      });
      sel.value = targetList.includes(prevSel) ? prevSel : (cfg.wlan_alias || '');
    }

    // Refresh forms whenever backend config_version advances and user is not actively editing (#40)
    const cfgVer = dash.service_connected ? (agent.config_version || 1) : 0;
    if (!enrollDirty) {
      $('inApolloHTTPPort').value = apollo.http_port || cfg.apollo_http_port || 47989;
      if (!cfg.apollo_cert_sha256 && apollo.cert_sha256) $('inApolloCert').value = apollo.cert_sha256;
    }
    if (cfgVer !== appliedCfgVersion) {
      if (!enrollDirty) {
        $('inServerURL').value = cfg.server_url || '';
        $('inHostName').value = cfg.host_name || '';
        const certVal = cfg.apollo_cert_sha256 || apollo.cert_sha256 || '';
        $('inApolloCert').value = certVal;
      }
      if (!settingsDirty) {
        $('chkSmallCursor').checked = !!cfg.enable_small_cursor;
        $('chkAutoLock').checked = !!cfg.enable_auto_lock;
        $('inAutoLockDelay').value = cfg.auto_lock_delay_sec ?? 3;
        sel.value = cfg.wlan_alias || '';
      }
      appliedCfgVersion = cfgVer;
    }
  }

  function setTableStatus(body, columnCount, message) {
    const row = document.createElement('tr');
    const cell = document.createElement('td');
    cell.colSpan = columnCount;
    cell.textContent = message;
    row.appendChild(cell);
    body.replaceChildren(row);
  }

  async function refreshClients() {
    const body = $('clientsList');
    const request = ++clientRequest;
    if (!currentDash) return;
    if (!currentDash.service_connected) {
      setTableStatus(body, 3, '后台服务未连接');
      return;
    }
    if (!currentDash.status.agent.config.enrolled) {
      setTableStatus(body, 3, '尚未接入 VPS');
      return;
    }
    const epoch = enrollmentEpoch;
    try {
      const clients = (await api().ListClients()) || [];
      if (epoch !== enrollmentEpoch || request !== clientRequest) return;
      if (clients.length === 0) {
        setTableStatus(body, 3, '暂无绑定设备');
        return;
      }
      const rows = clients.map((c) => {
        const row = document.createElement('tr');
        const name = document.createElement('td');
        const title = document.createElement('strong');
        title.textContent = c.device_name || '未命名设备';
        const fingerprint = document.createElement('small');
        fingerprint.textContent = `证书 ${shortHash(c.client_cert_sha256)}`;
        name.append(title, fingerprint);
        const paired = document.createElement('td');
        paired.textContent = fmtTime(c.paired_at);
        const action = document.createElement('td');
        const revokeBtn = document.createElement('button');
        revokeBtn.className = 'btn danger compact';
        revokeBtn.type = 'button';
        revokeBtn.textContent = '撤销授权';
        revokeBtn.addEventListener('click', async () => {
          if (!window.confirm(`确定撤销设备「${c.device_name}」的 AuDesk 访问权限？\n\n此操作只撤销 AuDesk 控制面的设备授权。GOST 中转不校验客户端证书。要切断该设备的远程中转和局域网访问，请同时在 Apollo Web 管理台移除其配对。`)) return;
          try {
            await api().RevokeClient(c.client_cert_sha256);
            showToast('已撤销 AuDesk 授权。请在 Apollo Web 管理台移除该设备配对。');
            refreshClients();
          } catch (e) {
            showToast('撤销失败: ' + e, true);
          }
        });
        action.appendChild(revokeBtn);
        row.append(name, paired, action);
        return row;
      });
      body.replaceChildren(...rows);
    } catch (e) {
      if (epoch === enrollmentEpoch && request === clientRequest) {
        setTableStatus(body, 3, '获取设备列表失败: ' + e);
      }
    }
  }

  async function refreshLogs() {
    if (!api()) return;
    try {
      allLogs = (await api().GetLogs()) || [];
      logError = '';
    } catch (_) {
      allLogs = [];
      logError = '后台服务未连接，暂无日志';
    }
    renderLogs();
  }

  function filteredLogs() {
    const filter = $('logFilter').value;
    return filter === 'all' ? allLogs : allLogs.filter((entry) => entry.component === filter);
  }

  function renderLogs() {
    const entries = filteredLogs();
    const body = $('logRows');
    $('btnCopyLogs').disabled = entries.length === 0;
    if (!entries.length) {
      setTableStatus(body, 4, logError || '暂无日志记录');
      return;
    }
    const rows = entries.map((entry) => {
      const row = document.createElement('tr');
      const level = (entry.level || '').toLowerCase();
      [entry.timestamp, entry.level, entry.component, entry.message].forEach((value, column) => {
        const cell = document.createElement('td');
        cell.textContent = value || '--';
        if (column === 1) cell.className = level === 'error' ? 'level error' : level === 'warn' ? 'level warn' : 'level';
        row.appendChild(cell);
      });
      return row;
    });
    body.replaceChildren(...rows);
    $('logBox').scrollTop = $('logBox').scrollHeight;
  }

  // Active stream guard modal
  function openGuardModal({ title, desc, showWaitIdle, onWaitIdle, onForce }) {
    $('guardTitle').textContent = title;
    $('guardDesc').textContent = desc;
    const waitBtn = $('btnGuardWaitIdle');
    const forceBtn = $('btnGuardForce');
    const cancelBtn = $('btnGuardCancel');
    waitBtn.hidden = !showWaitIdle;

    const close = () => closeDialog('guardModal');
    cancelBtn.onclick = close;
    waitBtn.onclick = async () => { close(); if (onWaitIdle) await onWaitIdle(); };
    forceBtn.onclick = async () => { close(); if (onForce) await onForce(); };
    openDialog('guardModal');
  }

  // Event bindings
  $('btnRefresh').addEventListener('click', refreshDashboard);
  $('btnProbeServer').addEventListener('click', async () => {
    try {
      const rtt = await api().ProbeServer();
      showToast(`VPS 信令响应正常：${rtt} ms`);
      refreshDashboard();
    } catch (e) {
      showToast('VPS 探测失败: ' + e, true);
    }
  });

  const openWeb = () => api().OpenApolloWebUI().catch((e) => showToast('打开失败: ' + e, true));
  $('btnOpenApolloWeb').addEventListener('click', openWeb);
  $('btnOpenApolloWeb2').addEventListener('click', openWeb);

  function formatBytes(bytes = 0) {
    if (bytes >= 1073741824) return (bytes / 1073741824).toFixed(2) + ' GiB';
    if (bytes >= 1048576) return (bytes / 1048576).toFixed(1) + ' MiB';
    if (bytes >= 1024) return (bytes / 1024).toFixed(1) + ' KiB';
    return bytes + ' B';
  }
  $('selWGFamily').addEventListener('change', () => {
    familyDirty = true;
    familyEditVersion++;
  });
  $('btnOpenReconnect').addEventListener('click', () => {
    setMessage('reconnectError');
    openDialog('reconnectDialog');
  });
  $('btnWGReconnect').addEventListener('click', async () => {
    if (wgBusy) return;
    const family = $('selWGFamily');
    const editVersion = familyEditVersion;
    wgBusy = true;
    family.disabled = true;
    $('btnWGReconnect').disabled = true;
    setMessage('reconnectError');
    try {
      await api().ReconnectWireGuard(family.value);
      if (familyEditVersion === editVersion) {
        familyDirty = false;
        closeDialog('reconnectDialog');
      }
      dashboardApplied = dashboardRequest;
    } catch (err) {
      setMessage('reconnectError', '重连失败: ' + err);
    } finally {
      wgBusy = false;
      family.disabled = false;
      await refreshDashboard();
    }
  });
  function setEnrollmentBusy(busy) {
    enrollmentBusy = busy;
    if (currentDash) renderDashboard(currentDash);
  }

  $('btnOpenEnroll').addEventListener('click', () => {
    setMessage('enrollError');
    $('enrollApolloDetails').open = !$('inApolloCert').value;
    openDialog('enrollDialog');
  });
  $('enrollDialog').addEventListener('cancel', (event) => {
    if (enrollmentBusy) event.preventDefault();
  });
  $('enrollDialog').addEventListener('close', () => {
    $('inEnrollToken').value = '';
    if (enrollDirty && !enrollmentBusy) {
      enrollDirty = false;
      appliedCfgVersion = -1;
      if (currentDash) renderDashboard(currentDash);
    }
  });
  ['inApolloCert', 'inApolloHTTPPort'].forEach((id) => {
    $(id).addEventListener('invalid', () => { $('enrollApolloDetails').open = true; });
  });

  $('btnUnenroll').addEventListener('click', async () => {
    if (enrollmentBusy || !window.confirm('注销此主机将关闭其中转入口，并清除 VPS 配对记录。继续？')) return;
    setEnrollmentBusy(true);
    try {
      try {
        await api().UnenrollHost(false);
      } catch (err) {
        if (!window.confirm(`注销失败（${err}）。要强制本地解绑吗？这会删除本机凭据和隧道配置，VPS 可能仍保留原注册与配对记录。`)) return;
        await api().UnenrollHost(true);
      }
      enrollmentEpoch++;
      enrollDirty = false;
      appliedCfgVersion = -1;
      $('inEnrollToken').value = '';
      $('inApolloCert').value = '';
      setTableStatus($('clientsList'), 3, '尚未接入 VPS');
      resetInvite();
      closeDialog('enrollDialog');
      showToast('已解除本机注册');
    } catch (err) {
      setMessage('enrollError', String(err));
    } finally {
      await refreshDashboard();
      setEnrollmentBusy(false);
    }
  });

  ['inServerURL', 'inEnrollToken', 'inHostName', 'inApolloCert', 'inApolloHTTPPort'].forEach((id) => {
    $(id).addEventListener('input', () => {
      enrollDirty = true;
      enrollEditVersion++;
    });
  });
  const markSettingsEdited = () => {
    settingsDirty = true;
    settingsEditVersion++;
  };
  $('inAutoLockDelay').addEventListener('input', markSettingsEdited);
  ['chkSmallCursor', 'chkAutoLock', 'selWlanAlias'].forEach((id) => {
    $(id).addEventListener('change', markSettingsEdited);
  });

  $('enrollForm').addEventListener('submit', async (ev) => {
    ev.preventDefault();
    if (enrollmentBusy) return;
    const editVersion = enrollEditVersion;
    setEnrollmentBusy(true);
    setMessage('enrollError');
    try {
      await api().EnrollHost(
        $('inServerURL').value,
        $('inEnrollToken').value,
        $('inHostName').value,
        $('inApolloCert').value,
        Number($('inApolloHTTPPort').value)
      );
      enrollmentEpoch++;
      resetInvite();
      if (enrollEditVersion === editVersion) {
        $('inEnrollToken').value = '';
        enrollDirty = false;
        appliedCfgVersion = -1;
        closeDialog('enrollDialog');
      }
      showToast('注册成功，后台服务已自动连接 VPS');
      await refreshDashboard();
      await refreshClients();
    } catch (e) {
      setMessage('enrollError', '注册失败: ' + e);
    } finally {
      setEnrollmentBusy(false);
    }
  });

  function updateInviteControls() {
    const available = !!currentDash?.service_connected && !!currentDash.status.agent.config.enrolled;
    const unavailable = !available || enrollmentBusy;
    setControlsDisabled(['btnOpenInviteOverview', 'btnOpenInviteDevices'], unavailable);
    setControlsDisabled(['btnGenQR', 'btnRegenerateQR'], unavailable || qrBusy);
    $('btnGenQR').textContent = qrBusy ? '正在生成…' : '生成二维码';
    $('btnRegenerateQR').textContent = qrBusy ? '正在生成…' : '重新生成';
    $('btnCopyPairURI').disabled = !qrExpiresAt || Date.now() >= qrExpiresAt * 1000;
  }

  function resetInvite() {
    qrRequest++;
    qrBusy = false;
    qrExpiresAt = 0;
    clearInterval(qrTimer);
    qrTimer = null;
    $('qrImage').removeAttribute('src');
    $('qrUriText').value = '';
    $('qrCountdown').textContent = '';
    $('qrMeta').hidden = true;
    $('qrPlaceholder').hidden = false;
    $('inviteStart').hidden = false;
    $('inviteActions').hidden = true;
    $('inviteTitle').textContent = '生成绑定二维码';
    $('inviteFeedback').textContent = '';
    setMessage('inviteError');
    updateInviteControls();
  }

  function tickInvite() {
    const remaining = Math.max(0, qrExpiresAt - Math.floor(Date.now() / 1000));
    const minutes = String(Math.floor(remaining / 60)).padStart(2, '0');
    const seconds = String(remaining % 60).padStart(2, '0');
    $('qrCountdown').textContent = remaining ? `${minutes}:${seconds}` : '已过期';
    $('valInviteState').textContent = remaining ? '已生成一次性邀请' : '邀请已过期';
    if (!remaining) {
      clearInterval(qrTimer);
      qrTimer = null;
      $('qrImage').hidden = true;
      $('qrUriText').value = '';
    }
    updateInviteControls();
  }

  document.querySelectorAll('[data-open-invite]').forEach((button) => {
    button.addEventListener('click', () => {
      $('inviteHost').textContent = currentDash?.status?.agent?.config?.host_name || '本机';
      $('inviteFeedback').textContent = '';
      setMessage('inviteError');
      openDialog('inviteDialog');
    });
  });

  async function generateInvite() {
    if (qrBusy || $('btnGenQR').disabled) return;
    const request = ++qrRequest;
    qrBusy = true;
    updateInviteControls();
    $('inviteFeedback').textContent = '';
    setMessage('inviteError');
    try {
      const res = await api().GeneratePairQR(300);
      if (request !== qrRequest) return;
      qrExpiresAt = res.expires_at;
      $('qrImage').src = res.qr_data_url;
      $('qrImage').hidden = false;
      $('qrUriText').value = res.pair_uri || res.pair_code;
      $('qrPlaceholder').hidden = true;
      $('qrMeta').hidden = false;
      $('inviteStart').hidden = true;
      $('inviteActions').hidden = false;
      $('inviteTitle').textContent = '绑定二维码';
      clearInterval(qrTimer);
      qrTimer = setInterval(tickInvite, 1000);
      tickInvite();
      if ($('inviteDialog').open) $('btnCopyPairURI').focus();
    } catch (e) {
      if (request === qrRequest) setMessage('inviteError', '生成二维码失败: ' + e);
    } finally {
      if (request === qrRequest) {
        qrBusy = false;
        updateInviteControls();
      }
    }
  }

  $('btnGenQR').addEventListener('click', generateInvite);
  $('btnRegenerateQR').addEventListener('click', generateInvite);

  $('btnCopyPairURI').addEventListener('click', async () => {
    if ($('btnCopyPairURI').disabled) return;
    try {
      await navigator.clipboard.writeText($('qrUriText').value);
      $('inviteFeedback').textContent = '已复制绑定链接';
    } catch (_) {
      $('qrUriText').focus();
      $('qrUriText').select();
      $('inviteFeedback').textContent = '已选中链接，可手动复制';
    }
  });

  $('btnRefreshClients').addEventListener('click', refreshClients);

  $('settingsForm').addEventListener('submit', async (ev) => {
    ev.preventDefault();
    const editVersion = settingsEditVersion;
    try {
      await api().SaveSettings(
        $('selWlanAlias').value,
        $('chkSmallCursor').checked,
        $('chkAutoLock').checked,
        parseInt($('inAutoLockDelay').value, 10) || 0
      );
      if (settingsEditVersion === editVersion) {
        settingsDirty = false;
        appliedCfgVersion = -1;
      }
      showToast('配置已保存并立即生效');
      refreshDashboard();
    } catch (e) {
      showToast('保存失败: ' + e, true);
    }
  });

  $('btnTestSmallCursor').addEventListener('click', async () => {
    try {
      await api().ApplySmallCursorNow();
      showToast('已应用 16px 小光标');
    } catch (e) {
      showToast('切换失败: ' + e, true);
    }
  });

  $('btnRestoreCursor').addEventListener('click', async () => {
    try {
      await api().RestoreCursorNow();
      showToast('已恢复系统默认光标');
    } catch (e) {
      showToast('恢复失败: ' + e, true);
    }
  });

  document.querySelectorAll('[data-recover-display]').forEach((button) => {
    button.addEventListener('click', async () => {
      try {
        await api().RecoverDisplay();
        showToast('已触发切回内置物理屏幕');
      } catch (e) {
        showToast('切换失败: ' + e, true);
      }
    });
  });

  $('btnRestartApollo').addEventListener('click', async () => {
    const stream = streamState(currentDash?.status?.apollo || {});
    if (stream !== 'idle') {
      openGuardModal({
        title: stream === 'unknown' ? '无法确认串流状态' : '当前检测到活跃 Apollo 串流',
        desc: '立即重启 ApolloService 会中断当前远控画面！建议选择“等待空闲后自动重启”，或确认后再强制执行。',
        showWaitIdle: true,
        onWaitIdle: async () => {
          try {
            await api().RestartApollo(false, true);
            showToast('已预约：串流结束后将自动重启 Apollo');
          } catch (e) {
            showToast('预约失败: ' + e, true);
          }
        },
        onForce: async () => {
          try {
            await api().RestartApollo(true, false);
            showToast('ApolloService 已重启');
            refreshDashboard();
          } catch (e) {
            showToast('重启失败: ' + e, true);
          }
        },
      });
      return;
    }
    try {
      await api().RestartApollo(false, false);
      showToast('ApolloService 已安全重启');
      refreshDashboard();
    } catch (e) {
      showToast('重启失败: ' + e, true);
    }
  });

  $('btnRestartApolloIdle').addEventListener('click', async () => {
    try {
      await api().RestartApollo(false, true);
      showToast('已预约：检测到串流空闲 3 秒后自动重启 Apollo');
    } catch (e) {
      showToast('预约失败: ' + e, true);
    }
  });

  $('btnResetVDD').addEventListener('click', async () => {
    const stream = streamState(currentDash?.status?.apollo || {});
    if (stream !== 'idle') {
      openGuardModal({
        title: stream === 'unknown' ? '无法确认串流状态，谨慎重置虚拟屏' : '检测到活跃串流，谨慎重置虚拟屏',
        desc: '重置 SudoMaker 虚拟显示适配器会导致正在使用虚拟屏的远控会话黑屏断流。是否仍要强制执行？',
        showWaitIdle: false,
        onForce: async () => {
          try {
            await api().ResetVirtualDisplay(true);
            showToast('已重置虚拟显示适配器');
          } catch (e) {
            showToast('重置失败: ' + e, true);
          }
        },
      });
      return;
    }
    try {
      await api().ResetVirtualDisplay(false);
      showToast('已重置 SudoMaker 虚拟显示适配器');
    } catch (e) {
      showToast('重置失败: ' + e, true);
    }
  });

  $('logFilter').addEventListener('change', renderLogs);
  $('btnRefreshLogs').addEventListener('click', refreshLogs);
  $('btnCopyLogs').addEventListener('click', async () => {
    try {
      const content = filteredLogs()
        .map((entry) => `${entry.timestamp} [${entry.level}] [${entry.component}] ${entry.message}`)
        .join('\n');
      await navigator.clipboard.writeText(content);
      showToast('已复制脱敏日志');
    } catch (e) {
      showToast('复制失败: ' + e, true);
    }
  });

  bindTheme();
  navigate();
  refreshDashboard();
  setInterval(refreshDashboard, 3000);
})();
