'use strict';
// The screen of the IT DOCS restore stick. One page, drawn by JavaScript from
// the local tool engine (/api). Layout is 1280×800 and scaled to the screen.

// ---------- helpers ----------
function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') el.className = v;
    else if (k === 'style') el.style.cssText = v;
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k === 'html') el.innerHTML = v;
    else el.setAttribute(k, v === true ? '' : v);
  }
  for (const c of kids.flat(Infinity)) {
    if (c == null || c === false) continue;
    el.appendChild(typeof c === 'string' || typeof c === 'number' ? document.createTextNode(String(c)) : c);
  }
  return el;
}
// put replaces the children of el, leaving out null and false.
function put(el, ...kids) { el.replaceChildren(...kids.flat(Infinity).filter((x) => x != null && x !== false)); }
async function api(path, body) {
  const opt = body === undefined ? {} : {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)};
  const r = await fetch('/api/' + path, opt);
  let j = null;
  try { j = await r.json(); } catch (e) { /* empty */ }
  if (!r.ok) { const e = new Error((j && j.error) || ('Fehler ' + r.status)); e.hibernated = j && j.hibernated; throw e; }
  return j;
}
function toast(msg, err) {
  const t = document.getElementById('toast');
  t.textContent = msg; t.className = 'show' + (err ? ' err' : '');
  clearTimeout(toast.t); toast.t = setTimeout(() => { t.className = ''; }, 4500);
}
function gb(v, ref) {
  ref = ref || v;
  if (ref >= 1e12 && v >= 1e11) return (v / 1e12).toFixed(2).replace('.', ',') + ' TB';
  if (v >= 100e9) return Math.round(v / 1e9) + ' GB';
  if (v >= 1e9 || (ref >= 1e9 && v >= 1e8)) return (v / 1e9).toFixed(1).replace('.', ',') + ' GB';
  if (v >= 1e6) return Math.round(v / 1e6) + ' MB';
  return Math.max(1, Math.round(v / 1e3)) + ' KB';
}
function dt(s) { if (!s) return ''; const d = new Date(s); return d.toLocaleDateString('de-DE') + ' ' + d.toLocaleTimeString('de-DE', {hour: '2-digit', minute: '2-digit'}); }
function diskTitle(d) { return `Platte ${d.number} · ${d.model} · ${gb(d.size_bytes)}`; }
function diskSub(d) { return `SN ${d.serial || 'unbekannt'} · ${({nvme: 'NVMe', sata: 'SATA', sas: 'SAS', usb: 'USB', sd: 'SD-Karte', virtual: 'virtuell'})[d.bus] || 'andere'}${d.rotational ? ' · Festplatte' : (d.bus === 'usb' ? '' : ' · SSD')} · ${d.style.toUpperCase()}`; }
const healthText = {ok: 'Gut', warning: 'Vorsicht', bad: 'Defekt', unknown: 'unbekannt'};
const healthCls = {ok: 'on', warning: 'off', bad: 'badc', unknown: 'off'};

// ---------- scaling ----------
function fit() {
  const s = Math.min(innerWidth / 1280, innerHeight / 800);
  const st = document.getElementById('stage');
  st.style.transform = `scale(${s})`;
  st.style.left = ((innerWidth - 1280 * s) / 2) + 'px';
  st.style.top = ((innerHeight - 800 * s) / 2) + 'px';
}
addEventListener('resize', fit);

// ---------- state and routing ----------
let S = {state: null, view: 'home', args: {}};
const stack = [];
function go(view, args) { stack.push({view: S.view, args: S.args}); S.view = view; S.args = args || {}; render(); }
function back() { const p = stack.pop(); if (p) { S.view = p.view; S.args = p.args; } else { S.view = 'home'; S.args = {}; } render(); }
addEventListener('keydown', (e) => {
  if (e.key === 'Escape') { if (modalOpen()) closeModal(); else if (S.view !== 'home') back(); }
});

let lastSig = '';
async function poll() {
  try { S.state = await api('state'); } catch (e) { /* tool engine restarting */ }
  const st = S.state || {};
  const sig = JSON.stringify([st.configured, st.kind, st.agent_state, st.pairing_code, (st.network || {}).ip, (st.network || {}).nics, st.agent_detail, st.maintenance]);
  if (S.view === 'home' && sig !== lastSig) render();
  else renderFrame();
  lastSig = sig;
}

// ---------- frame ----------
function statusChip() {
  const st = S.state || {};
  const n = st.network || {};
  if (st.agent_state === 'connected') return h('span', {class: 'chip on'}, '● Verbunden · Kennwort ' + (st.pairing_code || ''));
  if (!n.ip) return h('span', {class: 'chip off'}, '● Offline · ohne Netzwerk');
  return h('span', {class: 'chip off'}, '● Verbindung wird aufgebaut …');
}
function frame(title, body, foot) {
  const st = S.state || {};
  const tech = st.kind === 'technician';
  const right = tech ? `Techniker-Stick ${st.stick_name || ''} · ${st.technician || ''}${st.expires_at ? ' · gültig bis ' + new Date(st.expires_at).toLocaleDateString('de-DE') : ''}`
    : `${st.label || 'Restore-Stick'}${st.machine ? ' · ' + st.machine : ''}`;
  return [
    h('div', {class: 'top'},
      h('div', {class: 'brand'}, h('span', {}, h('b', {}, 'IT'), ' DOCS'), h('span', {class: 'sub'}, title), tech ? h('span', {class: 'badge tech'}, 'TECHNIKER-STICK') : null),
      h('div', {id: 'chip'}, statusChip())),
    h('div', {class: 'main'}, body),
    h('div', {class: 'foot'}, h('span', {}, foot || 'Maus oder Tastatur · Esc = zurück'), h('span', {}, right))];
}
function renderFrame() { const c = document.getElementById('chip'); if (c) c.replaceChildren(statusChip()); }

function render() {
  const app = document.getElementById('app');
  const st = S.state;
  if (!st) { app.replaceChildren(...frame('Restore-Stick', h('div', {class: 'center'}, h('div', {class: 'big'}, 'Wird gestartet …')))); return; }
  const v = views[S.view] || views.home;
  app.replaceChildren(...v(S.args));
}

// ---------- modal ----------
function modalOpen() { return document.getElementById('modal').classList.contains('show'); }
function closeModal() { const m = document.getElementById('modal'); m.className = ''; m.replaceChildren(); }
function modal(...kids) {
  const m = document.getElementById('modal');
  m.replaceChildren(h('div', {class: 'dlg'}, ...kids));
  m.className = 'show';
}
function confirmDlg(title, text, okText, danger) {
  return new Promise((res) => {
    modal(h('h2', {}, title), h('div', {class: 'soft', style: 'line-height:1.5;white-space:pre-line'}, text),
      h('div', {class: 'row', style: 'justify-content:flex-end'},
        h('button', {class: 'btn', onclick: () => { closeModal(); res(false); }}, 'Abbrechen'),
        h('button', {class: 'btn ' + (danger ? 'danger' : 'pri'), onclick: () => { closeModal(); res(true); }}, okText)));
  });
}
// withHiber runs fn; if Windows was hibernated, asks once and retries.
async function withHiber(fn) {
  try { return await fn(false); } catch (e) {
    if (!e.hibernated) throw e;
    const ok = await confirmDlg('Windows im Ruhezustand',
      'Windows wurde nur in den Ruhezustand bzw. per Schnellstart beendet. Um etwas zu ändern, muss dieser Zustand verworfen werden. Offene Programme und nicht gespeicherte Daten aus der letzten Sitzung gehen dabei verloren. Windows startet danach ganz normal neu.',
      'Zustand verwerfen und ändern', true);
    if (!ok) throw new Error('Abgebrochen');
    return await fn(true);
  }
}

// ---------- views ----------
const views = {};

function tile(ic, title, text, note, ok, onclick, dim) {
  return h('button', {class: 'tile' + (dim ? ' dim' : ''), onclick},
    h('div', {class: 'ic'}, ic), h('strong', {}, title), h('span', {class: 't'}, text),
    h('span', {class: 'note ' + (ok ? 'ok' : 'warn')}, note));
}

views.home = () => {
  const st = S.state;
  if (!st.configured) {
    return frame('Restore-Stick', h('div', {class: 'center'},
      h('div', {class: 'big'}, 'Dieser Stick ist nicht eingerichtet'),
      h('div', {class: 'soft', style: 'font-size:19px;max-width:760px'}, 'Bitte in der App unter „Wiederherstellung“ einen Restore-Stick erstellen.'),
      netButtons()));
  }
  const connected = st.agent_state === 'connected';
  if (st.maintenance && st.maintenance.active) return maintenanceHome(st);
  if (st.kind !== 'technician') return customerHome(st, connected);
  const banner = connected
    ? h('div', {class: 'banner ok'}, h('div', {}, h('strong', {style: 'font-size:19px'}, 'Mit IT DOCS verbunden'),
        h('div', {class: 'soft'}, 'In der Management-App den Kunden wählen: Dieses Gerät steht dort unter „Auf ein Gerät“.')),
      h('div', {style: 'text-align:right'}, h('div', {class: 'tiny mute'}, 'KENNWORT ZUM WIEDERERKENNEN'), h('div', {class: 'code ok', style: 'font-size:32px'}, st.pairing_code || '')))
    : h('div', {class: 'row between'}, h('div', {style: 'font-size:23px;color:#B8BDC8'}, 'Was möchtest du tun?'), netButtons());
  return frame('Restore-Stick', [banner,
    h('div', {class: 'tiles', style: connected ? 'height:380px' : ''},
      tile('⟲', 'Wiederherstellen', 'Ein Backup auf dieses Gerät zurückspielen.', connected ? 'wird aus der Management-App gestartet' : 'braucht Netzwerk', false, () => toast(connected ? 'Den Restore in der Management-App beim Kunden starten.' : 'Zuerst das Netzwerk einrichten.'), !connected),
      tile('⧉', 'Platte klonen', 'Ganze Platte oder einzelne Partition auf eine andere Platte kopieren.', 'geht ohne Netzwerk', true, () => go('clone')),
      tile('▤', 'Partitionen bearbeiten', 'Verschieben, vergrößern, verkleinern, anlegen, löschen.', 'geht ohne Netzwerk', true, () => go('parts')),
      tile('⚙', 'Weitere Werkzeuge', 'Platten prüfen, Dateien, Registry und mehr.', 'geht ohne Netzwerk', true, () => go('tools')))],
    'Maus oder Tastatur · [N] Netzwerk · [A] Ausschalten');
};

