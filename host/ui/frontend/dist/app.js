(() => {
  const api = () => window.go && window.go.main && window.go.main.App;

  let currentDash = null;
  let allLogs = [];
  let qrTimer = null;
  let appliedCfgVersion = -1;
  let settingsDirty = false;
  let enrollDirty = false;

  const $ = (id) => document.getElementById(id);

  function showToast(msg, isErr = false) {
    const el = $('toast');
    el.textContent = msg;
    el.className = isErr ? 'toast err' : 'toast';
    clearTimeout(showToast._t);
    showToast._t = setTimeout(() => el.classList.add('hidden'), 3600);
  }

  function setBadge(id, text, kind) {
    const el = $(id);
    el.textContent = text;
    el.className = 'badge' + (kind ? ' ' + kind : '');
  }

  function shortHash(h) {
    if (!h) return '--';
    return h.length > 16 ? h.slice(0, 12) + '...' + h.slice(-6) : h;
  }

  function fmtTime(unixSec) {
    if (!unixSec) return '--';
    return new Date(unixSec * 1000).toLocaleString('zh-CN', { hour12: false });
  }

  // Tab navigation
  document.querySelectorAll('#navMenu .nav-item').forEach((btn) => {
    btn.addEventListener('click', () => {
      document.querySelectorAll('#navMenu .nav-item').forEach((b) => b.classList.remove('active'));
      document.querySelectorAll('.panel').forEach((p) => p.classList.remove('active'));
      btn.classList.add('active');
      $('tab-' + btn.dataset.tab).classList.add('active');
      if (btn.dataset.tab === 'devices') refreshClients();
      if (btn.dataset.tab === 'logs') refreshLogs();
    });
  });

  async function refreshDashboard() {
    if (!api()) return;
    try {
      const dash = await api().GetDashboard();
      currentDash = dash;
      renderDashboard(dash);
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

    // Service connection pill
    const pill = $('svcBadge');
    if (dash.service_connected) {
      pill.className = 'pill ok';
      $('svcBadgeText').textContent = agent.sandbox_mode ? '后台服务在线（沙箱）' : '后台服务运行中';
      $('degradedBanner').classList.add('hidden');
    } else {
      pill.className = 'pill';
      $('svcBadgeText').textContent = '后台服务未连接';
      $('degradedBanner').classList.remove('hidden');
    }

    // Apollo Card
    if (apollo.service_state === 'running') {
      setBadge('badgeApollo', '运行中', 'ok');
    } else if (apollo.installed) {
      setBadge('badgeApollo', apollo.service_state || '已停止', 'warn');
    } else {
      setBadge('badgeApollo', '未安装', 'err');
    }
    $('valApolloInstalled').textContent = apollo.installed ? '已安装' : '未检测到';
    if (apollo.stream_state === 'unknown') {
      $('valApolloStream').textContent = '状态未知（已启用安全保护）';
    } else if (apollo.stream_active) {
      $('valApolloStream').textContent = '串流进行中 (UDP ' + (apollo.active_udp_ports || []).join(',') + ')';
    } else {
      $('valApolloStream').textContent = '空闲';
    }
    $('valApolloCert').textContent = shortHash(apollo.cert_sha256);
    $('valApolloCert').title = apollo.cert_sha256 || '';
    if (!dash.lock_info || !dash.lock_info.known) {
      $('valDesktopLock').textContent = '未知';
    } else {
      $('valDesktopLock').textContent = dash.lock_info.locked
        ? '已锁屏'
        : '已解锁 (Session ' + dash.lock_info.session_id + ')';
    }

    // VPS Card
    if (!cfg.enrolled) {
      setBadge('badgeServer', '未接入', 'warn');
      setBadge('badgeEnrolled', '未接入', 'warn');
    } else if (agent.server_online) {
      setBadge('badgeServer', '在线', 'ok');
      setBadge('badgeEnrolled', '已接入', 'ok');
    } else {
      setBadge('badgeServer', '离线重连中', 'err');
      setBadge('badgeEnrolled', '已接入（离线）', 'warn');
    }
    $('valServerURL').textContent = cfg.server_url || '未接入';
    $('valHostID').textContent = cfg.host_id || '--';
    $('valServerPorts').textContent = cfg.enrolled ? `STUN ${cfg.stun_port} / Relay ${cfg.relay_port}` : '--';
    $('valServerRTT').textContent = agent.server_rtt_ms ? `${agent.server_rtt_ms} ms` : '--';

    // LAN Card
    setBadge('badgeLAN', lan.active ? '已就绪' : '未监听', lan.active ? 'ok' : 'warn');
    $('valLANIface').textContent = lan.interface_name || '--';
    $('valLANIP').textContent = lan.ipv4 ? `${lan.ipv4}/${lan.prefix}` : '--';
    $('valLANPort').textContent = lan.udp_port ? `UDP ${lan.udp_port}` : '--';
    $('valLANPublished').textContent = lan.last_published ? fmtTime(lan.last_published) : (lan.last_error || '--');

    // Tunnels Card
    const tunnels = agent.active_tunnels || [];
    setBadge('badgeTunnels', `${tunnels.length} 活跃`, tunnels.length > 0 ? 'ok' : '');
    const tBox = $('tunnelsList');
    tBox.textContent = '';
    if (tunnels.length === 0) {
      tBox.className = 'empty-state';
      tBox.textContent = '当前无活跃 ICE / 中继会话';
    } else {
      tBox.className = '';
      tunnels.forEach((t) => {
        const row = document.createElement('div');
        row.className = 'tunnel-row';
        const left = document.createElement('div');
        const title = document.createElement('strong');
        title.textContent = `${t.mode.toUpperCase()} · ${t.client_cert_prefix}`;
        const sub = document.createElement('div');
        sub.className = 'muted small';
        sub.textContent = t.path;
        left.append(title, sub);
        const right = document.createElement('span');
        right.className = 'badge ok';
        right.textContent = fmtTime(t.started_at);
        row.append(left, right);
        tBox.appendChild(row);
      });
    }
    $('valLastRoute').textContent = agent.last_route_label || '--';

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
    if (cfgVer !== appliedCfgVersion) {
      if (!enrollDirty) {
        if (cfg.server_url) $('inServerURL').value = cfg.server_url;
        if (cfg.host_name) $('inHostName').value = cfg.host_name;
        const certVal = cfg.apollo_cert_sha256 || apollo.cert_sha256 || '';
        if (certVal) $('inApolloCert').value = certVal;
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

  async function refreshClients() {
    if (!api() || !currentDash || !currentDash.service_connected || !currentDash.status.agent.config.enrolled) {
      return;
    }
    const wrap = $('clientsList');
    try {
      const clients = (await api().ListClients()) || [];
      wrap.textContent = '';
      if (clients.length === 0) {
        const empty = document.createElement('div');
        empty.className = 'empty-state';
        empty.textContent = '暂无已绑定手机/平板设备，请先生成二维码扫码绑定';
        wrap.appendChild(empty);
        return;
      }
      clients.forEach((c) => {
        const row = document.createElement('div');
        row.className = 'client-row';
        const meta = document.createElement('div');
        meta.className = 'client-meta';
        const title = document.createElement('strong');
        title.textContent = c.device_name || '未命名设备';
        const sub = document.createElement('div');
        sub.className = 'muted small';
        sub.textContent = `证书 ${shortHash(c.client_cert_sha256)} · 绑定于 ${fmtTime(c.paired_at)}`;
        meta.append(title, sub);

        const revokeBtn = document.createElement('button');
        revokeBtn.className = 'btn danger small';
        revokeBtn.textContent = '撤销授权';
        revokeBtn.addEventListener('click', async () => {
          if (!confirm(`确定撤销设备「${c.device_name}」的 AuDesk 访问权限？\n\n此操作将立即断开该设备的活跃 ICE / 中继隧道；若该设备曾直接配对本机 Apollo 局域网，请同步在 Apollo Web 管理台移除。`)) return;
          try {
            await api().RevokeClient(c.client_cert_sha256);
            showToast('已撤销该设备授权并断开其活跃隧道');
            refreshClients();
          } catch (e) {
            showToast('撤销失败: ' + e, true);
          }
        });
        row.append(meta, revokeBtn);
        wrap.appendChild(row);
      });
    } catch (e) {
      wrap.textContent = '获取设备列表失败: ' + e;
    }
  }

  async function refreshLogs() {
    if (!api()) return;
    try {
      allLogs = (await api().GetLogs()) || [];
      renderLogs();
    } catch (_) {
      $('logBox').textContent = '后台服务未连接，暂无聚合日志';
    }
  }

  function renderLogs() {
    const filter = $('logFilter').value;
    const filtered = filter === 'all' ? allLogs : allLogs.filter((e) => e.component === filter);
    if (filtered.length === 0) {
      $('logBox').textContent = '暂无日志记录';
      return;
    }
    $('logBox').textContent = filtered
      .map((e) => `${e.timestamp} [${e.level}] [${e.component}] ${e.message}`)
      .join('\n');
    $('logBox').scrollTop = $('logBox').scrollHeight;
  }

  // Active stream guard modal
  function openGuardModal({ title, desc, showWaitIdle, onWaitIdle, onForce }) {
    $('guardTitle').textContent = title;
    $('guardDesc').textContent = desc;
    const waitBtn = $('btnGuardWaitIdle');
    const forceBtn = $('btnGuardForce');
    const cancelBtn = $('btnGuardCancel');
    waitBtn.classList.toggle('hidden', !showWaitIdle);
    $('guardModal').classList.remove('hidden');

    const close = () => $('guardModal').classList.add('hidden');
    cancelBtn.onclick = close;
    waitBtn.onclick = async () => { close(); if (onWaitIdle) await onWaitIdle(); };
    forceBtn.onclick = async () => { close(); if (onForce) await onForce(); };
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

  ['inServerURL', 'inEnrollToken', 'inHostName', 'inApolloCert'].forEach((id) => {
    $(id).addEventListener('input', () => { enrollDirty = true; });
  });
  ['chkSmallCursor', 'chkAutoLock', 'inAutoLockDelay', 'selWlanAlias'].forEach((id) => {
    $(id).addEventListener('change', () => { settingsDirty = true; });
  });

  $('enrollForm').addEventListener('submit', async (ev) => {
    ev.preventDefault();
    try {
      await api().EnrollHost(
        $('inServerURL').value,
        $('inEnrollToken').value,
        $('inHostName').value,
        $('inApolloCert').value
      );
      $('inEnrollToken').value = '';
      enrollDirty = false;
      showToast('注册成功，后台服务已自动连接 VPS');
      await refreshDashboard();
      await refreshClients();
    } catch (e) {
      showToast('注册失败: ' + e, true);
    }
  });

  $('btnGenQR').addEventListener('click', async () => {
    try {
      const res = await api().GeneratePairQR(300);
      $('qrPlaceholder').classList.add('hidden');
      $('qrImage').src = res.qr_data_url;
      $('qrImage').classList.remove('hidden');
      $('qrUriText').value = res.pair_uri || res.pair_code;
      $('qrMeta').classList.remove('hidden');
      clearInterval(qrTimer);
      const tick = () => {
        const left = Math.max(0, res.expires_at - Math.floor(Date.now() / 1000));
        $('qrCountdown').textContent = left > 0 ? `有效期剩余 ${left} 秒（使用一次后自动失效）` : '二维码已过期，请重新生成';
        if (left === 0) clearInterval(qrTimer);
      };
      tick();
      qrTimer = setInterval(tick, 1000);
      showToast('已生成一次性绑定二维码');
    } catch (e) {
      showToast('生成二维码失败: ' + e, true);
    }
  });

  $('btnCopyPairURI').addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText($('qrUriText').value);
      showToast('已复制绑定链接');
    } catch (e) {
      showToast('复制失败: ' + e, true);
    }
  });

  $('btnRefreshClients').addEventListener('click', refreshClients);

  $('settingsForm').addEventListener('submit', async (ev) => {
    ev.preventDefault();
    try {
      await api().SaveSettings(
        $('selWlanAlias').value,
        $('chkSmallCursor').checked,
        $('chkAutoLock').checked,
        parseInt($('inAutoLockDelay').value, 10) || 0
      );
      settingsDirty = false;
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

  $('btnRecoverDisplay').addEventListener('click', async () => {
    try {
      await api().RecoverDisplay();
      showToast('已触发切回内置物理屏幕');
    } catch (e) {
      showToast('切换失败: ' + e, true);
    }
  });

  $('btnRestartApollo').addEventListener('click', async () => {
    const apollo = currentDash && currentDash.status && currentDash.status.apollo;
    const activeOrUnknown = apollo && (apollo.stream_active || apollo.stream_state === 'unknown');
    if (activeOrUnknown) {
      openGuardModal({
        title: apollo.stream_state === 'unknown' ? '无法确认串流状态' : '当前检测到活跃 Apollo 串流',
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
    const apollo = currentDash && currentDash.status && currentDash.status.apollo;
    const activeOrUnknown = apollo && (apollo.stream_active || apollo.stream_state === 'unknown');
    if (activeOrUnknown) {
      openGuardModal({
        title: apollo.stream_state === 'unknown' ? '无法确认串流状态，谨慎重置虚拟屏' : '检测到活跃串流，谨慎重置虚拟屏',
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
      await navigator.clipboard.writeText($('logBox').textContent);
      showToast('已复制脱敏日志');
    } catch (e) {
      showToast('复制失败: ' + e, true);
    }
  });

  // Initial load + 3s refresh loop
  refreshDashboard();
  setInterval(refreshDashboard, 3000);
})();
