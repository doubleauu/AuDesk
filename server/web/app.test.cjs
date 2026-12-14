const test = require('node:test');
const assert = require('node:assert/strict');
const helpers = require('./dist/app.js');

test('computeRelayPorts computes 6 Apollo ports and blocks 47990 / >65000', () => {
  const ok = helpers.computeRelayPorts(47989, 0);
  assert.equal(ok.error, '');
  assert.deepEqual(ok.ports.map((p) => p.relayPort), [47984, 47989, 48010, 47998, 47999, 48000]);

  const slot2 = helpers.computeRelayPorts(47989, 2);
  assert.equal(slot2.error, '');
  assert.deepEqual(slot2.ports.map((p) => p.relayPort), [48184, 48189, 48210, 48198, 48199, 48200]);

  const overflow = helpers.computeRelayPorts(47989, 170);
  assert.notEqual(overflow.error, '');
});

test('detectSlotConflict catches occupied slots and reserved ports while ignoring self', () => {
  const hosts = [
    {
      host_id: 'aaaa1111bbbb2222',
      name: 'PC-0',
      wg_public_key: 'key0',
      port_slot: 0,
      ports: [{ relay_port: 47984 }, { relay_port: 47989 }, { relay_port: 48010 }, { relay_port: 47998 }, { relay_port: 47999 }, { relay_port: 48000 }],
    },
    {
      host_id: 'cccc3333dddd4444',
      name: 'PC-1',
      wg_public_key: 'key1',
      port_slot: 1,
      ports: [{ relay_port: 48084 }, { relay_port: 48089 }, { relay_port: 48110 }, { relay_port: 48098 }, { relay_port: 48099 }, { relay_port: 48100 }],
    },
  ];
  const reserved = { tcp: [80, 443, 8080, 48289], udp: [443, 51820] };

  assert.equal(helpers.detectSlotConflict('aaaa1111bbbb2222', 47989, 0, hosts, reserved).error, '');
  assert.match(helpers.detectSlotConflict('aaaa1111bbbb2222', 47989, 1, hosts, reserved).error, /PC-1/);
  assert.match(helpers.detectSlotConflict('aaaa1111bbbb2222', 47989, 3, hosts, reserved).error, /48289/);
  assert.equal(helpers.detectSlotConflict('aaaa1111bbbb2222', 47989, 2, hosts, reserved).error, '');
});

test('formatting helpers render bytes, duration, routes, firewall, and ops states', () => {
  assert.equal(helpers.formatBytes(0), '0 B');
  assert.equal(helpers.formatBytes(1536), '1.5 KiB');
  assert.equal(helpers.formatDuration(90061), '1 天 1 小时');
  assert.equal(helpers.formatRouteLabel('p2p'), 'P2P 直连');
  assert.equal(helpers.formatRouteLabel('relay_ipv6'), 'IPv6 中转');
  assert.equal(helpers.formatOpsStateLabel('running').cls, 'warn');
  assert.equal(helpers.formatOpsStateLabel('succeeded').cls, 'ok');
  assert.match(
    helpers.formatFirewallText({ all_tcp: [443, 47984], all_udp: [51820, 47998], blocked_ports: [47990] }),
    /47990/,
  );
});

test('upgrade guard requires a newer stable version after a negative latest check', () => {
  const can = (target) => helpers.canStartUpgrade(true, target, '0.3.0-rc.2', true);
  for (const tag of ['', 'latest', 'v0.2.9', 'v0.3.0-rc.3', 'v01.0.0']) assert.equal(can(tag), false);
  assert.equal(can('v0.3.0'), true);
  assert.equal(helpers.canStartUpgrade(true, 'v0.3.0', '0.3.0', false), false);
  assert.equal(helpers.canStartUpgrade(false, 'v1.0.0', '0.3.0', false), false);
});

test('control panel destination matches Caddy port and proxy origin', () => {
  const get = (partial) => helpers.adminDestination({ https_mode: 'caddy', ...partial }, 'https://old.example');
  assert.equal(get({ domain: 'new.example', https_port: 8443 }), 'https://new.example:8443/admin/');
  assert.equal(get({ domain: '2001:db8::1' }), 'https://[2001:db8::1]/admin/');
  assert.equal(get({ public_url: 'https://old.example:8443', https_port: 443 }), '');
  assert.equal(get({ public_url: 'https://new.example:8443', https_mode: 'proxy' }), 'https://new.example:8443/admin/');
  assert.equal(get({ public_url: 'http://new.example' }), '');
});

test('a measured zero is distinct from a missing chart sample', () => {
  assert.notEqual(helpers.chartOpacity(0), helpers.chartOpacity(null));
});
