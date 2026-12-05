const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

function mountDashboard(api) {
  const elements = new Map();
  function makeElement() {
    return {
      handlers: {},
      classList: { toggle() {} },
      addEventListener(event, handler) { this.handlers[event] = handler; },
      append(...children) { this.children = [...(this.children || []), ...children]; },
      appendChild() {},
      replaceChildren(...children) { this.children = children; },
      removeAttribute(name) { delete this[name]; },
      focus() {},
    };
  }
  function element(id) {
    if (!elements.has(id)) elements.set(id, makeElement());
    return elements.get(id);
  }
  const family = element('selWGFamily');
  family.options = ['auto', 'ipv4', 'ipv6'].map((value) => ({ value }));
  element('selWlanAlias').options = [{ value: '' }];
  let refresh;
  const script = fs.readFileSync(path.join(__dirname, 'dist', 'app.js'), 'utf8');
  vm.runInNewContext(script, {
    window: {
      go: { main: { App: api } },
      location: { hash: '' },
      matchMedia: () => ({ matches: false, addEventListener() {} }),
      localStorage: { getItem: () => null },
      addEventListener() {},
      confirm: () => true,
    },
    document: {
      documentElement: { dataset: {} },
      getElementById: element,
      querySelector: () => null,
      querySelectorAll: () => [],
      createElement: makeElement,
    },
    setInterval: (handler) => { refresh = handler; },
    clearInterval() {},
    setTimeout() {},
    clearTimeout() {},
  });
  return { element, refresh };
}

test('overview shows per-device routes only during a stream and refreshes on demand', async () => {
  const config = { enrolled: true, host_id: '0123456789abcdef' };
  let streamState = 'idle';
  let vpsSource = 'ready';
  let devices = [];
  let reads = 0;
  const { element, refresh } = mountDashboard({
    async GetDashboard() {
      return {
        service_connected: true,
        status: { agent: { config }, apollo: { stream_state: streamState } },
      };
    },
    async ListDevices() {
      reads++;
      return { devices, apollo_source: 'ready', vps_source: vpsSource };
    },
  });
  const route = element('valStreamRoute');
  const list = element('streamRouteList');
  const notice = element('streamRouteNotice');
  const manualRefresh = element('btnRefresh').handlers.click;
  await refresh();
  assert.equal(route.hidden, true);
  assert.equal(reads, 0);

  streamState = 'active';
  await refresh();
  assert.equal(route.hidden, false);
  assert.equal(reads, 1);
  assert.match(notice.textContent, /等待客户端上报线路/);
  assert.equal(list.hidden, true);

  devices = [
    { device_name: '手机', stream: { route: 'direct', control_rtt_ms: 0, frame_loss_bp: 25 } },
    { device_name: '平板', stream: { route: 'relay_ipv6', control_rtt_ms: 40 } },
    { device_name: '笔记本', stream: { route: 'relay_ipv4' } },
    { device_name: '已配对设备' },
  ];
  await manualRefresh();
  assert.equal(notice.hidden, true);
  assert.equal(list.hidden, false);
  const rows = Array.from(list.children, (row) => Array.from(row.children, (cell) => cell.textContent));
  assert.deepEqual(rows, [
    ['手机', '局域网直连 · 控制通道 RTT 0 ms · 网络丢帧 0.25%'],
    ['平板', 'VPS IPv6 中继 · 控制通道 RTT 40 ms'],
    ['笔记本', 'VPS IPv4 中继'],
  ]);

  vpsSource = 'unavailable';
  await manualRefresh();
  assert.equal(list.hidden, true);
  assert.match(notice.textContent, /无法从 VPS 读取/);

  streamState = 'idle';
  await refresh();
  assert.equal(route.hidden, true);
  assert.equal(list.children.length, 0);
  assert.equal(reads, 3);
});

test('Windows update is checked and installed only by user action', async () => {
  const installs = [];
  const { element } = mountDashboard({
    async GetDashboard() { return { service_connected: false }; },
    async CheckForUpdate() {
      return { current_version: '0.2.3', latest_version: '0.2.4', source: 'CNB', available: true };
    },
    async InstallUpdate(version) {
      installs.push(version);
      return 'GitHub';
    },
  });
  const check = element('btnCheckUpdate');
  const install = element('btnInstallUpdate');
  const status = element('updateStatus');
  await install.handlers.click();
  assert.deepEqual(installs, []);
  await check.handlers.click();
  assert.equal(install.hidden, false);
  assert.match(status.textContent, /v0\.2\.4（CNB）/);
  assert.deepEqual(installs, []);
  await install.handlers.click();
  assert.deepEqual(installs, ['0.2.4']);
  assert.match(status.textContent, /已从 GitHub 下载并校验/);
});

