'use strict';
// Accounts and passwords (K1-K3) and Windows setup (W1). Uses app.js helpers.

const accActionText = {
  clear_password: ['Passwort leeren', 'Anmeldung danach ohne Passwort. In Windows sofort ein neues setzen.'],
  unlock: ['Entsperren', 'Hebt die Sperre nach falschen Anmeldungen auf.'],
  enable: ['Aktivieren', 'Schaltet das Konto wieder ein.'],
  add_admin: ['Zu Administratoren hinzufügen', 'Das Konto bekommt Administratorrechte.'],
  enable_admin: ['Eingebauten Administrator aktivieren', 'Aktivieren und Passwort leeren, in einem Schritt.'],
};
const lossText = 'Mit Windows verschlüsselte Daten dieses Kontos: im Browser gespeicherte Passwörter, gespeicherte WLAN- und Netzlaufwerk-Kennwörter, mit EFS verschlüsselte Dateien. Die Windows-Hello-PIN muss neu eingerichtet werden. Dateien und Programme bleiben.';

function accState(a) {
  if (a.locked) return h('span', {class: 'chip badc', style: 'padding:3px 10px;font-size:12px'}, 'gesperrt');
  if (a.disabled) return h('span', {class: 'chip', style: 'padding:3px 10px;font-size:12px;background:#262A33;color:#9AA0AC'}, 'deaktiviert');
  return h('span', {class: 'chip on', style: 'padding:3px 10px;font-size:12px'}, 'aktiv');
}
const accKind = {local: 'lokal', builtin: 'eingebaut', microsoft: 'Microsoft-Konto'};

