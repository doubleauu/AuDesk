(() => {
  const api = () => window.go && window.go.main && window.go.main.App;

  let currentDash = null;
  let allLogs = [];
  let logError = '';
  let logsLoading = false;
  let renderedLogFilter = null;
  const logScrollPositions = new Map();
  let apolloLoginBusy = false;
  let availableUpdate = '';
  let updateBusy = false;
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
  let lastClientRefresh = 0;
  let renderedDevices = '';
  let streamReportEpoch = 0;
  let renderedStreamReports = '';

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
    if (showingStreamReports()) refreshClients();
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

  function streamReportingState(dash) {
    if (streamState(dash?.status?.apollo || {}) !== 'active') return 'idle';
    if (!dash.service_connected) return 'service_offline';
    return dash.status?.agent?.config?.enrolled ? 'ready' : 'not_enrolled';
  }

  function showingStreamReports() {
    return activePage === 'overview' && streamReportingState(currentDash) === 'ready';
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

  async function refreshDashboard(forceReports = false) {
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
      const reportState = streamReportingState(dash);
      const reportContextChanged = reportState !== streamReportingState(currentDash) ||
        previous?.host_id !== config?.host_id || previous?.server_url !== config?.server_url;
      if (dash.service_connected && previous?.enrolled &&
          (!config?.enrolled || previous.host_id !== config.host_id || previous.server_url !== config.server_url)) {
        resetInvite();
        closeDialog('inviteDialog');
      }
      currentDash = dash;
      renderDashboard(dash);
      if (reportContextChanged) {
        streamReportEpoch++;
        const notices = {
          ready: '正在读取客户端的线路报告…',
          not_enrolled: '绑定 VPS 后，可接收已授权客户端的线路报告。',
          service_offline: '后台服务未连接，暂时无法读取线路报告。',
        };
        updateStreamReports([], notices[reportState]);
      }
      if ((activePage === 'devices' && becameAvailable && dash.service_connected) ||
          (showingStreamReports() && (reportContextChanged || forceReports))) {
        await refreshClients();
      }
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
    $('valStreamRoute').hidden = stream !== 'active';
    if (stream === 'active') {
      const ports = apollo.active_udp_ports?.join('、');
      $('valApolloStream').textContent = apollo.session_source === 'apollo' ? '串流进行中' : '检测到串流端口活动';
      $('valStreamDetail').textContent = ports ? `Apollo 占用媒体 UDP 端口 ${ports}。` : 'Apollo 已确认客户端会话。';
    } else if (stream === 'idle') {
      $('valApolloStream').textContent = '串流空闲';
      $('valStreamDetail').textContent = apollo.session_source === 'apollo'
        ? 'Apollo 已确认无连接，媒体端口空闲。' : 'Apollo 服务未运行，媒体端口空闲。';
    } else {
      $('valApolloStream').textContent = '串流状态未知';
      $('valStreamDetail').textContent = '在故障恢复中连接本机 Apollo，可确认实际会话状态。';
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
    $('btnRefreshClients').disabled = !connected || enrollmentBusy;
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
    const restart = st.apollo_restart || {};
    const restartLabels = {
      waiting: '已预约，等待确认空闲', running: '正在重启 Apollo', cancelled: '重启预约已取消',
      succeeded: 'Apollo 已重启', failed: 'Apollo 重启未完成',
    };
    $('valRestartJob').textContent = [restartLabels[restart.state] || '优先在串流空闲时执行。', restart.message].filter(Boolean).join(' · ');
    $('btnCancelApolloRestart').hidden = restart.state !== 'waiting';
    $('btnCancelApolloRestart').disabled = !connected || !!agent.sandbox_mode;
    if (restart.state === 'waiting' || restart.state === 'running') {
      setControlsDisabled(['btnRestartApollo', 'btnRestartApolloIdle'], true);
    }
    if (restart.state === 'running' || stream === 'unknown') $('btnResetVDD').disabled = true;
    renderApolloLogin();
    const driverLabels = { ready: '就绪', missing: '未找到', not_ready: '未就绪', failed: '初始化失败',
      incompatible: '驱动版本不兼容', watchdog_failed: '驱动监视失败', unknown: '未知' };
    $('valVirtualDriver').textContent = `Windows 驱动 · ${driverLabels[apollo.driver_pnp] || '未知'}　Apollo 驱动 · ${driverLabels[apollo.driver_apollo] || '未知'}`;
    const displayLabels = { created: '虚拟屏已创建', removed: '虚拟屏已移除', failed: '虚拟屏创建或恢复失败' };
    $('valVirtualDisplay').textContent = [displayLabels[apollo.virtual_display] || '暂无可确认的虚拟屏事件', apollo.display_name]
      .filter(Boolean).join(' · ');
    if (displayLabels[apollo.virtual_display]) $('valVirtualDisplay').textContent = '最近事件 · ' + $('valVirtualDisplay').textContent;
    if (apollo.headless) $('valVirtualDisplay').textContent += ' · 已开启无头模式';
    setMessage('apolloLogNotice', connected && !agent.sandbox_mode && apollo.log_readable === false
      ? '无法读取 Apollo 原生日志，请检查 Apollo 是否已启动以及日志路径。' : '');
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
    lastClientRefresh = Date.now();
    if (!currentDash.service_connected) {
      renderedDevices = '';
      setMessage('deviceSyncNotice');
      setTableStatus(body, 5, '后台服务未连接');
      return;
    }
    const epoch = enrollmentEpoch;
    const reportEpoch = streamReportEpoch;
    try {
      const result = await api().ListDevices();
      if (epoch !== enrollmentEpoch || request !== clientRequest) return;
      const clients = result.devices || [];
      if (reportEpoch === streamReportEpoch && streamReportingState(currentDash) === 'ready') {
        const unavailable = result.vps_source === 'unavailable';
        updateStreamReports(unavailable ? [] : clients, unavailable
          ? '暂时无法从 VPS 读取线路报告。'
          : '等待客户端上报线路。仅通过 IP 配对的设备需要先绑定 AuDesk。');
      }
      const notices = [];
      if (result.apollo_source === 'unavailable') notices.push('暂时无法读取本机 Apollo 配对记录。');
      if (result.vps_source === 'unavailable') notices.push('暂时无法读取 VPS 授权，Apollo 记录仍可查看。');
      setMessage('deviceSyncNotice', notices.join(' '));
      // Stream reports update their timestamps even when the displayed data
      // stays the same. Avoid replacing the table and disrupting keyboard focus.
      const snapshot = JSON.stringify(clients, (key, value) => key === 'observed_at' ? undefined : value);
      if (snapshot === renderedDevices) return;
      renderedDevices = snapshot;
      if (clients.length === 0) {
        setTableStatus(body, 5, '暂无可显示的设备');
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
        const report = formatStreamReport(c.stream);
        if (report) {
          const route = document.createElement('small');
          route.textContent = report;
          name.appendChild(route);
        }
        const paired = document.createElement('td');
        paired.textContent = fmtTime(c.paired_at);
        const apolloPair = document.createElement('td');
        const pairedLabels = { paired: '已配对', unpaired: '未配对', unknown: '无法确认' };
        apolloPair.textContent = c.vps_authorization === 'none' && c.apollo_pairing === 'paired'
          ? '仅 Apollo 配对' : pairedLabels[c.apollo_pairing] || '无法确认';
        const authorization = document.createElement('td');
        const authorizationLabels = { authorized: '已授权', none: '未授权', unknown: '无法确认' };
        authorization.textContent = authorizationLabels[c.vps_authorization] || '无法确认';
        const action = document.createElement('td');
        row.append(name, paired, apolloPair, authorization, action);
        if (c.vps_authorization !== 'authorized') {
          action.textContent = '只读';
          return row;
        }
        const revokeBtn = document.createElement('button');
        revokeBtn.className = 'btn danger compact';
        revokeBtn.type = 'button';
        revokeBtn.textContent = '撤销授权';
        revokeBtn.addEventListener('click', async () => {
          if (!currentDash?.status?.apollo?.web_signed_in) {
            window.location.hash = 'recovery';
            return;
          }
          if (!window.confirm(`确定解除设备「${c.device_name}」的 Apollo 配对并撤销 AuDesk 授权？此设备正在串流时会断开连接。`)) return;
          revokeBtn.disabled = true;
          try {
            await api().RevokeClient(c.client_cert_sha256);
            showToast('已解除 Apollo 配对并撤销 AuDesk 授权');
          } catch (e) {
            showToast('撤销失败: ' + e, true);
          } finally {
            revokeBtn.disabled = false;
            refreshClients();
          }
        });
        action.appendChild(revokeBtn);
        return row;
      });
      body.replaceChildren(...rows);
    } catch (e) {
      if (epoch === enrollmentEpoch && request === clientRequest) {
        if (reportEpoch === streamReportEpoch && streamReportingState(currentDash) === 'ready') {
          updateStreamReports([], '暂时无法读取线路报告。');
        }
        renderedDevices = '';
        setMessage('deviceSyncNotice');
        setTableStatus(body, 5, '获取设备列表失败: ' + e);
      }
    }
  }

  function formatStreamReport(report) {
    const labels = { direct: '局域网直连', p2p: 'P2P 直连', relay_ipv4: 'VPS IPv4 中继', relay_ipv6: 'VPS IPv6 中继' };
    const label = labels[report?.route];
    if (!label) return '';
    const fields = [label];
    if (Number.isInteger(report.control_rtt_ms)) fields.push(`控制通道 RTT ${report.control_rtt_ms} ms`);
    if (Number.isInteger(report.frame_loss_bp)) fields.push(`网络丢帧 ${(report.frame_loss_bp / 100).toFixed(2)}%`);
    return fields.join(' · ');
  }

  function updateStreamReports(clients, notice = '') {
    const reports = clients.flatMap((client) => {
      const route = formatStreamReport(client.stream);
      return route ? [{ name: client.device_name || '未命名设备', route }] : [];
    });
    const message = reports.length ? '' : notice;
    const snapshot = JSON.stringify([reports, message]);
    if (snapshot === renderedStreamReports) return;
    renderedStreamReports = snapshot;
    setMessage('streamRouteNotice', message);
    const list = $('streamRouteList');
    list.hidden = reports.length === 0;
    list.replaceChildren(...reports.map(({ name, route }) => {
      const row = document.createElement('li');
      const device = document.createElement('strong');
      const detail = document.createElement('span');
      device.textContent = name;
      detail.textContent = route;
      row.append(device, detail);
      return row;
    }));
  }

  async function refreshLogs() {
    if (!api() || logsLoading) return;
    logsLoading = true;
    try {
      const entries = (await api().GetLogs()) || [];
      if (activePage !== 'logs' || (!logError && JSON.stringify(entries) === JSON.stringify(allLogs))) return;
      allLogs = entries;
      logError = '';
    } catch (_) {
      if (activePage !== 'logs') return;
      allLogs = [];
      logError = '后台服务未连接，暂无日志';
    } finally {
      logsLoading = false;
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
    const box = $('logBox');
    const filter = $('logFilter').value;
    const scrollLimit = box.scrollHeight - box.clientHeight;
    if (renderedLogFilter !== null && scrollLimit > 0) {
      const atEnd = scrollLimit - box.scrollTop < 24;
      logScrollPositions.set(renderedLogFilter, atEnd ? null : box.scrollTop);
    }
    renderedLogFilter = filter;
    $('btnCopyLogs').disabled = entries.length === 0;
    if (!entries.length) {
      setTableStatus(body, 4, logError || '暂无日志记录');
      return;
    }
    const rows = entries.map((entry) => {
      const row = document.createElement('tr');
      row.setAttribute('role', 'row');
      const level = (entry.level || '').toLowerCase();
      [entry.timestamp, entry.level, entry.component, entry.message].forEach((value, column) => {
        const cell = document.createElement('td');
        cell.setAttribute('role', 'cell');
        cell.textContent = value || '--';
        if (column === 1) cell.className = level === 'error' ? 'level error' : level === 'warn' ? 'level warn' : 'level';
        row.appendChild(cell);
      });
      return row;
    });
    body.replaceChildren(...rows);
    box.scrollTop = logScrollPositions.get(filter) ?? box.scrollHeight;
  }

  // Active stream guard modal
  function openGuardModal({ title, desc, showWaitIdle, onWaitIdle, onForce }) {
    $('guardTitle').textContent = title;
    $('guardDesc').textContent = desc;
    const waitBtn = $('btnGuardWaitIdle');
    const forceBtn = $('btnGuardForce');
    const cancelBtn = $('btnGuardCancel');
    waitBtn.hidden = !showWaitIdle;
    forceBtn.hidden = !onForce;

    const close = () => closeDialog('guardModal');
    cancelBtn.onclick = close;
    waitBtn.onclick = async () => { close(); if (onWaitIdle) await onWaitIdle(); };
    forceBtn.onclick = async () => { close(); if (onForce) await onForce(); };
    openDialog('guardModal');
  }

  // Event bindings
  $('btnCheckUpdate').addEventListener('click', async () => {
    if (!api() || updateBusy) return;
    updateBusy = true;
    availableUpdate = '';
    $('btnCheckUpdate').disabled = true;
    $('btnInstallUpdate').hidden = true;
    $('updateStatus').textContent = '正在检查正式版本…';
    try {
      const info = await api().CheckForUpdate();
      if (info.available) {
        availableUpdate = info.latest_version;
        $('updateStatus').textContent = `当前 v${info.current_version} · 可升级到 v${info.latest_version}（${info.source}）`;
        $('btnInstallUpdate').hidden = false;
      } else {
        $('updateStatus').textContent = `当前 v${info.current_version} · 暂无更新的正式版`;
      }
    } catch (err) {
      $('updateStatus').textContent = '检查更新失败：' + String(err);
    } finally {
      $('btnCheckUpdate').disabled = false;
      updateBusy = false;
    }
  });

  $('btnInstallUpdate').addEventListener('click', async () => {
    if (!api() || updateBusy || !availableUpdate) return;
    if (!window.confirm(`下载并安装 AuDesk Host v${availableUpdate}？安装会重启宿主服务，请先结束串流。`)) return;
    updateBusy = true;
    setControlsDisabled(['btnCheckUpdate', 'btnInstallUpdate'], true);
    $('updateStatus').textContent = `正在下载并校验 v${availableUpdate}…`;
    try {
      const source = await api().InstallUpdate(availableUpdate);
      $('updateStatus').textContent = `已从 ${source} 下载并校验，请在 Windows 安装向导中完成更新。`;
    } catch (err) {
      $('updateStatus').textContent = '安装更新未启动：' + String(err);
    } finally {
      setControlsDisabled(['btnCheckUpdate', 'btnInstallUpdate'], false);
      updateBusy = false;
    }
  });

  $('btnRefresh').addEventListener('click', () => refreshDashboard(true));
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
      renderedDevices = '';
      setTableStatus($('clientsList'), 5, '正在读取设备');
      resetInvite();
      closeDialog('enrollDialog');
      showToast('已解除本机注册');
    } catch (err) {
      setMessage('enrollError', String(err));
    } finally {
      await refreshDashboard();
      if (activePage === 'devices') refreshClients();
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

  function renderApolloLogin() {
    const apollo = currentDash?.status?.apollo || {};
    const available = currentDash?.service_connected && !currentDash.status.agent.sandbox_mode;
    const saved = !!apollo.web_credentials_saved;
    const connected = !!apollo.web_signed_in;
    $('apolloLoginForm').hidden = !available || saved;
    $('btnApolloLogin').hidden = !available || !saved || connected;
    $('btnApolloLogout').hidden = !available || (!saved && !connected);
    setControlsDisabled(['btnApolloLogin', 'btnApolloLogout', 'btnSubmitApolloLogin'], apolloLoginBusy);
    $('valApolloManagement').textContent = connected
      ? (saved ? '已连接，登录信息已加密保存。' : '已连接。填写一次账号密码即可启用自动重连。')
      : (saved ? '已保存登录信息，可以直接重新连接。' : '首次连接时填写本机 Apollo 的管理账号与密码。');
  }

  async function runApolloLoginAction(action) {
    if (apolloLoginBusy) return;
    apolloLoginBusy = true;
    renderApolloLogin();
    setMessage('apolloLoginError');
    try {
      await action();
      $('apolloUsername').value = '';
    } catch (error) {
      setMessage('apolloLoginError', String(error));
    } finally {
      await refreshDashboard();
      apolloLoginBusy = false;
      renderApolloLogin();
    }
  }

  $('btnApolloLogin').addEventListener('click', () => runApolloLoginAction(() => api().LoginApollo('', '')));
  $('btnApolloLogout').addEventListener('click', () => runApolloLoginAction(() => api().LogoutApollo()));
  $('apolloLoginForm').addEventListener('submit', (event) => {
    event.preventDefault();
    const password = $('apolloPassword').value;
    $('apolloPassword').value = '';
    return runApolloLoginAction(() => api().LoginApollo($('apolloUsername').value, password));
  });
  $('btnCancelApolloRestart').addEventListener('click', async () => {
    try {
      await api().CancelApolloRestart();
      await refreshDashboard();
    } catch (error) {
      showToast(String(error), true);
    }
  });

  document.querySelectorAll('[data-recover-display]').forEach((button) => {
    button.addEventListener('click', async () => {
      try {
        await api().RecoverDisplay();
        showToast('Windows 已确认切回本机屏幕');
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
        onForce: stream === 'active' ? async () => {
          try {
            await api().RestartApollo(true, false);
            showToast('已开始重启 Apollo');
            refreshDashboard();
          } catch (e) {
            showToast('重启失败: ' + e, true);
          }
        } : null,
      });
      return;
    }
    try {
      await api().RestartApollo(false, false);
      showToast('已开始重启 Apollo');
      refreshDashboard();
    } catch (e) {
      showToast('重启失败: ' + e, true);
    }
  });

  $('btnRestartApolloIdle').addEventListener('click', async () => {
    try {
      await api().RestartApollo(false, true);
      showToast('已预约，确认空闲后重启 Apollo');
      refreshDashboard();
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
  setInterval(async () => {
    await refreshDashboard();
    if (activePage === 'logs') await refreshLogs();
    const showingStream = showingStreamReports();
    if ((activePage === 'devices' || showingStream) && currentDash?.service_connected &&
        !enrollmentBusy && Date.now() - lastClientRefresh >= (showingStream ? 3000 : 6000)) {
      await refreshClients();
    }
  }, 3000);
})();