test('WireGuard controls refresh without losing a pending family selection', async () => {
  const cfg = {
    enrolled: true,
    host_id: '0123456789abcdef',
    wg_assigned_ip: '10.78.0.2/32',
    wg_endpoint_family: 'ipv4',
    wg_endpoint_ipv4: '203.0.113.2:3479',
    relay_ipv4: '203.0.113.2',
    relay_port_offset: 0,
  };
  let version = 1;
  let failReconnect = true;
  let reconnectPending;
  const api = {
    async GetDashboard() {
      return { service_connected: true, status: { agent: { config_version: version, config: { ...cfg } } } };
    },
    async ReconnectWireGuard(selected) {
      assert.equal(selected, 'ipv6');
      if (failReconnect) throw new Error('test reconnect failure');
      if (reconnectPending) await reconnectPending;
      cfg.wg_endpoint_family = selected;
      version++;
    },
  };
  const { element, refresh } = mountDashboard(api);
  const family = element('selWGFamily');
  await refresh();
  assert.equal(family.options[1].disabled, false);
  assert.equal(family.options[2].disabled, true);
  assert.equal(family.value, 'ipv4');
  assert.equal(element('valRelayV6').textContent, '--');

  cfg.wg_endpoint_ipv6 = '[2001:db8::2]:3479';
  cfg.relay_ipv6 = '2001:db8::2';
  cfg.relay_ipv4 = '203.0.113.3';
  cfg.relay_port_offset = 100;
  version++;
  await refresh();
  assert.equal(family.options[2].disabled, false);
  assert.equal(element('valRelayV6').textContent, '2001:db8::2');
  assert.equal(element('valRelayV4').textContent, '203.0.113.3');
  assert.equal(element('valRelayOffset').textContent, '+100');

  family.value = 'ipv6';
  family.handlers.change();
  version++;
  await refresh();
  assert.equal(family.value, 'ipv6');
  await element('btnWGReconnect').handlers.click();
  assert.equal(family.value, 'ipv6');
  assert.equal(cfg.wg_endpoint_family, 'ipv4');

  failReconnect = false;
  let finishReconnect;
  reconnectPending = new Promise((resolve) => { finishReconnect = resolve; });
  const reconnecting = element('btnWGReconnect').handlers.click();
  family.value = 'auto';
  family.handlers.change();
  finishReconnect();
  await reconnecting;
  assert.equal(cfg.wg_endpoint_family, 'ipv6');
  assert.equal(family.value, 'auto');
  cfg.wg_endpoint_family = 'ipv4';
  version++;
  await refresh();
  assert.equal(family.value, 'auto');

  family.value = 'ipv6';
  family.handlers.change();
  delete cfg.wg_endpoint_ipv6;
  version++;
  await refresh();
  assert.equal(family.options[2].disabled, true);
  assert.equal(family.value, 'ipv4');
});

test('a pending binding invitation cannot reappear after host unenrollment', async () => {
  const config = { enrolled: true, host_id: 'test-host' };
  let finishInvite;
  let inviteRequests = 0;
  const { element, refresh } = mountDashboard({
    async GetDashboard() {
      return { service_connected: true, status: { agent: { config: { ...config } } } };
    },
    GeneratePairQR(ttl) {
      assert.equal(ttl, 300);
      inviteRequests++;
      return new Promise((resolve) => { finishInvite = resolve; });
    },
    async UnenrollHost(force) {
      assert.equal(force, false);
      config.enrolled = false;
    },
  });

  await refresh();
  const request = element('btnGenQR').handlers.click();
  await element('btnGenQR').handlers.click();
  assert.equal(inviteRequests, 1);
  await element('btnUnenroll').handlers.click();
  finishInvite({ expires_at: Math.floor(Date.now() / 1000) + 300, pair_uri: 'audesk-test://pair', qr_data_url: 'test-image' });
  await request;
  assert.equal(element('qrUriText').value, '');
  assert.equal(element('qrMeta').hidden, true);
  assert.equal(element('btnGenQR').disabled, true);
});

test('settings and enrollment keep edits made while their requests are pending', async () => {
  let version = 1;
  const cfg = { auto_lock_delay_sec: 3, host_name: 'Original', enrolled: false };
  const pending = {};
  const { element, refresh } = mountDashboard({
    async GetDashboard() {
      return { service_connected: true, status: { agent: { config_version: version, config: { ...cfg } } } };
    },
    SaveSettings(_alias, _cursor, _lock, delay) {
      assert.equal(delay, 7);
      return new Promise((resolve) => {
        pending.settings = () => { cfg.auto_lock_delay_sec = delay; version++; resolve(); };
      });
    },
    EnrollHost(_url, token, name) {
      assert.equal(token, 'first');
      assert.equal(name, 'Submitted');
      return new Promise((resolve) => {
        pending.enroll = () => { cfg.host_name = name; cfg.enrolled = true; version++; resolve(); };
      });
    },
  });
  const event = { preventDefault() {} };
  function edit(id, value) {
    const field = element(id);
    field.value = value;
    field.handlers.input();
  }

  await refresh();
  edit('inAutoLockDelay', '7');
  const saving = element('settingsForm').handlers.submit(event);
  edit('inAutoLockDelay', '15');
  pending.settings();
  await saving;
  await refresh();
  assert.equal(cfg.auto_lock_delay_sec, 7);
  assert.equal(element('inAutoLockDelay').value, '15');

  edit('inHostName', 'Submitted');
  edit('inEnrollToken', 'first');
  const enrolling = element('enrollForm').handlers.submit(event);
  edit('inHostName', 'Still editing');
  edit('inEnrollToken', 'second');
  pending.enroll();
  await enrolling;
  await refresh();
  assert.equal(cfg.host_name, 'Submitted');
  assert.equal(element('inHostName').value, 'Still editing');
  assert.equal(element('inEnrollToken').value, 'second');
  assert.equal(element('inAutoLockDelay').value, '15');
});