const HELMET = '<svg width="190" height="150" viewBox="0 0 190 150" fill="none" xmlns="http://www.w3.org/2000/svg"><path d="M30 104 C30 58 58 30 95 30 C132 30 160 58 160 104 Z" fill="#F28C1B"/><path d="M80 31 L86 104 L104 104 L110 31 C104 30 86 30 80 31 Z" fill="#FFB25E"/><rect x="14" y="100" width="162" height="18" rx="9" fill="#C96A0C"/><g transform="translate(118 72) rotate(40)"><rect x="-6" y="0" width="12" height="62" rx="5" fill="#ECEEF2"/><path d="M-17 -6 a17 17 0 1 0 34 0 l-8 0 l0 9 l-18 0 l0 -9 Z" fill="#ECEEF2"/></g><g transform="translate(70 80) rotate(-40)"><rect x="-5" y="0" width="10" height="56" rx="4" fill="#9AA0AC"/><rect x="-11" y="-14" width="22" height="18" rx="4" fill="#B8BDC8"/></g></svg>';
// maintenanceHome: IT DOCS works on this computer from the management app.
function maintenanceHome(st) {
  const m = st.maintenance;
  const since = m.since ? new Date(m.since).toLocaleTimeString('de-DE', {hour: '2-digit', minute: '2-digit'}) + ' Uhr' : '';
  const end = async () => {
    if (!await confirmDlg('Wartung beenden?', 'IT DOCS kann danach nichts mehr an diesem Computer ändern, bis der Stick neu gestartet wird. Ein laufender Vorgang wird an der nächsten sicheren Stelle beendet.', 'Wartung beenden', true)) return;
    try { await api('maintenance/end', {}); toast('Wartung beendet'); } catch (e) { toast(e.message, true); }
  };
  return frame('Restore-Stick', h('div', {class: 'center', style: 'gap:22px'},
    h('div', {html: HELMET}),
    h('div', {class: 'big'}, 'IT DOCS führt eine Wartung durch'),
    h('div', {class: 'soft', style: 'font-size:19px'}, m.by ? ['Techniker: ', h('strong', {style: 'color:#fff'}, m.by), since ? ' · seit ' + since : '', ' · Bitte den Rechner nicht ausschalten.'] : 'Bitte den Rechner nicht ausschalten.'),
    m.title ? h('div', {class: 'card', style: 'width:640px;text-align:left'},
      h('div', {class: 'row between'}, h('strong', {style: 'font-size:18px'}, m.title + ' …'), m.percent != null ? h('span', {class: 'mute'}, m.percent + ' %') : null),
      m.percent != null ? h('div', {class: 'bar'}, h('div', {style: `width:${m.percent}%`})) : h('div', {class: 'bar ind'}, h('div'))) : null,
    h('button', {class: 'btn', onclick: end}, 'Wartung beenden')),
  'Die Wartung lässt sich jederzeit beenden · alle Schritte werden protokolliert');
}

function customerHome(st, connected) {
  if (connected) {
    return frame('Restore-Stick', h('div', {class: 'center'},
      h('div', {class: 'chip on', style: 'font-size:18px'}, '● Verbunden mit IT DOCS'),
      h('div', {class: 'soft', style: 'font-size:20px'}, 'Kennwort für die Wiederherstellung:'),
      h('div', {class: 'code', style: 'font-size:72px;background:#1E212A;border:2px solid #F28C1B;border-radius:24px;padding:16px 46px'}, st.pairing_code || ''),
      h('div', {class: 'soft', style: 'font-size:18px;max-width:820px;line-height:1.5'}, 'In der App unter „Wiederherstellung“ dieses Gerät wählen und das Kennwort vergleichen. Das Gerät bleibt eingeschaltet, bis die Wiederherstellung fertig ist.')),
      'IT DOCS kann Ihnen jetzt auch aus der Ferne helfen');
  }
  const n = st.network || {};
  let text = 'Dieser Stick spielt ein Backup auf dieses Gerät zurück. Dafür braucht er eine Verbindung zum Internet.';
  if (st.agent_state === 'refused') text = 'Der Stick wurde abgelehnt: ' + (st.agent_detail || '') + ' Bitte einen neuen Stick erstellen.';
  else if (n.nics === 0) text = 'Keine Netzwerkkarte gefunden. Einen USB-Netzwerkadapter einstecken genügt, ohne Neustart.';
  else if (n.ip) text = 'Verbindung zu IT DOCS wird aufgebaut …';
  return frame('Restore-Stick', h('div', {class: 'center'},
    h('div', {style: 'width:96px;height:96px;border-radius:26px;background:#2A2117;color:#F28C1B;font-size:54px;display:flex;align-items:center;justify-content:center'}, '⟲'),
    h('div', {class: 'big'}, 'Backup wiederherstellen'),
    h('div', {class: 'soft', style: 'font-size:20px;max-width:780px;line-height:1.5'}, text),
    netButtons(),
    h('div', {class: 'mute', style: 'font-size:16px'}, 'Sobald der Stick online ist, kann IT DOCS Ihnen aus der Ferne weiterhelfen.')),
    '[N] Netzwerk einrichten · [A] Ausschalten');
}

function netButtons() {
  return h('div', {class: 'row', style: 'justify-content:center'},
    h('button', {class: 'btn pri', onclick: () => go('net')}, 'Netzwerk einrichten'),
    h('button', {class: 'btn', onclick: powerDlg}, 'Neu starten / Ausschalten'));
}
function powerDlg() {
  modal(h('h2', {}, 'Neu starten oder ausschalten?'),
    h('div', {class: 'row', style: 'justify-content:flex-end'},
      h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
      h('button', {class: 'btn', onclick: async () => { closeModal(); try { await api('power', {action: 'reboot'}); } catch (e) { toast(e.message, true); } }}, 'Neu starten'),
      h('button', {class: 'btn danger', onclick: async () => { closeModal(); try { await api('power', {action: 'poweroff'}); } catch (e) { toast(e.message, true); } }}, 'Ausschalten')));
}
addEventListener('keydown', (e) => {
  if (modalOpen() || e.target.tagName === 'INPUT' || e.target.tagName === 'TEXTAREA') return;
  if (S.view === 'home' && (e.key === 'n' || e.key === 'N')) go('net');
  if (S.view === 'home' && (e.key === 'a' || e.key === 'A')) powerDlg();
});

// ---------- network ----------
views.net = (a) => {
  const st = S.state; const n = st.network || {};
  const wifiBox = h('div', {class: 'list scroll', style: 'max-height:330px'}, h('div', {class: 'mute'}, 'WLAN wird gesucht …'));
  const loadWifi = async () => {
    try {
      const l = await api('net/wifi');
      wifiBox.replaceChildren(...(l.length ? l.map((w) => h('button', {class: 'item' + (w.active ? ' sel' : ''), onclick: () => wifiDlg(w)},
        h('span', {class: 'grow'}, h('strong', {}, w.ssid)), h('span', {class: 'mute small'}, (w.secure ? '🔒 ' : '') + w.signal + ' %'))) : [h('div', {class: 'mute'}, 'Kein WLAN gefunden')]));
    } catch (e) { wifiBox.replaceChildren(h('div', {class: 'mute'}, e.message)); }
  };
  setTimeout(loadWifi, 50);
  const ip = h('input', {placeholder: '192.168.1.50/24', style: 'width:100%'}), gw = h('input', {placeholder: '192.168.1.1', style: 'width:100%'}), dns = h('input', {placeholder: 'wie Gateway', style: 'width:100%'});
  return frame('Netzwerk', [
    h('div', {class: 'card'}, h('div', {class: 'row between'}, h('strong', {style: 'font-size:18px'}, 'Aktuelle Verbindung'),
      h('span', {class: n.ip ? 'ok' : 'warn'}, n.ip ? `${({cable: 'Kabel', wifi: 'WLAN', mobile: 'Mobilfunk'})[n.kind] || n.kind} · ${n.ip} (${n.interface})` : (n.nics ? 'keine Verbindung' : 'keine Netzwerkkarte gefunden'))),
      h('span', {class: 'mute small'}, 'Ein Netzwerkkabel oder ein USB-Netzwerkadapter genügt, ohne Neustart.')),
    h('div', {class: 'grid2', style: 'flex:1;min-height:0'},
      h('div', {class: 'card', style: 'min-height:0'}, h('div', {class: 'row between'}, h('strong', {}, 'WLAN'), h('button', {class: 'btn', onclick: loadWifi}, 'Neu suchen')), wifiBox),
      h('div', {class: 'card'}, h('strong', {}, 'Feste IP-Adresse (Kabel)'),
        h('label', {class: 'small mute'}, 'Adresse mit Netzmaske'), ip, h('label', {class: 'small mute'}, 'Gateway'), gw, h('label', {class: 'small mute'}, 'DNS (optional)'), dns,
        h('div', {class: 'row'}, h('button', {class: 'btn pri', onclick: async () => {
          try { await api('net/static', {Address: ip.value, Gateway: gw.value, DNS: dns.value}); toast('Feste IP-Adresse gesetzt'); } catch (e) { toast(e.message, true); }
        }}, 'Übernehmen'), h('span', {class: 'grow'}),
        h('button', {class: 'btn', onclick: async () => {
          try { const r = await api('net/firmware', {}); toast(r.found ? 'Treiber (Firmware) geladen' : 'Keine Firmware gefunden: Ordner „firmware“ auf einem USB-Stick'); } catch (e) { toast(e.message, true); }
        }}, 'Treiber vom USB-Stick laden'))))]);
};
function wifiDlg(w) {
  const pw = h('input', {type: 'password', placeholder: 'WLAN-Kennwort', style: 'width:100%'});
  modal(h('h2', {}, 'WLAN „' + w.ssid + '“'), w.secure ? pw : h('div', {class: 'soft'}, 'Offenes WLAN ohne Kennwort.'),
    h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
      h('button', {class: 'btn pri', onclick: async (e) => {
        e.target.disabled = true; e.target.textContent = 'Verbinde …';
        try { await api('net/wifi', {SSID: w.ssid, Password: pw.value}); closeModal(); toast('Mit „' + w.ssid + '“ verbunden'); poll(); }
        catch (er) { e.target.disabled = false; e.target.textContent = 'Verbinden'; toast(er.message, true); }
      }}, 'Verbinden')));
  setTimeout(() => pw.focus(), 50);
}