views.accounts = (a) => {
  const st = a.st || (a.st = {win: null, rid: null});
  const box = h('div', {class: 'main', style: 'gap:14px'});
  (async () => {
    let wins;
    try { wins = await api('windows'); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    if (!wins.length) { put(box, h('div', {class: 'card'}, h('strong', {}, 'Kein Windows gefunden'))); return; }
    if (!st.win) st.win = wins[0].vol;
    const w = wins.find((x) => x.vol === st.win) || wins[0];
    let accs;
    try { accs = (await api('accounts?vol=' + encodeURIComponent(w.vol))).accounts; } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    if (st.rid == null || !accs.find((x) => x.rid === st.rid)) st.rid = (accs.find((x) => x.locked) || accs.find((x) => x.kind !== 'builtin') || accs[0] || {}).rid;
    const sel = accs.find((x) => x.rid === st.rid);
    const run = async (action) => {
      const [title] = accActionText[action];
      const loses = action === 'clear_password' || action === 'enable_admin';
      const ok = await confirmDlg(`${title}: „${sel.name}“?`,
        (action === 'clear_password' ? `Danach meldet sich ${sel.full_name || sel.name} ohne Passwort an. Bitte gleich in Windows ein neues setzen: Strg+Alt+Entf → „Kennwort ändern“.${sel.locked ? ' Die Sperre wird dabei mit aufgehoben.' : ''}` :
          action === 'enable_admin' ? 'Der eingebaute Administrator wird aktiviert, sein Passwort geleert. Damit anmelden, Daten sichern oder ein neues lokales Konto anlegen, danach wieder deaktivieren.' : accActionText[action][1]) +
        (loses ? '\n\nWas dabei verloren geht: ' + lossText : '') + '\n\nDie Kontodatei (SAM) wird vorher in „IT DOCS Wartung“ gesichert.', title, loses);
      if (!ok) return;
      try {
        const r = await withHiber((drop) => api('accounts/change', {vol: w.vol, rid: sel.rid, action, drop_hiber: drop}));
        toast(r.done); render();
      } catch (e) { if (e.message !== 'Abgebrochen') toast(e.message, true); }
    };
    const cols = 'grid-template-columns:1.5fr 1.1fr 1fr .6fr 1.1fr';
    const detail = !sel ? h('div', {class: 'card'}, 'Keine Konten') : h('div', {class: 'card', style: 'gap:10px;overflow:auto'},
      h('div', {class: 'row between'}, h('strong', {style: 'font-size:19px'}, sel.name), accState(sel)),
      h('span', {class: 'soft small'}, [sel.full_name, accKind[sel.kind], sel.admin ? 'Administrator' : null, sel.kind === 'microsoft' ? null : (sel.password_set ? 'Passwort gesetzt' : 'ohne Passwort'),
        sel.failed_logons ? sel.failed_logons + ' falsche Anmeldungen' : null].filter(Boolean).join(' · ')),
      sel.kind === 'microsoft' ? h('div', {class: 'card', style: 'background:#16232A;border:1px solid #2B5D73;color:#BFE3F2;font-size:14px;padding:12px 14px'},
        h('strong', {}, 'Microsoft-Konto'), h('div', {}, `Das Passwort von ${sel.microsoft_account} liegt bei Microsoft (account.live.com/password/reset). Trotzdem an den Rechner: den eingebauten Administrator aktivieren und damit anmelden.`)) : null,
      ...Object.keys(accActionText).filter((k) => k !== 'enable_admin' || sel.rid === 500).map((k) => {
        const on = sel.actions.includes(k);
        return h('div', {class: 'item', style: `justify-content:space-between;cursor:default;${on ? '' : 'opacity:.45'}`},
          h('div', {}, h('strong', {}, accActionText[k][0]), h('div', {class: 'mute small'}, on ? accActionText[k][1] : 'passt gerade nicht zu diesem Konto')),
          h('button', {class: 'btn' + (k === 'clear_password' || k === 'enable_admin' ? ' pri' : ''), disabled: !on, onclick: () => run(k)}, 'Ausführen'));
      }),
      sel.kind === 'microsoft' && accs.find((x) => x.rid === 500 && x.actions.includes('enable_admin')) ?
        h('button', {class: 'btn pri', onclick: () => { st.rid = 500; render(); }}, 'Zum eingebauten Administrator') : null);
    put(box,
      h('div', {class: 'row between'}, h('div', {class: 'row'}, h('span', {class: 'mute'}, 'Windows'),
        ...wins.map((x) => h('button', {class: 'btn' + (x.vol === w.vol ? ' pri' : ''), onclick: () => { st.win = x.vol; st.rid = null; render(); }}, `${x.name} · Platte ${x.disk}`))),
      h('span', {class: 'mute small'}, 'Vor jeder Änderung wird die Kontodatei (SAM) gesichert')),
      h('div', {class: 'row', style: 'flex:1;min-height:0;align-items:stretch'},
        h('div', {class: 'table grow'}, h('div', {class: 'tr head', style: cols}, h('span', {}, 'KONTO'), h('span', {}, 'ART'), h('span', {}, 'ZUSTAND'), h('span', {}, 'ADMIN'), h('span', {}, 'LETZTE ANMELDUNG')),
          ...accs.map((x) => h('div', {class: 'tr' + (x.rid === st.rid ? ' sel' : ''), style: cols, onclick: () => { st.rid = x.rid; render(); }},
            h('div', {}, h('strong', {}, x.name), h('div', {class: 'mute small'}, x.kind === 'microsoft' ? x.microsoft_account : (x.full_name || (x.kind === 'builtin' ? 'eingebautes Konto' : '')))),
            h('span', {}, accKind[x.kind]), h('span', {}, accState(x)), h('span', {}, x.admin ? 'ja' : 'nein'), h('span', {class: 'mute'}, x.last_logon ? dt(x.last_logon) : 'nie'))),
          h('div', {class: 'mute small', style: 'padding:12px'}, 'Nur lokale Konten dieses Windows. Domänen-Konten verwaltet der Server des Kunden.')),
        h('div', {style: 'width:420px;display:flex'}, detail)));
  })();
  return frame('Konten und Passwörter', box, 'Passwörter werden nur geleert, nicht gesetzt · Esc = zurück');
};

views.winsetup = (a) => {
  const st = a.st || (a.st = {id: null});
  const box = h('div', {class: 'main', style: 'gap:14px'});
  (async () => {
    let r;
    try { r = await api('winsetup'); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    if (!r.versions.length) {
      put(box, h('div', {class: 'card'}, h('strong', {style: 'font-size:18px'}, 'Auf diesem Stick sind keine Windows-Setups'),
        h('span', {class: 'soft'}, 'Sie kommen beim Schreiben eines Techniker-Sticks mit drauf, wenn am schreibenden PC die ISOs im Ordner „C:\\ProgramData\\IT DOCS\\Stick-Windows“ liegen. Dann den Stick neu schreiben.')),
        h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'}, h('button', {class: 'btn', onclick: back}, 'Zurück')));
      return;
    }
    if (!st.id) st.id = r.versions[0].id;
    const v = r.versions.find((x) => x.id === st.id) || r.versions[0];
    const start = async () => {
      if (!await confirmDlg(`Neu starten ins Setup von ${v.title}?`, 'Der Rechner startet jetzt neu, einmalig direkt in das Windows-Setup vom Stick. Danach startet der Stick wieder hier in die Werkzeuge.', 'Neu starten', false)) return;
      try { await api('winsetup/start', {id: v.id}); toast('Neustart ins Windows-Setup …'); } catch (e) { toast(e.message, true); }
    };
    put(box, h('div', {class: 'row', style: 'flex:1;min-height:0;align-items:stretch'},
      h('div', {class: 'grow', style: 'display:flex;flex-direction:column;gap:12px'}, h('span', {class: 'soft', style: 'font-size:18px'}, 'Welches Windows installieren?'),
        ...r.versions.map((x) => h('button', {class: 'item' + (x.id === v.id ? ' sel' : ''), style: 'justify-content:space-between;padding:18px 22px', onclick: () => { st.id = x.id; render(); }},
          h('div', {}, h('strong', {style: 'font-size:20px'}, x.title), h('div', {class: 'mute small'}, [x.label, x.iso_date ? 'Stand ' + x.iso_date : null, gb(x.size_bytes)].filter(Boolean).join(' · '))),
          x.active ? h('span', {class: 'mute small'}, 'zuletzt benutzt') : null))),
      h('div', {class: 'card', style: 'width:440px;gap:12px'}, h('strong', {style: 'font-size:19px'}, 'So geht es weiter'),
        h('div', {class: 'soft', style: 'line-height:1.55;font-size:15px'}, '1. Der Rechner startet neu, einmalig direkt in das Windows-Setup vom Stick.', h('br'),
          '2. Im Setup die Platte wählen und installieren.' + (r.drivers ? ' Sieht das Setup keine Platte: „Treiber laden“ → Ordner „Treiber“ auf dem Stick (Intel RST/VMD).' : ''), h('br'),
          '3. Startet das Setup zwischendurch neu, zeigt der Stick kurz „Windows-Installation fortsetzen“ und startet von der Platte weiter.'),
        h('div', {class: 'card', style: 'background:#3A2A14;border:1px solid #B8691A;color:#F5D2A8;font-size:14px;padding:10px 14px'}, 'Vorher sichern? Dateien retten oder ein Abbild ziehen geht unter „Weitere Werkzeuge“.'),
        h('div', {style: 'margin-top:auto'}, h('button', {class: 'btn pri', onclick: start}, 'Neu starten ins Windows-Setup')))));
  })();
  return frame('Windows installieren', box, 'Enter = Neustart ins Setup · Esc = zurück');
};

// ---------- start protocol of the stick ----------
views.bootlog = (a) => {
  const st = a.st || (a.st = {all: false, src: 'journal'});
  const box = h('div', {class: 'main', style: 'gap:12px'});
  (async () => {
    let r;
    try { r = await api('bootlog' + (st.all ? '?all=1' : '')); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    const text = (st.src === 'casper' ? r.casper : r.journal) || [];
    const asText = () => ['Kernel ' + r.kernel, 'Start: ' + r.cmdline, 'Dienste: ' + r.services.map((x) => x.unit + '=' + x.state).join(', '),
      'Fehlgeschlagen: ' + (r.failed_units.join('; ') || 'keine'), '', ...(r.journal || []), '', '--- casper.log ---', ...(r.casper || [])].join('\n');
    put(box,
      h('div', {class: 'card'}, h('strong', {}, 'Dienste des Sticks'),
        h('div', {class: 'row', style: 'flex-wrap:wrap'}, ...r.services.map((x) => h('span', {class: 'chip ' + (x.state === 'active' ? 'on' : 'badc'), style: 'padding:3px 10px;font-size:13px'}, x.unit + ' · ' + (x.state || '?')))),
        r.failed_units.length ? h('div', {class: 'warn small'}, 'Fehlgeschlagen: ' + r.failed_units.join(' · ')) : h('div', {class: 'mute small'}, 'Kein Dienst fehlgeschlagen.')),
      h('div', {class: 'row'},
        h('button', {class: 'btn' + (st.src === 'journal' ? ' pri' : ''), onclick: () => { st.src = 'journal'; render(); }}, 'System'),
        h('button', {class: 'btn' + (st.src === 'casper' ? ' pri' : ''), onclick: () => { st.src = 'casper'; render(); }}, 'Frühe Startphase'),
        st.src === 'journal' ? h('button', {class: 'btn', onclick: () => { st.all = !st.all; render(); }}, st.all ? 'Nur Warnungen und Fehler' : 'Alle Zeilen') : null,
        h('span', {class: 'grow'}),
        h('button', {class: 'btn', onclick: async () => {
          const vols = (await api('fs/volumes')).filter((v) => !v.locked && !v.windows);
          if (!vols.length) { toast('Bitte einen USB-Stick einstecken', true); return; }
          modal(h('h2', {}, 'Startprotokoll speichern auf …'), h('div', {class: 'list'}, ...vols.map((v) => h('button', {class: 'item', onclick: async () => {
            closeModal();
            const name = `Startprotokoll ${new Date().toISOString().slice(0, 16).replace(/[:T]/g, '-')}.txt`;
            try { await api('fs/savefile', {Vol: v.id, Name: name, Text: asText()}); toast('Gespeichert: ' + name); } catch (e) { toast(e.message, true); }
          }}, h('div', {}, h('strong', {}, v.name), h('div', {class: 'mute small'}, v.disk))))), h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen')));
        }}, 'Auf USB-Stick speichern')),
      h('div', {class: 'card scroll', style: 'flex:1;min-height:0;font-family:monospace;font-size:13px;white-space:pre-wrap'},
        text.length ? text.map((l) => h('div', {class: /error|fail|fehl/i.test(l) ? 'badt' : (/warn/i.test(l) ? 'warn' : '')}, l)) : h('div', {class: 'mute'}, 'Keine Zeilen.')));
  })();
  return frame('Startprotokoll', box);
};
