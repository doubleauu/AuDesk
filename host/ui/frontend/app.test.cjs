const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

test('WireGuard controls refresh without losing a pending family selection', async () => {
  const elements = new Map();
  function element(id) {
    if (!elements.has(id)) {
      elements.set(id, {
        handlers: {},
        classList: { add() {}, remove() {} },
        addEventListener(event, handler) { this.handlers[event] = handler; },
      });
    }
    return elements.get(id);
  }
  const family = element('selWGFamily');
  family.options = ['auto', 'ipv4', 'ipv6'].map((value) => ({ value }));
  element('selWlanAlias').options = [{ value: '' }];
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
  let refresh;
  let failReconnect = true;
  const api = {
    async GetDashboard() {
      return { service_connected: true, status: { agent: { config_version: version, config: { ...cfg } } } };
    },
    async ReconnectWireGuard(selected) {
      assert.equal(selected, 'ipv6');
      if (failReconnect) throw new Error('test reconnect failure');
      cfg.wg_endpoint_family = selected;
      version++;
    },
  };
  const script = fs.readFileSync(path.join(__dirname, 'dist', 'app.js'), 'utf8');
  vm.runInNewContext(script, {
    window: { go: { main: { App: api } } },
    document: { getElementById: element, querySelectorAll: () => [] },
    setInterval: (handler) => { refresh = handler; },
    setTimeout() {},
    clearTimeout() {},
  });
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
  await element('btnWGReconnect').handlers.click();
  assert.equal(cfg.wg_endpoint_family, 'ipv6');
  cfg.wg_endpoint_family = 'ipv4';
  version++;
  await refresh();
  assert.equal(family.value, 'ipv4');

  family.value = 'ipv6';
  family.handlers.change();
  delete cfg.wg_endpoint_ipv6;
  version++;
  await refresh();
  assert.equal(family.options[2].disabled, true);
  assert.equal(family.value, 'ipv4');
});