// ---------- tools list ----------
function tcard(ic, title, text, onclick, soon) {
  return h('button', {class: 'tcard' + (soon ? ' dim' : ''), onclick: soon ? () => toast(title + ' kommt mit einer der nächsten Versionen.') : onclick},
    h('div', {class: 'ic'}, ic), h('div', {class: 'grow'}, h('div', {class: 'row between'}, h('strong', {style: 'font-size:17px'}, title),
      h('span', {class: 'tiny ' + (soon ? 'mute' : 'ok'), style: 'font-weight:600'}, soon ? 'bald' : 'bereit')),
    h('div', {class: 'mute small', style: 'margin-top:4px;line-height:1.4'}, text)));
}
views.tools = () => frame('Weitere Werkzeuge', [
  h('div', {class: 'sect'}, 'Windows ansehen und reparieren'),
  h('div', {class: 'grid2'},
    tcard('🗂', 'Dateien (Explorer)', 'Windows-Platten durchsuchen, Dateien kopieren, Textdateien bearbeiten.', () => go('files')),
    tcard('⚙', 'Registry von Windows', 'Registry des nicht laufenden Windows ansehen und ändern.', () => go('registry')),
    tcard('⏻', 'Windows-Start reparieren (UEFI)', 'Schreibt Startdateien und Starteintrag neu, wie diskpart + bcdboot.', () => go('uefi')),
    tcard('⛁', 'Festplatten-Treiber zurücksetzen', 'Nach Wechsel AHCI ↔ RAID oder neuer Hardware.', () => go('drivers')),
    tcard('🔑', 'Konten und Passwörter', 'Lokale Konten entsperren, aktivieren, Passwort leeren, Administrator.', () => go('accounts')),
    tcard('⊞', 'Windows installieren', 'Windows 11, Server 2025 oder 2022 vom Stick installieren.', () => go('winsetup'))),
  h('div', {class: 'sect'}, 'Platten'),
  h('div', {class: 'grid3'},
    tcard('♥', 'Platten prüfen', 'Zustand, Lebensdauer, Betriebsstunden und Oberflächentest.', () => go('health')),
    tcard('◈', 'Startpartition und Schreibschutz', 'EFI kennzeichnen, „schreibgeschützt“ und „versteckt“ aufheben.', () => go('attrs')),
    tcard('⌫', 'Platte sicher löschen', 'SSD und Festplatte auf dem sicheren Weg, mit Protokoll.', () => go('erase'))),
  h('div', {class: 'grid3'}, tcard('⇩', 'Dateien retten', 'Partition wiederherstellen, gelöschte Dateien, Tiefensuche.', () => go('rescue')))]);

// ---------- partition bar (as in the designs) ----------
const kindColor = {efi: '#33507E', msr: '#3A3F4B', windows: '#B8691A', recovery: '#2D6B46', data: '#5B4A8F', other: '#3A3F4B'};
function partName(p) {
  if (p.isNew) return 'Neu: ' + (p.label || (p.fs || '').toUpperCase());
  if (p.kind === 'efi') return 'EFI-Start';
  if (p.kind === 'msr') return 'MSR';
  if (p.kind === 'recovery') return 'Recovery';
  if (p.windows) return 'C: ' + p.windows;
  return p.label || ('Partition ' + p.number);
}
function diskBar(d, sel, onpick, onfree, selFree) {
  const parts = [];
  let pos = 1 << 20;
  const total = d.size_bytes || 1;
  const end = Math.floor((total - (2 << 20)) / (1 << 20)) * (1 << 20);
  for (const p of [...d.partitions].sort((a, b) => a.offset_bytes - b.offset_bytes)) {
    if (p.offset_bytes - pos >= (1 << 20) * 8) parts.push({free: true, offset: pos, size: p.offset_bytes - pos});
    parts.push(p); pos = p.offset_bytes + p.size_bytes;
  }
  if (end - pos >= (1 << 20) * 8) parts.push({free: true, offset: pos, size: end - pos});
  return h('div', {style: 'display:flex;height:66px;border-radius:12px;overflow:hidden;gap:3px'}, ...parts.map((p) => {
    const size = p.free ? p.size : p.size_bytes;
    const flex = Math.max(size / total * 100, 4);
    if (p.free) {
      const fsel = selFree && selFree(p);
      return h('div', {onclick: onfree ? () => onfree(p) : null, style: `flex:${flex};background:repeating-linear-gradient(45deg,#2A2E38 0 8px,#232730 8px 16px);display:flex;flex-direction:column;justify-content:center;padding:0 10px;font-size:13px;color:#9AA0AC;overflow:hidden;white-space:nowrap;${onfree ? 'cursor:pointer;' : ''}${fsel ? 'outline:3px solid #F28C1B;outline-offset:-3px' : ''}`}, h('strong', {}, 'frei'), gb(size));
    }
    const isSel = sel && sel(p);
    return h('div', {onclick: onpick ? () => onpick(p) : null, style: `flex:${flex};background:${p.pending ? '#7A5A12' : (kindColor[p.kind] || '#3A3F4B')};color:#fff;display:flex;flex-direction:column;justify-content:center;padding:0 10px;font-size:13px;overflow:hidden;white-space:nowrap;${onpick ? 'cursor:pointer;' : ''}${isSel ? 'outline:3px solid #F28C1B;outline-offset:-3px' : ''}`},
      h('strong', {}, partName(p)), `${gb(p.size_bytes)} · ${p.fs || '–'}${p.attributes && p.attributes.length ? ' · ' + p.attributes.map((a) => ({readonly: 'schreibgeschützt', hidden: 'versteckt', no_letter: 'kein Buchstabe', required: 'System'})[a] || a).join(', ') : ''}`);
  }));
}
function steps(i, names) {
  return h('div', {class: 'steps'}, ...names.map((n, k) => h('span', {class: 'step' + (k === i ? ' cur' : (k < i ? ' done' : ''))}, (k < i ? '✓ ' : (k + 1) + ' ') + n)));
}
async function startJob(req, extra) {
  try { const j = await withHiber((drop) => api('jobs', {...req, drop_hiber: drop})); go('job', {id: j.job_id, ...(extra || {})}); } catch (e) { toast(e.message, true); }
}

// ---------- Windows start (UEFI) ----------
views.uefi = (a) => {
  const st = a.st || (a.st = {win: null, entry: true, format: false});
  const box = h('div', {class: 'main', style: 'gap:14px'});
  (async () => {
    let wins, disks;
    try { [wins, disks] = await Promise.all([api('windows'), api('disks')]); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    if (!wins.length) { put(box, h('div', {class: 'card'}, h('strong', {}, 'Kein Windows gefunden'), h('div', {class: 'soft'}, 'Ist die Platte mit BitLocker verschlüsselt, zuerst unter „Dateien“ entsperren.'))); return; }
    if (!st.win) st.win = wins[0].vol;
    const w = wins.find((x) => x.vol === st.win) || wins[0];
    const chk = await api('uefi/check?win_vol=' + encodeURIComponent(w.vol)).catch((e) => ({ok: false, error: e.message}));
    const d = disks.find((x) => x.number === w.disk);
    put(box, 
      steps(0, ['Auswahl', 'Reparatur', 'Fertig']),
      h('div', {class: 'card'},
        h('div', {class: 'row between'}, h('div', {}, h('strong', {style: 'font-size:18px'}, diskTitle(d)), h('div', {class: 'mute small'}, diskSub(d))),
          wins.length > 1 ? h('select', {onchange: (e) => { st.win = e.target.value; render(); }}, ...wins.map((x) => h('option', {value: x.vol, selected: x.vol === w.vol}, `${x.name} · Platte ${x.disk} · Partition ${x.partition}`))) : null),
        diskBar(d, (p) => p.number === w.partition || (chk.efi && chk.efi.disk === d.number && p.number === chk.efi.partition)),
        h('div', {class: 'grid2'},
          h('div', {class: 'kv'}, h('div', {class: 'k'}, 'Windows'), h('div', {class: 'v', style: 'font-size:16px'}, `${w.name} · Partition ${w.partition}`)),
          h('div', {class: 'kv'}, h('div', {class: 'k'}, 'Startpartition (EFI)'), h('div', {class: 'v ' + (chk.efi ? '' : 'badt'), style: 'font-size:16px'}, chk.efi ? `Platte ${chk.efi.disk} · Partition ${chk.efi.partition} · ${chk.efi.fs || 'nicht lesbar'}` : 'nicht gefunden')))),
      chk.ok ? null : h('div', {class: 'banner warn'}, chk.error || 'Nicht möglich'),
      h('div', {class: 'card'},
        h('label', {class: 'row'}, h('input', {type: 'checkbox', checked: st.entry, onchange: (e) => { st.entry = e.target.checked; }}), h('span', {}, 'Starteintrag „Windows Boot Manager“ im UEFI dieses Computers anlegen', chk.uefi_boot ? '' : h('span', {class: 'mute small'}, ' (Stick läuft nicht im UEFI-Modus: wird übersprungen)'))),
        h('label', {class: 'row'}, h('input', {type: 'checkbox', checked: st.format, onchange: (e) => { st.format = e.target.checked; }}), h('span', {}, 'Startpartition neu formatieren ', h('span', {class: 'mute small'}, chk.efi && !chk.efi.readable ? '(nötig: sie ist nicht lesbar)' : '(nur wenn sie beschädigt ist)'))),
        h('div', {class: 'mute small'}, 'Die bisherige Startkonfiguration bleibt als Sicherung auf der Startpartition (BCD.itdocs-…).')),
      h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'},
        h('button', {class: 'btn', onclick: back}, 'Zurück'),
        h('button', {class: 'btn pri', disabled: !chk.ok, onclick: async () => {
          if (st.format && !await confirmDlg('Startpartition formatieren?', 'Alles auf der Startpartition wird gelöscht und neu geschrieben. Andere Systeme auf dieser Platte (z. B. Linux) starten danach nicht mehr.', 'Formatieren und reparieren', true)) return;
          startJob({tool: 'uefi_repair', uefi: {win_vol: w.vol, format_efi: st.format, boot_entry: st.entry}}, {kind: 'uefi'});
        }}, 'Windows-Start reparieren')));
  })();
  return frame('Windows-Start reparieren', box);
};

// ---------- drivers ----------
views.drivers = (a) => {
  const st = a.st || (a.st = {win: null});
  const box = h('div', {class: 'main', style: 'gap:14px'});
  (async () => {
    let wins;
    try { wins = await api('windows'); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    if (!wins.length) { put(box, h('div', {class: 'card'}, h('strong', {}, 'Kein Windows gefunden'))); return; }
    if (!st.win) st.win = wins[0].vol;
    const w = wins.find((x) => x.vol === st.win) || wins[0];
    let info;
    try { info = await api('drivers?vol=' + encodeURIComponent(w.vol)); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    const off = info.drivers.filter((x) => !x.boot);
    put(box, 
      h('div', {class: 'card'}, h('div', {class: 'row between'}, h('strong', {style: 'font-size:18px'}, w.name + ` · Platte ${w.disk} · Partition ${w.partition}`),
        wins.length > 1 ? h('select', {onchange: (e) => { st.win = e.target.value; render(); }}, ...wins.map((x) => h('option', {value: x.vol, selected: x.vol === w.vol}, x.name + ' · Platte ' + x.disk))) : null),
        h('div', {class: 'soft'}, 'Startet Windows nach einem Wechsel von AHCI auf RAID (oder umgekehrt), nach dem Umstecken der Platte oder auf neuer Hardware nicht mehr (Bluescreen INACCESSIBLE_BOOT_DEVICE), fehlt meist der passende Festplatten-Treiber beim Start.'),
        h('div', {class: 'mute small'}, 'Controller in diesem Computer: ' + (info.controllers.length ? info.controllers.join(' · ') : 'nicht erkannt'))),
      h('div', {class: 'table', style: 'max-height:330px'},
        h('div', {class: 'tr head', style: 'grid-template-columns:1.2fr 1fr 1.6fr'}, h('span', {}, 'TREIBER'), h('span', {}, 'START'), h('span', {}, 'ZUSTAND')),
        ...info.drivers.map((x) => h('div', {class: 'tr', style: 'grid-template-columns:1.2fr 1fr 1.6fr;cursor:default'}, h('span', {class: 'code'}, x.name),
          h('span', {class: 'mute'}, ({0: '0 · Boot', 1: '1 · System', 2: '2 · Automatisch', 3: '3 · Bei Bedarf', 4: '4 · Aus'})[x.start] || x.start),
          h('span', {class: x.boot ? 'ok' : 'warn'}, x.boot ? 'startet beim Systemstart' : (x.override ? 'von Windows abgeschaltet' : 'startet nicht beim Systemstart'))))),
      h('div', {class: 'row', style: 'justify-content:space-between;margin-top:auto'},
        h('span', {class: 'mute small'}, 'Eigene Treiber (.inf) einbinden kommt mit einer der nächsten Versionen.'),
        h('div', {class: 'row'}, h('button', {class: 'btn', onclick: back}, 'Zurück'),
          h('button', {class: 'btn pri', disabled: !off.length, onclick: () => startJob({tool: 'drivers_reset', vol: w.vol})}, off.length ? `Standardtreiber einschalten (${off.length})` : 'Alles schon eingeschaltet'))));
  })();
  return frame('Festplatten-Treiber zurücksetzen', box);
};

// ---------- attributes ----------
views.attrs = (a) => {
  const st = a.st || (a.st = {disk: null, part: null});
  const box = h('div', {class: 'main', style: 'gap:14px'});
  (async () => {
    let disks, wins;
    try { [disks, wins] = await Promise.all([api('disks?fresh=1'), api('windows')]); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    disks = disks.filter((d) => !d.stick);
    if (st.disk == null && disks.length) st.disk = disks[0].number;
    const d = disks.find((x) => x.number === st.disk);
    const p = d && d.partitions.find((x) => x.number === st.part);
    const has = (x) => p && (p.attributes || []).includes(x);
    const setAttr = async (set, clear) => {
      try { await api('attributes', {disk: d.number, partition: p.number, set, clear}); toast('Geändert'); render(); } catch (e) { toast(e.message, true); }
    };
    put(box, 
      h('div', {class: 'row'}, ...disks.map((x) => h('button', {class: 'btn' + (x.number === st.disk ? ' pri' : ''), onclick: () => { st.disk = x.number; st.part = null; render(); }}, `Platte ${x.number} · ${x.model}`))),
      d ? h('div', {class: 'card'}, h('div', {}, h('strong', {style: 'font-size:18px'}, diskTitle(d)), h('div', {class: 'mute small'}, diskSub(d))),
        diskBar(d, (x) => x.number === st.part, (x) => { st.part = x.number; render(); }),
        h('div', {class: 'mute small'}, 'Partition anklicken.')) : null,
      p ? h('div', {class: 'card'}, h('strong', {}, `Partition ${p.number} · ${partName(p)} · ${gb(p.size_bytes)}`),
        h('div', {class: 'grid2'},
          h('button', {class: 'item', onclick: () => setAttr(['efi_type', 'no_letter'], [])}, h('div', {}, h('strong', {}, 'Als EFI-Startpartition kennzeichnen'), h('div', {class: 'mute small'}, p.kind === 'efi' ? 'ist schon EFI' : 'Typ „EFI-System“ und „kein Laufwerksbuchstabe“'))),
          h('button', {class: 'item', onclick: () => setAttr([], ['readonly', 'hidden'])}, h('div', {}, h('strong', {}, 'Schreibschutz und „versteckt“ aufheben'), h('div', {class: 'mute small'}, has('readonly') || has('hidden') ? 'ist gesetzt' : 'ist nicht gesetzt'))))) : null,
      h('div', {class: 'card'}, h('strong', {}, 'Platten in Windows wieder online und beschreibbar'),
        h('div', {class: 'soft small'}, 'Windows merkt sich „offline“ und „schreibgeschützt“ je Platte in seiner Registry (diskpart: attributes disk clear readonly / online disk). Das hebt diese Merkmale für alle Platten auf.'),
        h('label', {class: 'row small'}, h('input', {type: 'checkbox', id: 'san'}), 'Zusätzlich: neue Platten immer online (SAN-Richtlinie „OnlineAll“)'),
        h('div', {class: 'row', style: 'justify-content:flex-end'}, ...wins.map((w) => h('button', {class: 'btn pri', onclick: () => startJob({tool: 'disk_flags', vol: w.vol, san_online: document.getElementById('san').checked})}, 'Aufheben für ' + w.name + ' (Platte ' + w.disk + ')')))));
  })();
  return frame('Startpartition und Schreibschutz', box);
};

// ---------- secure erase ----------
views.erase = (a) => {
  const st = a.st || (a.st = {disk: null});
  const box = h('div', {class: 'main', style: 'gap:14px'});
  (async () => {
    let disks;
    try { disks = (await api('disks?fresh=1')).filter((d) => !d.stick); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    if (st.disk == null && disks.length) st.disk = disks[0].number;
    const d = disks.find((x) => x.number === st.disk);
    const last4 = d && d.serial && d.serial.length >= 4 ? d.serial.slice(-4) : null;
    const inp = h('input', {class: 'code', placeholder: last4 ? '4 Zeichen' : 'LÖSCHEN', style: 'width:200px;font-size:20px;text-transform:uppercase'});
    const how = !d ? '' : d.bus === 'nvme' ? 'NVMe-SSD: Sanitize der Platte selbst (alle Zellen, auch Reserve). Dauert meist nur Minuten.'
      : (d.bus === 'sata' || d.bus === 'sas') ? (d.rotational ? 'Festplatte: ATA Secure Erase der Platte, sonst einmal komplett mit Nullen. Dauert Stunden.' : 'SATA-SSD: ATA Secure Erase (alle Zellen, auch Reserve). Ist es gesperrt, einmal komplett mit Nullen.')
      : 'Einmal komplett mit Nullen überschreiben (USB-Geräte geben die Lösch-Befehle der Platte meist nicht weiter).';
    put(box, 
      h('div', {class: 'list', style: 'max-height:250px'}, ...disks.map((x) => h('button', {class: 'item' + (x.number === st.disk ? ' sel' : ''), onclick: () => { st.disk = x.number; render(); }},
        h('div', {class: 'grow'}, h('strong', {}, diskTitle(x)), h('div', {class: 'mute small'}, diskSub(x))),
        h('span', {class: 'mute small'}, x.partitions.map((p) => partName(p)).join(' · '))))),
      d ? h('div', {class: 'card'}, h('strong', {style: 'font-size:18px'}, 'So wird gelöscht'), h('div', {class: 'soft'}, how),
        h('div', {class: 'mute small'}, 'Danach prüft der Stick eine Stichprobe von über 2.000 Stellen und erstellt ein Löschprotokoll.')) : null,
      d ? h('div', {class: 'banner warn'}, h('div', {}, h('strong', {}, `Alles auf ${diskTitle(d)} wird endgültig gelöscht.`),
        h('div', {}, last4 ? `Zur Bestätigung die letzten 4 Zeichen der Seriennummer eingeben: SN …${'•'.repeat(Math.max(0, d.serial.length - 4)).slice(0, 6)}${last4}` : 'Zur Bestätigung LÖSCHEN eingeben.')), inp) : null,
      h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'},
        h('button', {class: 'btn', onclick: back}, 'Zurück'),
        h('button', {class: 'btn danger', disabled: !d, onclick: () => startJob({tool: 'erase', disk: d.number, serial_last4: inp.value}, {kind: 'erase', disk: d})}, d ? `Platte ${d.number} löschen` : 'Löschen')));
  })();
  return frame('Platte sicher löschen', box);
};

// ---------- disk health ----------
views.health = (a) => {
  const left = h('div', {class: 'list scroll', style: 'width:430px'}, h('div', {class: 'mute'}, 'Platten werden gelesen …'));
  const right = h('div', {class: 'card grow scroll'});
  (async () => {
    try {
      const disks = (await api('disks')).filter((d) => !d.stick);
      if (!disks.length) { left.replaceChildren(h('div', {class: 'mute'}, 'Keine Platte gefunden')); return; }
      const sel = a.disk != null ? a.disk : disks[0].number;
      left.replaceChildren(...disks.map((d) => h('button', {class: 'item' + (d.number === sel ? ' sel' : ''), onclick: () => { S.args = {disk: d.number}; render(); }},
        h('div', {class: 'grow'}, h('strong', {}, diskTitle(d)), h('div', {class: 'mute small'}, diskSub(d))),
        h('span', {class: 'chip ' + healthCls[d.health ? d.health.state : 'unknown'], style: 'padding:5px 11px;font-size:13px'}, healthText[d.health ? d.health.state : 'unknown']))));
      showHealth(right, disks.find((d) => d.number === sel));
    } catch (e) { left.replaceChildren(h('div', {class: 'badt'}, e.message)); }
  })();
  return frame('Platten prüfen', h('div', {class: 'row', style: 'flex:1;min-height:0;align-items:stretch'}, left, right));
};
function kv(k, v, cls) { return h('div', {class: 'kv'}, h('div', {class: 'k'}, k), h('div', {class: 'v ' + (cls || '')}, v)); }
async function showHealth(box, d) {
  let he = d.health;
  const draw = () => {
    const hs = he || {state: 'unknown', attributes: []};
    put(box, 
      h('div', {class: 'row between'}, h('div', {}, h('strong', {style: 'font-size:19px'}, diskTitle(d)), h('div', {class: 'mute small'}, diskSub(d) + (hs.firmware ? ' · Firmware ' + hs.firmware : ''))),
        h('span', {class: 'chip ' + healthCls[hs.state], style: 'font-size:17px'}, 'Zustand: ' + healthText[hs.state])),
      h('div', {class: 'grid3'},
        kv('Temperatur', hs.temperature_c != null ? hs.temperature_c + ' °C' : '–', hs.temperature_c > 55 ? 'warn' : ''),
        kv('Betriebsstunden', hs.power_on_hours != null ? hs.power_on_hours.toLocaleString('de-DE') + ' h' : '–'),
        kv(d.rotational ? 'Neu zugewiesene Sektoren' : 'Lebensdauer verbraucht', d.rotational ? (hs.reallocated != null ? String(hs.reallocated) : '–') : (hs.wear_percent != null ? hs.wear_percent + ' %' : '–'), (d.rotational ? hs.reallocated > 0 : hs.wear_percent >= 90) ? 'warn' : '')),
      h('div', {class: 'table', style: 'max-height:300px'},
        h('div', {class: 'tr head', style: 'grid-template-columns:50px 2fr .7fr .7fr .7fr 1fr'}, h('span', {}, 'ID'), h('span', {}, 'MERKMAL'), h('span', {}, 'WERT'), h('span', {}, 'SCHLECHTESTER'), h('span', {}, 'GRENZE'), h('span', {}, 'ROHWERT')),
        ...(hs.attributes || []).map((x) => h('div', {class: 'tr', style: 'grid-template-columns:50px 2fr .7fr .7fr .7fr 1fr;cursor:default'},
          h('span', {class: 'mute'}, x.id), h('span', {class: x.state === 'ok' ? '' : (x.state === 'bad' ? 'badt' : 'warn')}, x.name), h('span', {}, x.value), h('span', {}, x.worst || ''), h('span', {}, x.threshold || ''), h('span', {class: 'code tiny'}, x.raw)))),
      h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'},
        h('button', {class: 'btn', onclick: async (e) => { e.target.disabled = true; try { he = await api(`disks/${d.number}/health`, {}); draw(); } catch (er) { toast(er.message, true); e.target.disabled = false; } }}, 'Neu einlesen'),
        h('button', {class: 'btn pri', onclick: () => startScan(d)}, 'Oberflächentest starten')));
  };
  draw();
  if (!he) { try { he = await api(`disks/${d.number}/health`, {}); draw(); } catch (e) { /* stays unknown */ } }
}
async function startScan(d) {
  try { const j = await api('jobs', {tool: 'surface_scan', disk: d.number}); go('job', {id: j.job_id, disk: d}); } catch (e) { toast(e.message, true); }
}

// ---------- a running job ----------
views.job = (a) => {
  const box = h('div', {class: 'card grow'});
  const upd = async () => {
    if (S.view !== 'job' || S.args.id !== a.id) return;
    let j;
    try { j = await api('jobs/' + a.id); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    const pr = j.progress || {};
    const map = j.result && j.result.map;
    put(box, 
      h('div', {class: 'row between'}, h('strong', {style: 'font-size:19px'}, j.title), h('span', {class: 'mute'}, pr.text || '')),
      a.disk ? h('div', {class: 'mute small'}, diskTitle(a.disk) + ' · ' + diskSub(a.disk)) : null,
      map ? h('div', {class: 'map'}, ...[...map].map((c) => h('span', {class: c === '.' ? '' : c}))) : null,
      map ? h('div', {class: 'row small soft', style: 'gap:18px'}, h('span', {}, h('span', {class: 'ok'}, '■'), ' gelesen'), h('span', {}, h('span', {class: 'warn'}, '■'), ' langsam'), h('span', {}, h('span', {class: 'badt'}, '■'), ' nicht lesbar'), h('span', {class: 'mute'}, '■ offen'),
        j.result.bad_bytes ? h('span', {class: 'badt'}, 'nicht lesbar: ' + gb(j.result.bad_bytes)) : null) : null,
      pr.percent != null ? h('div', {class: 'bar'}, h('div', {style: `width:${pr.percent}%`})) : (j.state === 'running' ? h('div', {class: 'bar ind'}, h('div')) : null),
      h('div', {class: 'row between'}, h('span', {class: j.state === 'failed' ? 'badt' : (j.state === 'done' ? 'ok' : 'soft')},
        ({running: pr.eta_seconds ? 'noch ca. ' + Math.ceil(pr.eta_seconds / 60) + ' Min.' : 'läuft …', done: 'Fertig', failed: 'Fehler: ' + (j.error || ''), cancelled: 'Abgebrochen'})[j.state] || j.state),
        j.state === 'running' ? h('button', {class: 'btn', onclick: async () => { await api(`jobs/${j.job_id}/cancel`, {}); }}, j.stop_requested ? 'Wird beendet …' : 'Abbrechen') : h('button', {class: 'btn pri', onclick: back}, 'Fertig')),
      j.result && j.result.steps ? h('div', {class: 'list'}, ...j.result.steps.map((x) => h('div', {class: 'item', style: 'cursor:default'},
        h('span', {class: ({done: 'ok', skipped: 'mute', failed: 'warn'})[x.state]}, ({done: '✓', skipped: '–', failed: '!'})[x.state]), h('div', {}, h('strong', {}, x.name), x.text ? h('div', {class: 'mute small'}, x.text) : null)))) : null,
      j.result && j.result.report && j.state !== 'running' ? eraseReport(j.result.report) : null,
      j.state === 'done' && j.tool === 'uefi_repair' ? h('div', {class: 'banner ok'}, 'Jetzt den Stick abziehen und den Computer neu starten. Startet Windows nicht, im UEFI-Menü des Computers „Windows Boot Manager“ wählen.') : null,
      j.log && j.log.length && !(j.result && j.result.steps) ? h('div', {class: 'mute small'}, j.log.slice(-4).map((l) => h('div', {}, l.text))) : null);
    if (j.state === 'running') setTimeout(upd, 1000);
  };
  setTimeout(upd, 10);
  return frame('Vorgang', box, 'Der Vorgang läuft weiter, auch wenn du zurückgehst');
};

// ---------- clone ----------
const GB = 1e9, MiB = 1 << 20;
function vonNach(title, d, extra) {
  return h('div', {class: 'card grow', style: 'gap:4px'}, h('span', {class: 'tiny mute', style: 'letter-spacing:.06em'}, title),
    h('strong', {style: 'font-size:18px'}, diskTitle(d)), h('span', {class: 'mute small'}, diskSub(d)), extra ? h('span', {class: 'soft small'}, extra) : null);
}
views.clone = (a) => {
  const st = a.st || (a.st = {step: 0, whole: true, src: null, part: null, dst: null, mode: 'whole', tpart: null, free: null, size: 0, newIDs: true, check: null});
  const box = h('div', {class: 'main', style: 'gap:12px'});
  const names = ['Was und Quelle', 'Ziel und Größe', 'Prüfen'];
  (async () => {
    let disks;
    try { disks = (await api('disks' + (st.step === 0 && !st.loaded ? '?fresh=1' : ''))).filter((d) => !d.stick); st.loaded = true; } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    const byNum = (n) => disks.find((d) => d.number === n);
    const src = byNum(st.src), dst = byNum(st.dst);
    const sp = src && src.partitions.find((p) => p.number === st.part);
    const req = () => { const s0 = byNum(st.src), d0 = byNum(st.dst); return {source_disk: s0.number, source_serial: s0.serial, source_partition: st.whole ? 0 : st.part, target_disk: d0.number, target_serial: d0.serial,
      mode: st.mode, target_partition: st.tpart || 0, offset_bytes: st.free ? st.free.offset : 0, size_bytes: Math.round((st.size || 0) * GB / MiB) * MiB, new_ids: st.newIDs}; };
    const nav = (ok, label, fn) => h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'},
      h('button', {class: 'btn', onclick: () => { if (st.step) { st.step--; render(); } else back(); }}, 'Zurück'), h('button', {class: 'btn pri', disabled: !ok, onclick: fn}, label));
    if (st.step === 0) {
      put(box, steps(0, names),
        h('div', {class: 'row'}, h('button', {class: 'btn' + (st.whole ? ' pri' : ''), onclick: () => { st.whole = true; st.mode = 'whole'; render(); }}, 'Ganze Platte'),
          h('button', {class: 'btn' + (!st.whole ? ' pri' : ''), onclick: () => { st.whole = false; st.mode = 'free'; render(); }}, 'Einzelne Partition'),
          h('span', {class: 'mute small'}, st.whole ? 'Alle Partitionen, z. B. auf eine neue, größere oder kleinere SSD.' : 'Eine Partition in einen freien Bereich oder an Stelle einer anderen.')),
        h('div', {class: 'list scroll', style: 'flex:1'}, ...disks.map((d) => h('div', {class: 'item' + (d.number === st.src ? ' sel' : ''), style: 'flex-direction:column;align-items:stretch', onclick: () => { if (st.src !== d.number) { st.src = d.number; st.part = null; } render(); }},
          h('div', {class: 'row between'}, h('div', {}, h('strong', {}, diskTitle(d)), h('div', {class: 'mute small'}, diskSub(d))), d.health ? h('span', {class: 'chip ' + healthCls[d.health.state], style: 'padding:4px 10px;font-size:12px'}, healthText[d.health.state]) : null),
          diskBar(d, (p) => !st.whole && d.number === st.src && p.number === st.part, st.whole ? null : (p) => { st.src = d.number; st.part = p.number; render(); })))),
        nav(src && (st.whole || sp), 'Weiter: Ziel wählen', () => { st.step = 1; st.dst = null; st.check = null; render(); }));
      return;
    }
    if (st.step === 1) {
      const targets = disks.filter((d) => st.whole ? d.number !== src.number : true);
      const recheck = async () => { if (!byNum(st.dst)) return; st.check = await api('clone/check', req()).catch((e) => ({ok: false, error: e.message})); render(); };
      const plan = st.check && st.check.ok ? st.check.plan : null;
      const previewDisk = dst && plan && st.mode === 'whole' ? {...dst, partitions: plan.partitions.map((p) => ({...p, kind: (src.partitions.find((x) => x.number === p.number) || {}).kind, windows: (src.partitions.find((x) => x.number === p.number) || {}).windows, number: p.number}))} : dst;
      const flex = plan ? plan.partitions.reduce((m, p) => (p.min_bytes < p.size_bytes || p.size_bytes !== p.source_size_bytes) ? p : m, plan.partitions[0]) : null;
      put(box, steps(1, names),
        h('div', {class: 'row'}, h('span', {class: 'mute small'}, 'Quelle: '), h('strong', {class: 'small'}, st.whole ? diskTitle(src) : `${partName(sp)} (${gb(sp.size_bytes)}) von Platte ${src.number}`)),
        h('div', {class: 'list', style: 'max-height:190px'}, ...targets.map((d) => h('button', {class: 'item' + (d.number === st.dst ? ' sel' : ''), onclick: () => { st.dst = d.number; st.tpart = null; st.free = null; st.size = 0; st.check = null; render(); setTimeout(recheck, 0); }},
          h('div', {class: 'grow'}, h('strong', {}, diskTitle(d)), h('div', {class: 'mute small'}, diskSub(d))), h('span', {class: 'mute small'}, d.partitions.length ? d.partitions.length + ' Partition(en)' : 'leer')))),
        dst ? h('div', {class: 'card'},
          !st.whole ? h('div', {class: 'row'}, ...[['free', 'In freien Bereich'], ['replace', 'Partition ersetzen'], ['whole', 'Ganze Platte (wird gelöscht)']].map(([m, l]) => h('button', {class: 'btn' + (st.mode === m ? ' pri' : ''), onclick: () => { st.mode = m; st.tpart = null; st.free = null; st.check = null; render(); if (m === 'whole') setTimeout(recheck, 0); }}, l))) : null,
          diskBar(previewDisk, (p) => st.mode === 'replace' && p.number === st.tpart, st.mode === 'replace' ? (p) => { st.tpart = p.number; render(); setTimeout(recheck, 0); } : null,
            st.mode === 'free' ? (f) => { st.free = f; render(); setTimeout(recheck, 0); } : null, (f) => st.free && f.offset === st.free.offset),
          st.mode === 'free' && !st.free ? h('div', {class: 'mute small'}, 'Freien Bereich anklicken.') : null,
          st.mode === 'replace' && !st.tpart ? h('div', {class: 'mute small'}, 'Partition anklicken, die ersetzt wird.') : null,
          plan ? h('div', {class: 'row'}, h('span', {class: 'soft'}, st.whole ? `Größe von ${flex ? flex.name : 'Windows'}:` : 'Größe der Kopie:'),
            (() => { const i = h('input', {type: 'number', style: 'width:130px', step: '0.1', value: ((st.whole ? (flex || plan.partitions[0]).size_bytes : plan.partitions[0].size_bytes) / GB).toFixed(1)}); i.addEventListener('change', () => { st.size = Number(i.value); recheck(); }); return i; })(),
            h('span', {class: 'mute small'}, `GB · mindestens ${gb((st.whole ? (flex || plan.partitions[0]) : plan.partitions[0]).min_bytes)}`)) : null,
          st.check && !st.check.ok ? h('div', {class: 'banner warn'}, st.check.error) : null,
          h('label', {class: 'row small'}, h('input', {type: 'checkbox', checked: st.newIDs, onchange: (e) => { st.newIDs = e.target.checked; }}), 'Neue Kennung für die Kopie (empfohlen; nur ausschalten, wenn die alte Platte danach ausgebaut wird)')) : null,
        nav(plan, 'Weiter: Prüfen', () => { st.step = 2; render(); }));
      return;
    }
    const plan = st.check.plan;
    const confirm = h('input', {type: 'checkbox'});
    put(box, steps(2, names),
      h('div', {class: 'row', style: 'gap:12px;flex-wrap:nowrap;align-items:stretch'},
        vonNach('VON (WIRD NUR GELESEN)', src, st.whole ? 'ganze Platte' : partName(sp) + ' · ' + gb(sp.size_bytes)),
        h('div', {style: 'font-size:30px;color:#F28C1B;align-self:center'}, '→'),
        vonNach('NACH', dst, {whole: 'ganze Platte wird gelöscht', free: 'in den freien Bereich', replace: 'ersetzt Partition ' + st.tpart}[st.mode])),
      h('div', {class: 'card'}, h('strong', {}, 'Das passiert'), ...plan.summary.map((x) => h('div', {class: 'soft'}, '• ' + x)),
        h('div', {class: 'mute small'}, `Zu kopieren: etwa ${gb(plan.copy_bytes)} Daten.` + (st.newIDs ? ' Die Kopie bekommt neue Kennungen; Startkonfiguration und Laufwerksbuchstaben werden angepasst.' : ''))),
      ...plan.warnings.map((w) => h('div', {class: 'banner warn'}, w)),
      h('label', {class: 'row'}, confirm, h('span', {}, `Ja, das Ziel ist ${dst.model} mit der Seriennummer ${dst.serial || '(unbekannt)'}.`)),
      nav(true, 'Klonen starten', () => { if (!confirm.checked) { toast('Bitte das Ziel bestätigen', true); return; } startJob({tool: 'clone', clone: req()}); }));
  })();
  return frame('Platte klonen', box);
};

// ---------- partition editor ----------
views.parts = (a) => {
  const st = a.st || (a.st = {disk: null, sel: null, selFree: null, ops: [], layout: null, mins: {}});
  const box = h('div', {class: 'main', style: 'gap:12px'});
  (async () => {
    let disks;
    try { disks = (await api('disks' + (st.layout ? '' : '?fresh=1'))).filter((d) => !d.stick); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    if (st.disk == null && disks.length) st.disk = disks[0].number;
    const d = disks.find((x) => x.number === st.disk);
    if (!d) { put(box, h('div', {class: 'mute'}, 'Keine Platte gefunden')); return; }
    if (!st.layout) {
      st.layout = d.partitions.map((p) => ({...p}));
      api('minsize?disk=' + d.number).then((m) => { st.mins = m; }).catch(() => {});
    }
    const view = {...d, partitions: st.layout};
    const p = st.layout.find((x) => x.number === st.sel);
    const addOp = (op, apply) => { st.ops.push(op); apply(); st.sel = null; st.selFree = null; render(); };
    const gbIn = (v) => { const i = h('input', {type: 'number', step: '0.1', style: 'width:150px', value: (v / GB).toFixed(1)}); return i; };
    const toBytes = (i) => Math.round(Number(i.value) * GB / MiB) * MiB;
    const resizeDlg = () => {
      const sorted = [...st.layout].sort((x, y) => x.offset_bytes - y.offset_bytes);
      const idx = sorted.indexOf(p);
      const lo = idx > 0 ? sorted[idx - 1].offset_bytes + sorted[idx - 1].size_bytes : MiB;
      const hi = idx < sorted.length - 1 ? sorted[idx + 1].offset_bytes : Math.floor((d.size_bytes - 2 * MiB) / MiB) * MiB;
      const before = gbIn(p.offset_bytes - lo), size = gbIn(p.size_bytes);
      const min = p.isNew ? MiB : (st.mins[p.number] || p.size_bytes);
      const canResize = p.fs === 'ntfs' || p.isNew;
      modal(h('h2', {}, partName(p) + ': verschieben und Größe ändern'),
        h('div', {class: 'soft small'}, `Platz zwischen den Nachbarn: ${gb(hi - lo)}. ` + (canResize ? `Kleinste mögliche Größe: ${gb(min)}.` : 'Bei diesem Dateisystem geht nur Verschieben.')),
        h('div', {class: 'grid2'}, h('div', {}, h('div', {class: 'small mute'}, 'Freier Platz davor (GB)'), before), h('div', {}, h('div', {class: 'small mute'}, 'Größe (GB)'), canResize ? size : h('div', {class: 'v'}, gb(p.size_bytes)))),
        h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
          h('button', {class: 'btn pri', onclick: () => {
            const off = lo + toBytes(before), sz = canResize ? toBytes(size) : p.size_bytes;
            if (off < lo || off + sz > hi) { toast('Passt nicht zwischen die Nachbarn', true); return; }
            if (sz < min) { toast('Kleiner als ' + gb(min) + ' geht nicht', true); return; }
            closeModal();
            if (p.isNew) { p.opRef.offset_bytes = off; p.opRef.size_bytes = sz; p.offset_bytes = off; p.size_bytes = sz; st.sel = null; render(); return; }
            addOp({op: 'resize', partition: p.number, offset_bytes: off, size_bytes: sz}, () => { p.offset_bytes = off; p.size_bytes = sz; p.pending = true; });
          }}, 'Übernehmen')));
    };
    const fsDlg = (title, onok, withSize) => {
      const fs = h('select', {}, h('option', {value: 'ntfs'}, 'NTFS (Windows)'), h('option', {value: 'exfat'}, 'exFAT (USB, Austausch)'), h('option', {value: 'fat32'}, 'FAT32 (Startpartition, klein)'));
      const label = h('input', {placeholder: 'Bezeichnung', style: 'width:100%'});
      const size = withSize ? gbIn(withSize) : null;
      modal(h('h2', {}, title), withSize ? h('div', {}, h('div', {class: 'small mute'}, `Größe (GB, höchstens ${gb(withSize)})`), size) : null,
        h('div', {class: 'small mute'}, 'Dateisystem'), fs, h('div', {class: 'small mute'}, 'Bezeichnung'), label,
        h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
          h('button', {class: 'btn pri', onclick: () => { closeModal(); onok(fs.value, label.value.trim(), size ? Math.min(toBytes(size), withSize) : 0); }}, 'Übernehmen')));
    };
    let nextNew = 900;
    put(box,
      h('div', {class: 'row'}, ...disks.map((x) => h('button', {class: 'btn' + (x.number === st.disk ? ' pri' : ''), onclick: () => {
        if (st.ops.length && x.number !== st.disk) { toast('Erst die ausstehenden Änderungen ausführen oder verwerfen', true); return; }
        st.disk = x.number; st.layout = null; st.sel = null; render();
      }}, `Platte ${x.number} · ${x.model}`))),
      h('div', {class: 'card'}, h('div', {class: 'row between'}, h('div', {}, h('strong', {style: 'font-size:18px'}, diskTitle(d)), h('div', {class: 'mute small'}, diskSub(d))),
        st.ops.length ? h('span', {class: 'chip off'}, st.ops.length + ' Änderung(en) ausstehend') : null),
        diskBar(view, (x) => x.number === st.sel, (x) => { st.sel = x.number; st.selFree = null; render(); }, (f) => { st.selFree = f; st.sel = null; render(); }, (f) => st.selFree && f.offset === st.selFree.offset),
        h('div', {class: 'mute small'}, 'Partition oder freien Bereich anklicken.')),
      p ? h('div', {class: 'card'}, h('strong', {}, `${partName(p)} · ${gb(p.size_bytes)} · ${p.fs || '–'}`),
        h('div', {class: 'row'},
          h('button', {class: 'btn', onclick: resizeDlg}, 'Verschieben / Größe ändern'),
          p.isNew ? null : h('button', {class: 'btn', onclick: () => fsDlg('Formatieren: ' + partName(p), (fs, label) => addOp({op: 'format', partition: p.number, fs, label}, () => { p.fs = fs; p.label = label; p.pending = true; }))}, 'Formatieren'),
          p.isNew || !['ntfs', 'fat32', 'exfat'].includes(p.fs) ? null : h('button', {class: 'btn', onclick: () => {
            const i = h('input', {value: p.label || '', style: 'width:100%'});
            modal(h('h2', {}, 'Umbenennen'), i, h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
              h('button', {class: 'btn pri', onclick: () => { closeModal(); addOp({op: 'label', partition: p.number, label: i.value.trim()}, () => { p.label = i.value.trim(); p.pending = true; }); }}, 'Übernehmen')));
          }}, 'Umbenennen'),
          p.isNew ? null : h('button', {class: 'btn danger', onclick: () => addOp({op: 'delete', partition: p.number}, () => { st.layout = st.layout.filter((x) => x !== p); })}, 'Löschen'))) : null,
      st.selFree ? h('div', {class: 'card'}, h('strong', {}, `Freier Bereich · ${gb(st.selFree.size)}`),
        h('div', {class: 'row'}, h('button', {class: 'btn pri', onclick: () => fsDlg('Neue Partition', (fs, label, size) => {
          const f = st.selFree;
          const op = {op: 'create', offset_bytes: f.offset, size_bytes: size, fs, label};
          addOp(op, () => { st.layout.push({number: ++nextNew + st.ops.length * 10, offset_bytes: f.offset, size_bytes: size, fs, label, kind: 'data', isNew: true, pending: true, opRef: op}); });
        }, st.selFree.size)}, 'Neue Partition anlegen'))) : null,
      st.ops.length ? h('div', {class: 'card scroll', style: 'max-height:150px'}, h('strong', {}, 'Ausstehend'), ...st.ops.map((o, i) => h('div', {class: 'soft small'}, `${i + 1}. ` +
        ({resize: `Partition ${o.partition}: Start ${gb(o.offset_bytes)}, Größe ${gb(o.size_bytes)}`, delete: `Partition ${o.partition} löschen`, create: `Neue Partition ${gb(o.size_bytes)} ${o.fs.toUpperCase()} „${o.label}“`, format: `Partition ${o.partition} formatieren (${o.fs.toUpperCase()})`, label: `Partition ${o.partition} umbenennen in „${o.label}“`})[o.op]))) : null,
      h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'},
        h('button', {class: 'btn', disabled: !st.ops.length, onclick: () => { st.ops = []; st.layout = null; st.sel = null; st.selFree = null; render(); }}, 'Alles verwerfen'),
        h('button', {class: 'btn pri', disabled: !st.ops.length, onclick: async () => {
          const r = {disk: d.number, serial: d.serial, ops: st.ops};
          const c = await api('partitions/check', r).catch((e) => ({ok: false, error: e.message}));
          if (!c.ok) { toast(c.error, true); return; }
          const ok = await confirmDlg('Änderungen ausführen?', h('div', {}, ...c.summary.map((x) => h('div', {}, '• ' + x)), ...c.warnings.map((w) => h('div', {class: 'warn', style: 'margin-top:8px'}, w)),
            h('div', {class: 'mute small', style: 'margin-top:8px'}, `${diskTitle(d)} · SN ${d.serial || 'unbekannt'}. Die alte Partitionstabelle wird gesichert.`)), 'Ausführen', c.warnings.length > 0);
          if (!ok) return;
          const ops = st.ops; st.ops = []; st.layout = null;
          startJob({tool: 'partitions', parts: {...r, ops}});
        }}, 'Prüfen und ausführen')));
  })();
  return frame('Partitionen bearbeiten', box, 'Änderungen werden erst mit „Prüfen und ausführen“ geschrieben · Esc = zurück');
};

function eraseReport(r) {
  const rows = [['Platte', r.model], ['Seriennummer', r.serial || 'unbekannt'], ['Größe', gb(r.size_bytes)], ['Verfahren', r.method_text || r.method],
    ['Beginn', dt(r.started_at)], ['Ende', dt(r.finished_at)], ['Durchgeführt von', r.operator || '–'],
    ['Prüfung', r.verified_ok ? `Stichprobe von ${r.verified_samples} Stellen: keine Daten mehr` : 'nicht bestanden']];
  const html = '<!doctype html><meta charset="utf-8"><title>Löschprotokoll</title><body style="font-family:sans-serif;max-width:720px;margin:40px auto">' +
    '<h1>Löschprotokoll</h1><p>IT DOCS Restore-Stick</p><table cellpadding="6" border="1" style="border-collapse:collapse">' +
    rows.map(([k, v]) => `<tr><th align="left">${k}</th><td>${String(v).replace(/[<&]/g, (c) => ({'<': '&lt;', '&': '&amp;'})[c])}</td></tr>`).join('') + '</table>' +
    (r.note ? `<p>Hinweis: ${r.note}</p>` : '') + '</body>';
  return h('div', {class: 'card'}, h('strong', {style: 'font-size:18px'}, 'Löschprotokoll'),
    h('div', {class: 'grid2 small'}, ...rows.map(([k, v]) => h('div', {}, h('span', {class: 'mute'}, k + ': '), String(v)))),
    h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: async () => {
      const vols = (await api('fs/volumes')).filter((v) => !v.locked && !v.windows);
      if (!vols.length) { toast('Bitte einen USB-Stick einstecken', true); return; }
      modal(h('h2', {}, 'Protokoll speichern auf …'), h('div', {class: 'list'}, ...vols.map((v) => h('button', {class: 'item', onclick: async () => {
        closeModal();
        const name = `Loeschprotokoll ${(r.serial || 'Platte').replace(/[^A-Za-z0-9_-]/g, '')} ${new Date().toISOString().slice(0, 10)}.html`;
        try { await api('fs/savefile', {Vol: v.id, Name: name, Text: html}); toast('Gespeichert: ' + name); } catch (e) { toast(e.message, true); }
      }}, h('div', {}, h('strong', {}, v.name), h('div', {class: 'mute small'}, v.disk))))), h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen')));
    }}, 'Protokoll auf USB-Stick speichern')));
}

// ---------- explorer ----------
views.files = (a) => {
  const vols = h('div', {class: 'tree', style: 'width:270px'}, h('div', {class: 'mute small', style: 'padding:8px'}, 'Laufwerke werden gelesen …'));
  const list = h('div', {class: 'table grow'});
  const side = h('div', {class: 'editor', style: 'width:400px'}, h('div', {class: 'mute small'}, 'Datei wählen, um sie anzusehen. Textdateien lassen sich bearbeiten.'));
  const crumbs = h('div', {class: 'row small soft ell', style: 'gap:6px;flex:1'});
  const tools = h('div', {class: 'row'});
  const st = a.st || (a.st = {vol: null, path: '', sel: [], vols: []});
  const load = async () => {
    try {
      st.vols = await api('fs/volumes');
      vols.replaceChildren(...st.vols.map((v) => h('div', {class: 'node' + (st.vol === v.id ? ' sel' : ''), title: v.disk, onclick: () => openVol(v)},
        (v.locked ? '🔒 ' : '💽 ') + v.name, h('div', {class: 'tiny mute', style: 'padding-left:22px'}, v.disk + ' · ' + gb(v.size_bytes)))));
      if (!st.vol) { const w = st.vols.find((v) => v.windows) || st.vols.find((v) => !v.locked && !v.stick); if (w) return openVol(w); }
      if (st.vol) listPath();
    } catch (e) { vols.replaceChildren(h('div', {class: 'badt', style: 'padding:8px'}, e.message)); }
  };
  const openVol = (v) => {
    if (v.locked) return unlockDlg(v, load);
    st.vol = v.id; st.path = ''; st.sel = []; load();
  };
  const listPath = async () => {
    const parts = st.path.split('/').filter(Boolean);
    const v = st.vols.find((x) => x.id === st.vol) || {name: st.vol};
    crumbs.replaceChildren(h('span', {style: 'cursor:pointer', onclick: () => { st.path = ''; listPath(); }}, v.name),
      ...parts.flatMap((p, i) => [h('span', {}, '›'), h('span', {style: 'cursor:pointer;' + (i === parts.length - 1 ? 'color:#fff;font-weight:700' : ''), onclick: () => { st.path = parts.slice(0, i + 1).join('/'); listPath(); }}, p)]));
    let ents;
    try { ents = await api(`fs/list?vol=${encodeURIComponent(st.vol)}&path=${encodeURIComponent(st.path)}`); } catch (e) { list.replaceChildren(h('div', {class: 'badt', style: 'padding:12px'}, e.message)); return; }
    const cols = 'grid-template-columns:28px 2.2fr .8fr 1.3fr';
    const rows = [];
    const updSel = () => { for (const [rel, row] of rows) row.classList.toggle('sel', st.sel.includes(rel)); drawTools(); };
    list.replaceChildren(h('div', {class: 'tr head', style: cols}, h('span'), h('span', {}, 'NAME'), h('span', {}, 'GRÖSSE'), h('span', {}, 'GEÄNDERT')),
      parts.length ? h('div', {class: 'tr', style: cols, onclick: () => { st.path = parts.slice(0, -1).join('/'); st.sel = []; listPath(); }}, h('span', {}, '↰'), h('span', {class: 'mute'}, '.. (eine Ebene höher)'), h('span'), h('span')) : null,
      ...ents.filter((e) => !e.hidden).map((e) => {
        const rel = (st.path ? st.path + '/' : '') + e.name;
        const row = h('div', {class: 'tr' + (st.sel.includes(rel) ? ' sel' : ''), style: cols,
          onclick: (ev) => {
            if (ev.ctrlKey) { st.sel = st.sel.includes(rel) ? st.sel.filter((x) => x !== rel) : [...st.sel, rel]; } else { st.sel = [rel]; }
            updSel(); if (!e.dir && !ev.ctrlKey) preview(rel, e);
          },
          ondblclick: () => { if (e.dir) { st.path = rel; st.sel = []; listPath(); } }},
        h('span', {}, e.dir ? '📁' : '📄'), h('span', {class: 'ell'}, e.name), h('span', {class: 'mute'}, e.dir ? '' : gb(e.size_bytes)), h('span', {class: 'mute'}, dt(e.modified_at)));
        rows.push([rel, row]);
        return row;
      }));
    drawTools();
  };
  const drawTools = () => {
    tools.replaceChildren(
      h('button', {class: 'btn', disabled: !st.sel.length, onclick: () => copyDlg(st)}, 'Kopieren nach …'),
      h('button', {class: 'btn', onclick: () => nameDlg('Neuer Ordner', '', async (n, drop) => api('fs/change', {op: 'mkdir', vol: st.vol, path: st.path || '/', arg: n, drop_hiber: drop}))}, 'Neuer Ordner'),
      h('button', {class: 'btn', disabled: st.sel.length !== 1, onclick: () => nameDlg('Umbenennen', st.sel[0].split('/').pop(), async (n, drop) => api('fs/change', {op: 'rename', vol: st.vol, path: st.sel[0], arg: n, drop_hiber: drop}))}, 'Umbenennen'),
      h('button', {class: 'btn', disabled: st.sel.length !== 1, onclick: async () => {
        if (!await confirmDlg('Löschen?', `„${st.sel[0].split('/').pop()}“ wird in den Ordner „IT DOCS Wartung“ verschoben und lässt sich von dort zurückholen.`, 'Löschen', true)) return;
        try { await withHiber((drop) => api('fs/change', {op: 'delete', vol: st.vol, path: st.sel[0], drop_hiber: drop})); st.sel = []; listPath(); toast('Verschoben nach „IT DOCS Wartung“'); } catch (e) { toast(e.message, true); }
      }}, 'Löschen'));
  };
  const nameDlg = (title, val, fn) => {
    const inp = h('input', {value: val, style: 'width:100%'});
    modal(h('h2', {}, title), inp, h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
      h('button', {class: 'btn pri', onclick: async () => { closeModal(); try { await withHiber((drop) => fn(inp.value.trim(), drop)); listPath(); } catch (e) { toast(e.message, true); } }}, 'OK')));
    setTimeout(() => inp.focus(), 50);
  };
  const preview = async (rel, e) => {
    if (e.size_bytes > 5 << 20) { side.replaceChildren(h('strong', {}, e.name), h('div', {class: 'mute small'}, gb(e.size_bytes) + ' · zu groß für die Vorschau. Mit „Kopieren nach …“ auf einen USB-Stick holen.')); return; }
    let r;
    try { r = await api(`fs/read?vol=${encodeURIComponent(st.vol)}&path=${encodeURIComponent(rel)}`); } catch (er) { side.replaceChildren(h('strong', {}, e.name), h('div', {class: 'mute small'}, er.message)); return; }
    const binary = /[\u0000-\u0008\u000E-\u001F]/.test(r.text.slice(0, 4000));
    if (binary) { side.replaceChildren(h('strong', {}, e.name), h('div', {class: 'mute small'}, gb(e.size_bytes) + ' · keine Textdatei')); return; }
    const ta = h('textarea', {spellcheck: 'false'}); ta.value = r.text;
    const state = h('span', {class: 'tiny warn'});
    ta.addEventListener('input', () => { state.textContent = 'geändert'; });
    side.replaceChildren(h('div', {class: 'row between'}, h('strong', {class: 'ell'}, e.name), state), ta,
      h('div', {class: 'row', style: 'justify-content:flex-end'},
        h('button', {class: 'btn', onclick: () => preview(rel, e)}, 'Verwerfen'),
        h('button', {class: 'btn pri', onclick: async () => {
          try { await withHiber((drop) => api('fs/write', {vol: st.vol, path: rel, text: ta.value, encoding: r.encoding, drop_hiber: drop})); state.textContent = 'gespeichert, Original gesichert'; state.className = 'tiny ok'; } catch (er) { toast(er.message, true); }
        }}, 'Speichern')));
  };
  setTimeout(load, 10);
  return frame('Dateien', [h('div', {class: 'row'}, crumbs, tools), h('div', {class: 'row', style: 'flex:1;min-height:0;align-items:stretch'}, vols, list, side)],
    'Doppelklick öffnet Ordner · Strg+Klick wählt mehrere · vor jeder Änderung wird das Original in „IT DOCS Wartung“ gesichert');
};
function unlockDlg(v, done) {
  const inp = h('input', {placeholder: '000000-000000-000000-000000-000000-000000-000000-000000', style: 'width:100%', class: 'code'});
  modal(h('h2', {}, 'BitLocker entsperren'), h('div', {class: 'soft'}, `„${v.name}“ ist mit BitLocker verschlüsselt. Bitte den Wiederherstellungsschlüssel eingeben (48 Ziffern). Er steht im Microsoft-Konto des Benutzers, im Active Directory oder in der Dokumentation des Kunden.`), inp,
    h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
      h('button', {class: 'btn pri', onclick: async () => { try { await api('fs/unlock', {Vol: v.id, Key: inp.value}); closeModal(); toast('Entsperrt (nur lesen)'); done(); } catch (e) { toast(e.message, true); } }}, 'Entsperren')));
  setTimeout(() => inp.focus(), 50);
}
function copyDlg(st) {
  const targets = st.vols.filter((v) => v.id !== st.vol && !v.locked);
  let sel = targets.find((v) => v.disk && /USB/i.test(v.disk)) || targets[0];
  const folder = h('input', {value: 'Kopie ' + new Date().toLocaleDateString('de-DE'), style: 'width:100%'});
  const list = h('div', {class: 'list', style: 'max-height:300px'});
  const draw = () => list.replaceChildren(...targets.map((v) => h('button', {class: 'item' + (v === sel ? ' sel' : ''), onclick: () => { sel = v; draw(); }},
    h('div', {class: 'grow'}, h('strong', {}, v.name), h('div', {class: 'mute small'}, v.disk)), h('span', {class: 'mute small'}, gb(v.size_bytes - v.used_bytes) + ' frei'))));
  draw();
  modal(h('h2', {}, st.sel.length + ' Einträge kopieren nach …'), targets.length ? list : h('div', {class: 'warn'}, 'Kein anderes Laufwerk gefunden. Bitte eine USB-Platte einstecken.'),
    h('label', {class: 'small mute'}, 'In den Ordner'), folder,
    h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
      h('button', {class: 'btn pri', disabled: !targets.length, onclick: async () => {
        closeModal();
        try {
          await withHiber(async (drop) => { await api('fs/change', {op: 'mkdir', vol: sel.id, path: '/', arg: folder.value.trim(), drop_hiber: drop}).catch(() => {}); });
          const j = await api('jobs', {tool: 'copy', vol: st.vol, paths: st.sel, target_vol: sel.id, target_path: '/' + folder.value.trim()});
          go('job', {id: j.job_id});
        } catch (e) { toast(e.message, true); }
      }}, 'Kopieren')));
}

// ---------- registry ----------
const regTypeNames = {REG_SZ: 'Text', REG_EXPAND_SZ: 'Text (erweiterbar)', REG_MULTI_SZ: 'Mehrere Texte', REG_DWORD: 'Zahl (32 Bit)', REG_QWORD: 'Zahl (64 Bit)', REG_BINARY: 'Binär', REG_NONE: 'leer'};
views.registry = (a) => {
  const st = a.st || (a.st = {vol: null, hive: null, path: '', open: {}, sel: null});
  const tree = h('div', {class: 'tree', style: 'width:320px'});
  const vals = h('div', {class: 'table grow'});
  const crumbs = h('div', {class: 'row small soft ell', style: 'gap:6px;flex:1'});
  const head = h('div', {class: 'row'});
  const init = async () => {
    try {
      const vs = (await api('fs/volumes')).filter((v) => v.windows);
      if (!vs.length) { tree.replaceChildren(h('div', {class: 'mute', style: 'padding:10px'}, 'Kein Windows gefunden. Ist die Platte mit BitLocker verschlüsselt, zuerst unter „Dateien“ entsperren.')); return; }
      if (!st.vol) st.vol = vs[0].id;
      head.replaceChildren(vs.length > 1 ? h('select', {onchange: (e) => { st.vol = e.target.value; st.hive = null; st.open = {}; init(); }}, ...vs.map((v) => h('option', {value: v.id, selected: v.id === st.vol}, v.name))) : h('span', {class: 'mute small'}, vs[0].name));
      const hv = await api('reg/hives?vol=' + encodeURIComponent(st.vol));
      st.hives = hv;
      if (!st.hive) { st.hive = hv[0].id; st.path = ''; }
      drawTree();
      showKey();
    } catch (e) { tree.replaceChildren(h('div', {class: 'badt', style: 'padding:10px'}, e.message)); }
  };
  const node = (hive, path, name, depth) => {
    const key = hive + '|' + path;
    const isSel = st.hive === hive && st.path === path;
    const el = h('div', {}, h('div', {class: 'node' + (isSel ? ' sel' : ''), style: `padding-left:${8 + depth * 16}px`, onclick: async () => {
      st.hive = hive; st.path = path;
      if (st.open[key]) delete st.open[key]; else st.open[key] = true;
      drawTree(); showKey();
    }}, (st.open[key] ? '▾ ' : '▸ ') + name));
    if (st.open[key]) {
      const kids = h('div', {}, h('div', {class: 'tiny mute', style: `padding-left:${28 + depth * 16}px`}, '…'));
      el.appendChild(kids);
      api(`reg/key?vol=${encodeURIComponent(st.vol)}&hive=${encodeURIComponent(hive)}&path=${encodeURIComponent(path)}`).then((r) => {
        kids.replaceChildren(...r.keys.map((k) => node(hive, path ? path + '/' + k : k, k, depth + 1)));
      }).catch((e) => kids.replaceChildren(h('div', {class: 'tiny badt', style: `padding-left:${28 + depth * 16}px`}, e.message)));
    }
    return el;
  };
  const drawTree = () => { const sc = tree.scrollTop; tree.replaceChildren(...(st.hives || []).map((hv) => node(hv.id, '', hv.name, 0))); tree.scrollTop = sc; };
  const showKey = async () => {
    crumbs.replaceChildren(h('strong', {style: 'color:#fff'}, st.hive), ...st.path.split('/').filter(Boolean).flatMap((p) => [h('span', {}, '›'), h('span', {}, p)]));
    const cols = 'grid-template-columns:1.2fr .9fr 1.8fr';
    let r;
    try { r = await api(`reg/key?vol=${encodeURIComponent(st.vol)}&hive=${encodeURIComponent(st.hive)}&path=${encodeURIComponent(st.path)}`); } catch (e) { vals.replaceChildren(h('div', {class: 'badt', style: 'padding:12px'}, e.message)); return; }
    vals.replaceChildren(h('div', {class: 'tr head', style: cols}, h('span', {}, 'NAME'), h('span', {}, 'TYP'), h('span', {}, 'WERT')),
      ...r.values.map((v) => h('div', {class: 'tr', style: cols, onclick: () => editDlg(v)}, h('span', {class: 'ell'}, v.name), h('span', {class: 'mute'}, regTypeNames[v.type] || v.type), h('span', {class: 'code tiny ell'}, v.display))),
      r.values.length ? null : h('div', {class: 'mute', style: 'padding:12px'}, 'Keine Werte in diesem Schlüssel'));
  };
  const editDlg = (v) => {
    const ro = (st.hives.find((x) => x.id === st.hive) || {}).read_only;
    const isNew = !v;
    v = v || {name: '', type: 'REG_SZ', edit: ''};
    if (!isNew && !['REG_SZ', 'REG_EXPAND_SZ', 'REG_MULTI_SZ', 'REG_DWORD', 'REG_QWORD'].includes(v.type)) { toast('Dieser Typ lässt sich nur ansehen'); return; }
    const name = h('input', {value: v.name, style: 'width:100%', disabled: !isNew});
    const type = h('select', {disabled: !isNew}, ...['REG_SZ', 'REG_EXPAND_SZ', 'REG_MULTI_SZ', 'REG_DWORD', 'REG_QWORD'].map((t) => h('option', {value: t, selected: t === v.type}, regTypeNames[t])));
    const val = v.type === 'REG_MULTI_SZ' ? h('textarea', {rows: 5, style: 'width:100%'}) : h('input', {style: 'width:100%'});
    val.value = v.edit || '';
    const hint = h('div', {class: 'mute small'}, st.hive === 'SYSTEM' && /Services\//.test(st.path) && v.name === 'Start' ? 'Start: 0 = beim Systemstart laden (Boot) · 1 = System · 2 = automatisch · 3 = bei Bedarf · 4 = aus' : 'Zahlen dezimal oder als 0x… eingeben.');
    const save = async (typ) => {
      closeModal();
      try { await withHiber((drop) => api('reg/set', {vol: st.vol, hive: st.hive, path: st.path, name: name.value, type: typ, value: val.value, drop_hiber: drop})); toast(typ === 'delete' ? 'Wert gelöscht' : 'Gespeichert. Die Registry wurde vorher gesichert.'); showKey(); } catch (e) { toast(e.message, true); }
    };
    modal(h('h2', {}, isNew ? 'Wert hinzufügen' : v.name + ' bearbeiten'), h('div', {class: 'mute small'}, st.hive + '\\' + st.path.replaceAll('/', '\\')),
      h('label', {class: 'small mute'}, 'Name'), name, h('label', {class: 'small mute'}, 'Typ'), type, h('label', {class: 'small mute'}, 'Wert'), val, hint,
      h('div', {class: 'row', style: 'justify-content:flex-end'},
        !isNew && !ro ? h('button', {class: 'btn danger', onclick: async () => { if (await confirmDlg('Wert löschen?', `„${v.name}“ wird gelöscht. Die Registry wird vorher gesichert.`, 'Löschen', true)) save('delete'); }}, 'Löschen') : null,
        h('span', {class: 'grow'}),
        h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
        ro ? null : h('button', {class: 'btn pri', onclick: () => save(isNew ? type.value : v.type)}, 'Speichern')));
  };
  setTimeout(init, 10);
  return frame('Registry', [h('div', {class: 'row'}, crumbs, head, h('button', {class: 'btn', onclick: () => editDlg(null)}, 'Wert hinzufügen')),
    h('div', {class: 'row', style: 'flex:1;min-height:0;align-items:stretch'}, tree, vals)], 'Vor der ersten Änderung wird die Registry-Datei in „IT DOCS Wartung“ gesichert · Esc = zurück');
};

// ---------- start ----------
fit();
render();
poll();
setInterval(poll, 3000);
