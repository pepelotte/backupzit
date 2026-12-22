'use strict';
// Data rescue on the technician stick: choose disk and way (D1), image with
// ddrescue (D2a/D2), find lost partitions (D1b), search with three engines
// (D3) and the rescue explorer (D4). Uses the helpers of app.js.

const RS = ['Platte', 'Abbild', 'Suchen', 'Retten'];
const stateText = {complete: 'vollständig', partial: 'teilweise', overwritten: 'überschrieben'};
const stateCls = {complete: 'ok', partial: 'warn', overwritten: 'badt'};
const engineInfo = {
  1: ['Ordner wieder aufbauen (NTFS)', 'Baut aus Resten des Dateiverzeichnisses Ordner und Namen neu auf, auch für große, zerstückelte Dateien wie Datenbanken.'],
  2: ['Dateisystem-Analyse', 'Liest vorhandene, verwaiste und gelöschte Einträge aus NTFS, FAT, exFAT und ext.'],
  3: ['Suche nach Dateiinhalt', 'Erkennt über 480 Dateitypen am Inhalt, auch ohne Dateisystem. Findet, was 1 und 2 nicht kennen.'],
};

function opt(title, text, note, onclick, opts) {
  opts = opts || {};
  return h('button', {class: 'item', disabled: opts.off, onclick: opts.off ? null : onclick,
    style: `flex-direction:column;align-items:flex-start;gap:6px;padding:16px 18px;${opts.on ? 'background:#2A2117;border:2px solid #F28C1B;' : ''}${opts.off ? 'opacity:.55;cursor:default;' : ''}`},
  h('strong', {style: 'font-size:18px'}, title), h('span', {class: 'mute', style: 'font-size:15px;line-height:1.4'}, text),
  note ? h('span', {class: opts.on ? 'warn' : 'mute', style: 'font-weight:600;font-size:14px'}, note) : null);
}
function srcLabel(src, srcs) {
  if (src.bitlocker) { const b = (srcs.bitlocker || []).find((x) => x.dev === src.bitlocker); return b ? `BitLocker entsperrt · Platte ${b.disk} · Partition ${b.partition}` : 'BitLocker-Partition'; }
  if (src.image) { const im = (srcs.images || []).find((x) => x.id === src.image); return im ? `Abbild von ${im.source_model} · SN ${im.source_serial || '–'}` : 'Abbild'; }
  const d = (srcs.disks || []).find((x) => x.number === src.disk);
  return d ? diskTitle(d) : 'Platte ' + src.disk;
}
function healthBad(d) { return d && d.health && (d.health.state === 'warning' || d.health.state === 'bad'); }
async function job(id) { return api('jobs/' + id); }
// poller calls fn every second while the view and the job are the same.
function poller(view, a, fn) {
  const tick = async () => {
    if (S.view !== view || S.args !== a) return;
    let j;
    try { j = await job(a.id); } catch (e) { fn(null, e); return; }
    fn(j);
    if (j.state === 'running') setTimeout(tick, 1000);
  };
  setTimeout(tick, 10);
}
function mapView(map) {
  return h('div', {class: 'map'}, ...[...map].map((c) => h('span', {class: c === '.' ? '' : c})));
}

// ---------- D1: source and way ----------
views.rescue = (a) => {
  const st = a.st || (a.st = {src: a.src || null, part: null});
  const box = h('div', {class: 'main', style: 'gap:12px'});
  (async () => {
    let srcs;
    try { srcs = await api('rescue/sources' + (st.loaded ? '' : '?fresh=1')); st.loaded = true; } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    if (!st.src && srcs.disks.length) st.src = {disk: (srcs.disks.find((d) => healthBad(d)) || srcs.disks[0]).number};
    const disk = st.src && st.src.disk != null ? srcs.disks.find((d) => d.number === st.src.disk) : null;
    const image = st.src && st.src.image ? srcs.images.find((x) => x.id === st.src.image) : null;
    const bl = st.src && st.src.bitlocker ? (srcs.bitlocker || []).find((x) => x.dev === st.src.bitlocker && x.state === 'unlocked') : null;
    const part = disk && st.part != null ? disk.partitions.find((p) => p.number === st.part) : null;
    const source = () => {
      const s = disk ? {disk: disk.number, serial: disk.serial} : {image: image.id};
      if (part) { s.offset_bytes = part.offset_bytes; s.size_bytes = part.size_bytes; }
      return s;
    };
    const guard = async (fn) => {
      if (healthBad(disk) && !await confirmDlg('Ohne Abbild weiter?', 'Die Platte hat defekte Bereiche. Jedes weitere Lesen kann sie weiter beschädigen. Empfohlen ist, zuerst ein Abbild auf eine gesunde Platte zu ziehen und dann alles im Abbild zu machen.', 'Trotzdem ohne Abbild weiter', true)) return;
      fn();
    };
    const list = h('div', {class: 'list scroll', style: 'width:430px'},
      h('div', {class: 'sect', style: 'margin:0'}, 'Platten'),
      ...srcs.disks.map((d) => h('button', {class: 'item' + (disk && d.number === disk.number ? ' sel' : ''), onclick: () => { st.src = {disk: d.number}; st.part = null; render(); }},
        h('div', {class: 'grow'}, h('strong', {}, diskTitle(d)), h('div', {class: 'mute small'}, diskSub(d))),
        h('span', {class: 'chip ' + healthCls[d.health ? d.health.state : 'unknown'], style: 'padding:4px 10px;font-size:12px'}, healthText[d.health ? d.health.state : 'unknown']))),
      srcs.images.length ? h('div', {class: 'sect', style: 'margin:6px 0 0'}, 'Abbilder') : null,
      ...srcs.images.map((im) => h('button', {class: 'item' + (image && im.id === image.id ? ' sel' : ''), onclick: () => { st.src = {image: im.id}; st.part = null; render(); }},
        h('div', {class: 'grow'}, h('strong', {}, `Abbild von ${im.source_model}`), h('div', {class: 'mute small'}, `SN ${im.source_serial || '–'} · ${gb(im.size_bytes)} · ${im.finished ? 'fertig' : 'unterbrochen'}${im.bad_bytes ? ' · nicht lesbar ' + gb(im.bad_bytes, im.size_bytes) : ''}`)))),
      srcs.searches.length ? h('div', {class: 'sect', style: 'margin:6px 0 0'}, 'Frühere Suchen') : null,
      ...srcs.searches.map((s) => h('button', {class: 'item', onclick: () => go('rexplorer', {search: s.id})},
        h('div', {class: 'grow'}, h('strong', {}, (s.mode === 'deep' ? 'Tiefensuche' : 'Gelöschte Dateien') + ' · ' + dt(s.created_at)), h('div', {class: 'mute small ell'}, s.source_label)), h('span', {class: 'mute small', style: 'white-space:nowrap'}, 'ansehen ›'))),
      (srcs.bitlocker || []).length ? h('div', {class: 'sect', style: 'margin:6px 0 0'}, 'Mit BitLocker verschlüsselt') : null,
      ...(srcs.bitlocker || []).map((b) => h('button', {class: 'item' + (bl && b.dev === bl.dev ? ' sel' : ''), onclick: () => {
        if (b.state === 'locked') { unlockDlg({id: b.dev, name: `Platte ${b.disk} · Partition ${b.partition}`}, () => { st.src = {bitlocker: b.dev}; st.loaded = false; render(); }); return; }
        st.src = {bitlocker: b.dev}; st.part = null; render();
      }}, h('div', {class: 'grow'}, h('strong', {}, `Platte ${b.disk} · Partition ${b.partition}` + (b.windows ? ' · ' + b.windows : '')), h('div', {class: 'mute small'}, gb(b.size_bytes) + ' · ' + (b.state === 'locked' ? 'gesperrt' : 'entsperrt (nur lesen)'))),
        h('span', {class: 'chip ' + (b.state === 'locked' ? 'badc' : 'on'), style: 'padding:4px 10px;font-size:12px'}, b.state === 'locked' ? 'Entsperren' : 'offen'))));
    if (bl) {
      const blSrc = () => ({bitlocker: bl.dev});
      put(box, steps(0, RS), h('div', {class: 'row', style: 'flex:1;min-height:0;align-items:stretch'}, list, h('div', {class: 'card grow', style: 'gap:12px;overflow:auto'},
        h('strong', {style: 'font-size:18px'}, `BitLocker entsperrt · Platte ${bl.disk} · Partition ${bl.partition}`),
        h('div', {class: 'mute small'}, `${gb(bl.size_bytes)}${bl.windows ? ' · ' + bl.windows : ''} · gesucht wird im entschlüsselten Inhalt, nur lesend`),
        h('div', {class: 'grid2'},
          opt('1 · Vorhandene Dateien kopieren', 'Im Explorer öffnen, Ordner auswählen und kopieren.', null, () => go('files')),
          opt('3 · Gelöschte Dateien suchen', 'Sucht im Dateiverzeichnis nach gelöschten Einträgen. Minuten.', null, async () => {
            try { const j = await api('jobs', {tool: 'rescue_search', rescue: {source: blSrc(), mode: 'deleted'}}); go('rsearch', {id: j.job_id}); } catch (e) { toast(e.message, true); }
          }),
          opt('4 · Tiefensuche', 'Liest jeden Sektor des entschlüsselten Inhalts. Stunden. Braucht einen Arbeitsordner auf einer anderen Platte.', null, () => workDlg(bl.disk, null, async (vol) => {
            try { const j = await api('jobs', {tool: 'rescue_search', rescue: {source: blSrc(), mode: 'deep', target_vol: vol}}); go('rsearch', {id: j.job_id}); } catch (e) { toast(e.message, true); }
          }))))));
      return;
    }
    if (!disk && !image) { put(box, steps(0, RS), h('div', {class: 'row', style: 'flex:1;min-height:0;align-items:stretch'}, list, h('div', {class: 'card grow'}, h('div', {class: 'mute'}, 'Keine Platte gefunden.')))); return; }
    const raw = part && !part.readable;
    const anyReadable = disk && disk.partitions.some((p) => p.readable);
    const right = h('div', {class: 'card grow', style: 'gap:12px;overflow:auto'},
      h('div', {class: 'row between'}, h('div', {}, h('strong', {style: 'font-size:18px'}, disk ? diskTitle(disk) : `Abbild von ${image.source_model} · ${gb(image.size_bytes)}`),
        h('div', {class: 'mute small'}, disk ? diskSub(disk) + (part ? ` · ${partName(part)} · ${gb(part.size_bytes)} · ${part.fs ? part.fs.toUpperCase() : 'Dateisystem nicht lesbar (RAW)'}` : ' · ganze Platte') : `liegt auf ${image.vol} · ${image.name}`)),
      disk && disk.health ? h('span', {class: 'chip ' + healthCls[disk.health.state], style: 'font-size:15px;padding:6px 12px'}, 'Zustand: ' + healthText[disk.health.state]) : null),
      disk ? diskBar(disk, (p) => p.number === st.part, (p) => { st.part = st.part === p.number ? null : p.number; render(); }) : null,
      disk ? h('div', {class: 'mute small'}, part ? 'Partition gewählt. Noch einmal anklicken = ganze Platte.' : 'Ganze Platte gewählt. Eine Partition anklicken, um nur dort zu suchen.') : null,
      part && part.bitlocker === 'locked' ? h('div', {class: 'banner warn'}, h('span', {}, 'Diese Partition ist mit BitLocker verschlüsselt. Zum Retten erst mit dem Wiederherstellungsschlüssel entsperren.'),
        h('button', {class: 'btn pri', style: 'flex-shrink:0', onclick: () => unlockDlg({id: part.path.replace('/dev/', ''), name: partName(part)}, () => { st.src = {bitlocker: part.path.replace('/dev/', '')}; st.loaded = false; render(); })}, 'Entsperren')) : null,
      healthBad(disk) ? h('div', {class: 'banner warn'}, h('span', {}, 'Die Platte hat defekte Bereiche. Erst ein Abbild auf eine gesunde Platte ziehen, dann alles im Abbild machen. Die alte Platte wird danach nicht mehr belastet.'),
        h('button', {class: 'btn pri', style: 'flex-shrink:0', onclick: () => go('rimage', {disk: disk.number})}, 'Abbild jetzt ziehen')) : null,
      h('div', {class: 'grid2'},
        opt('1 · Vorhandene Dateien kopieren', 'Dateisystem ist lesbar: Ordner auswählen und kopieren. Sekunden.',
          disk ? (raw ? 'hier nicht möglich (RAW)' : (anyReadable ? null : 'keine lesbare Partition')) : 'im Abbild: erst Partition wiederherstellen', () => go('files'), {off: !disk || raw || !anyReadable}),
        opt('2 · Partition wiederherstellen', 'Sucht verschwundene oder RAW gewordene Partitionen und repariert den Startbereich aus der eingebauten Sicherung. Danach ist alles wieder normal lesbar. Minuten.',
          raw || (disk && !disk.partitions.length) ? 'Empfohlen: Partition nicht lesbar' : null, () => guard(async () => {
            try { const s = source(); delete s.offset_bytes; delete s.size_bytes; const j = await api('jobs', {tool: 'partition_scan', rescue: {source: s}}); go('rparts', {id: j.job_id, src: s}); } catch (e) { toast(e.message, true); }
          }), {on: raw || (disk && !disk.partitions.length)}),
        opt('3 · Gelöschte Dateien suchen', 'Sucht im Dateiverzeichnis nach gelöschten Einträgen. Mit Namen und Ordnern. Minuten.', null, () => guard(async () => {
          try { const j = await api('jobs', {tool: 'rescue_search', rescue: {source: source(), mode: 'deleted'}}); go('rsearch', {id: j.job_id}); } catch (e) { toast(e.message, true); }
        })),
        opt('4 · Tiefensuche', 'Letzter Weg: liest jeden Sektor, baut Ordner aus Resten auf und erkennt Dateien am Inhalt. Stunden. Braucht einen Arbeitsordner auf einer anderen Platte.', null,
          () => guard(() => workDlg(disk ? disk.number : null, image, async (vol) => {
            try { const j = await api('jobs', {tool: 'rescue_search', rescue: {source: source(), mode: 'deep', target_vol: vol}}); go('rsearch', {id: j.job_id}); } catch (e) { toast(e.message, true); }
          })))),
      disk && !healthBad(disk) ? h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'}, h('button', {class: 'btn', onclick: () => go('rimage', {disk: disk.number})}, 'Abbild ziehen …')) : null);
    put(box, steps(0, RS), h('div', {class: 'row', style: 'flex:1;min-height:0;align-items:stretch'}, list, right));
  })();
  return frame('Dateien retten', box, 'Auf der Platte, von der gerettet wird, wird nichts verändert (außer bei „Partition wiederherstellen“)');
};

// target volume chooser (work folder or rescue target)
async function pickVolume(title, text, srcDisk, image, onpick, withFolder) {
  let vols;
  try { vols = await api('fs/volumes'); } catch (e) { toast(e.message, true); return; }
  const targets = vols.filter((v) => !v.locked && !v.stick && v.disk_number !== srcDisk);
  let sel = targets.find((v) => image && v.id === image.vol) || targets.find((v) => /USB/i.test(v.disk)) || targets[0];
  const folder = h('input', {value: 'Gerettet ' + new Date().toLocaleDateString('de-DE'), style: 'width:100%'});
  const list = h('div', {class: 'list', style: 'max-height:300px'});
  const draw = () => put(list, ...targets.map((v) => h('button', {class: 'item' + (v === sel ? ' sel' : ''), onclick: () => { sel = v; draw(); }},
    h('div', {class: 'grow'}, h('strong', {}, v.name), h('div', {class: 'mute small'}, v.disk + ' · ' + (v.fs || '').toUpperCase())), h('span', {class: 'mute small'}, gb(v.size_bytes - v.used_bytes) + ' frei'))));
  draw();
  modal(h('h2', {}, title), h('div', {class: 'soft'}, text),
    targets.length ? list : h('div', {class: 'warn'}, 'Kein anderes Laufwerk gefunden. Bitte eine USB-Platte einstecken.'),
    withFolder ? [h('label', {class: 'small mute'}, 'In den Ordner'), folder] : null,
    h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
      h('button', {class: 'btn pri', disabled: !targets.length, onclick: () => { closeModal(); onpick(sel.id, folder.value.trim()); }}, 'Weiter')));
}
function workDlg(srcDisk, image, onpick) {
  pickVolume('Arbeitsordner für die Tiefensuche', 'Die Tiefensuche legt Funde ohne Namen und ihre Ergebnisliste im Ordner „IT DOCS Rettung“ auf einer anderen Platte ab. Dort lassen sich die Ergebnisse auch später wieder öffnen. Etwas Platz einplanen (bis zur Größe der Daten).', srcDisk, image, onpick, false);
}

// ---------- D2a: image target ----------
views.rimage = (a) => {
  const st = a.st || (a.st = {mode: 'file', vol: null, tdisk: null, check: null});
  const box = h('div', {class: 'main', style: 'gap:12px'});
  (async () => {
    let srcs, vols;
    try { [srcs, vols] = await Promise.all([api('rescue/sources'), api('fs/volumes')]); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    const src = srcs.disks.find((d) => d.number === a.disk);
    if (!src) { put(box, h('div', {class: 'badt'}, 'Platte nicht gefunden')); return; }
    const req = () => st.mode === 'file' ? {disk: src.number, target_vol: st.vol} : {disk: src.number, target_disk: st.tdisk};
    const check = async () => { st.check = await api('rescue/image/check', req()).catch((e) => ({ok: false, error: e.message})); render(); };
    const row = (on, name, info, state, kind, onclick) => h('button', {class: 'item' + (on ? ' sel' : ''), disabled: kind === 'no', style: kind === 'no' ? 'opacity:.55;cursor:default' : '', onclick: kind === 'no' ? null : onclick},
      h('div', {class: 'grow'}, h('strong', {}, name), h('div', {class: 'mute small'}, info)), h('span', {class: {ok: 'ok', warn: 'warn', no: 'mute'}[kind], style: 'font-weight:600'}, state));
    let targets;
    if (st.mode === 'file') {
      targets = vols.filter((v) => !v.stick && !v.locked).map((v) => {
        const free = v.size_bytes - v.used_bytes;
        let state = 'passt', kind = 'ok';
        if (v.disk_number === src.number) { state = 'ist die Quelle'; kind = 'no'; } else if (v.fs === 'fat32' && src.size_bytes > 4e9) { state = 'FAT32: geht nicht'; kind = 'no'; } else if (free < src.size_bytes) { state = 'zu wenig Platz'; kind = 'no'; }
        return row(st.vol === v.id, v.name, `${v.disk} · ${gb(free)} frei · ${(v.fs || '').toUpperCase()}`, state, kind, () => { st.vol = v.id; st.check = null; render(); setTimeout(check, 0); });
      });
    } else {
      targets = srcs.disks.filter((d) => d.number !== src.number).map((d) => row(st.tdisk === d.number, diskTitle(d), diskSub(d), d.size_bytes >= src.size_bytes ? 'passt, wird überschrieben' : 'zu klein', d.size_bytes >= src.size_bytes ? 'warn' : 'no',
        () => { st.tdisk = d.number; st.check = null; render(); setTimeout(check, 0); }));
    }
    const ready = st.check && st.check.ok;
    put(box, steps(1, RS),
      h('div', {class: 'card', style: 'gap:4px'}, h('span', {class: 'tiny mute', style: 'letter-spacing:.06em'}, 'VON (WIRD NUR GELESEN)'), h('strong', {}, `${diskTitle(src)} · SN ${src.serial || '–'}`)),
      h('div', {class: 'grid2'},
        opt('Als Abbild-Datei', 'Datei im Ordner „IT DOCS Rettung“ auf der Zielplatte, vorhandene Daten bleiben. Lässt sich später auf eine neue Platte klonen.', 'Empfohlen', () => { st.mode = 'file'; st.check = null; render(); }, {on: st.mode === 'file'}),
        opt('1:1 auf eine leere Platte', 'Die Zielplatte wird komplett überschrieben und kann danach direkt eingebaut werden.', null, () => { st.mode = 'disk'; st.check = null; render(); }, {on: st.mode === 'disk'})),
      h('div', {class: 'card', style: 'gap:8px;flex:1;min-height:0'}, h('strong', {}, `Wohin? Gebraucht: ${gb(src.size_bytes)}${st.mode === 'file' ? ' frei' : ''}`),
        h('div', {class: 'list scroll'}, targets.length ? targets : h('div', {class: 'mute'}, 'Kein passendes Ziel. Bitte eine USB-Platte einstecken.'))),
      st.check && !st.check.ok ? h('div', {class: 'banner warn'}, st.check.error) : null,
      h('div', {class: 'row between'}, h('span', {class: 'mute small'}, ready && st.check.resume ? 'Ein früher begonnenes Abbild wird fortgesetzt.' : 'Das Abbild lässt sich unterbrechen und später fortsetzen.'),
        h('span', {class: 'row'}, h('button', {class: 'btn', onclick: back}, 'Zurück'), h('button', {class: 'btn pri', disabled: !ready, onclick: async () => {
          const r = req();
          if (st.mode === 'disk') {
            const d = srcs.disks.find((x) => x.number === st.tdisk);
            const inp = h('input', {class: 'code', style: 'width:160px'});
            const ok = await new Promise((res) => {
              modal(h('h2', {}, 'Zielplatte wird überschrieben'), h('div', {class: 'soft'}, `Alles auf ${diskTitle(d)} (SN ${d.serial || '–'}) ist danach weg. Zum Bestätigen ${d.serial && d.serial.length >= 4 ? 'die letzten 4 Zeichen der Seriennummer' : '„LÖSCHEN“'} eingeben:`), inp,
                h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: () => { closeModal(); res(false); }}, 'Abbrechen'), h('button', {class: 'btn danger', onclick: () => { closeModal(); res(true); }}, 'Überschreiben und starten')));
              setTimeout(() => inp.focus(), 50);
            });
            if (!ok) return;
            r.serial_last4 = inp.value;
          }
          try { const j = await api('jobs', {tool: 'rescue_image', image: r}); go('rimagejob', {id: j.job_id, req: r}); } catch (e) { toast(e.message, true); }
        }}, ready && st.check.resume ? 'Abbild fortsetzen' : 'Abbild starten'))));
  })();
  return frame('Dateien retten', box);
};

// ---------- D2: image running ----------
views.rimagejob = (a) => {
  const box = h('div', {class: 'main', style: 'gap:12px'});
  poller('rimagejob', a, (j, err) => {
    if (!j) { put(box, h('div', {class: 'badt'}, err.message)); return; }
    const r = j.result || {};
    const pr = j.progress || {};
    put(box, steps(1, RS),
      h('div', {class: 'row', style: 'gap:12px;flex-wrap:nowrap'},
        h('div', {class: 'card grow', style: 'gap:4px'}, h('span', {class: 'tiny mute', style: 'letter-spacing:.06em'}, 'VON (WIRD NUR GELESEN)'), h('strong', {}, r.source || '')),
        h('div', {style: 'font-size:28px;color:#F28C1B'}, '→'),
        h('div', {class: 'card grow', style: 'gap:4px'}, h('span', {class: 'tiny mute', style: 'letter-spacing:.06em'}, 'ABBILD NACH'), h('strong', {}, r.target || ''))),
      h('div', {class: 'card'},
        h('div', {class: 'row between'}, h('strong', {}, (pr.text || '').split(' · ')[0] || j.title), h('span', {class: 'mute'}, (pr.text || '').split(' · ').slice(1).join(' · ') + (pr.eta_seconds ? ' · noch ca. ' + Math.ceil(pr.eta_seconds / 60) + ' Min.' : ''))),
        r.map ? mapView(r.map) : null,
        h('div', {class: 'row small soft', style: 'gap:18px'}, h('span', {}, h('span', {class: 'ok'}, '■'), ' gelesen'), h('span', {}, h('span', {class: 'warn'}, '■'), ' übersprungen, später nochmal'), h('span', {}, h('span', {class: 'badt'}, '■'), ' nicht lesbar'), h('span', {class: 'mute'}, '■ offen')),
        h('span', {class: 'mute small'}, `Durchgang 2 versucht die übersprungenen Stellen langsam, Durchgang 3 die defekten nochmal. Bisher nicht lesbar: ${r.bad_bytes ? gb(r.bad_bytes, r.size_bytes) + (r.size_bytes ? ' von ' + gb(r.size_bytes) : '') : 'nichts'}.`)),
      j.state === 'failed' ? h('div', {class: 'banner warn'}, 'Fehler: ' + j.error) : null,
      j.state === 'done' ? h('div', {class: 'banner ok'}, (r.bad_bytes ? `Abbild fertig. ${gb(r.bad_bytes, r.size_bytes)} waren nicht lesbar und sind im Abbild leer.` : 'Abbild fertig, alles gelesen.') + ' Die alte Platte wird nicht mehr gebraucht.') : null,
      h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'},
        j.state === 'running' ? h('button', {class: 'btn', onclick: () => api(`jobs/${j.job_id}/cancel`, {})}, j.stop_requested ? 'Wird angehalten …' : 'Pausieren') : null,
        j.state === 'cancelled' || j.state === 'failed' ? h('button', {class: 'btn', onclick: async () => { try { const n = await api('jobs', {tool: 'rescue_image', image: a.req}); go('rimagejob', {id: n.job_id, req: a.req}); } catch (e) { toast(e.message, true); } }}, 'Fortsetzen') : null,
        j.state === 'done' && r.image ? h('button', {class: 'btn pri', onclick: () => go('rescue', {src: {image: r.image}})}, 'Mit dem Abbild weiter') : null,
        j.state === 'done' && !r.image ? h('button', {class: 'btn pri', onclick: () => go('rescue')}, 'Mit der Kopie weiter') : null,
        j.state !== 'running' ? h('button', {class: 'btn', onclick: back}, 'Zurück') : null));
  });
  return frame('Dateien retten', box, 'Das Abbild schont die alte Platte: jede Stelle wird nur so oft gelesen wie nötig.');
};

// ---------- D1b: lost partitions ----------
views.rparts = (a) => {
  const st = a.st || (a.st = {sel: null});
  const box = h('div', {class: 'main', style: 'gap:12px'});
  poller('rparts', a, (j, err) => {
    if (!j) { put(box, h('div', {class: 'badt'}, err.message)); return; }
    const pr = j.progress || {};
    if (j.state === 'running') {
      put(box, steps(0, RS), h('div', {class: 'card'}, h('strong', {style: 'font-size:18px'}, 'Partitionen werden gesucht …'), h('span', {class: 'mute'}, pr.text || ''),
        h('div', {class: 'bar'}, h('div', {style: `width:${pr.percent || 0}%`})), h('span', {class: 'mute small'}, 'Die Platte wird dabei nur gelesen.')),
      h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'}, h('button', {class: 'btn', onclick: () => api(`jobs/${j.job_id}/cancel`, {})}, 'Abbrechen')));
      return;
    }
    if (j.state !== 'done') { put(box, h('div', {class: 'banner warn'}, j.state === 'failed' ? 'Fehler: ' + j.error : 'Abgebrochen'), h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: back}, 'Zurück'))); return; }
    const r = j.result;
    const cands = r.candidates;
    if (st.sel == null) { const best = cands.findIndex((c) => c.state !== 'ok' && c.state !== 'leftover'); st.sel = best >= 0 ? best : (cands.findIndex((c) => c.state === 'ok')); }
    const c = cands[st.sel];
    const draw = () => { put(box, steps(0, RS),
      h('div', {class: 'card', style: 'gap:10px'},
        h('div', {class: 'row between'}, h('strong', {style: 'font-size:18px'}, 'Partition wiederherstellen · ' + r.source_label), h('span', {class: 'mute'}, 'Suche fertig')),
        h('span', {class: 'mute small'}, cands.length ? 'Gefundene Partitionen:' : 'Keine Partition gefunden. Dann hilft nur noch die Tiefensuche.'),
        h('div', {class: 'list scroll', style: 'max-height:360px'}, ...cands.map((x, i) => h('button', {class: 'item' + (i === st.sel ? ' sel' : ''), disabled: x.state === 'leftover', style: x.state === 'leftover' ? 'opacity:.6;cursor:default' : '', onclick: x.state === 'leftover' ? null : () => { st.sel = i; draw(); }},
          h('div', {style: 'width:260px'}, h('strong', {}, (x.in_table ? 'Partition ' + x.in_table : 'Partition (nicht eingetragen)') + (x.label ? ` · „${x.label}“` : ''))),
          h('div', {class: 'grow mute small'}, `${x.fs.toUpperCase()} · ${gb(x.size_bytes)} · Start ${Math.round(x.start_bytes / MiB)} MiB${x.boot_ok ? '' : ' · Startbereich beschädigt, Sicherung vorhanden'}${x.files ? ' · ' + x.files + ' Einträge sichtbar' : ''}`),
          h('span', {class: x.state === 'ok' ? 'ok' : (x.state === 'leftover' ? 'mute' : 'warn'), style: 'font-weight:600;width:300px;text-align:right'}, x.text))))),
      r.bad_source ? h('div', {class: 'banner warn'}, 'Die Platte hat defekte Bereiche. Besser zuerst ein Abbild ziehen und die Partition im Abbild reparieren, nicht auf der alten Platte.') : null,
      h('div', {class: 'card', style: 'background:#16232A;border:1px solid #2B5D73;color:#BFE3F2;font-size:15px;line-height:1.45'},
        'Beim Reparieren wird nur die Partitionstabelle bzw. der Startbereich geschrieben, keine Dateien. Die alten Werte werden vorher auf dem Stick gesichert.'),
      h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'},
        h('button', {class: 'btn', onclick: back}, 'Zurück'),
        c && c.state !== 'leftover' ? h('button', {class: 'btn', onclick: async () => {
          if (!c.boot_ok) { toast('Der Startbereich ist beschädigt: erst reparieren oder die Tiefensuche nehmen.', true); return; }
          try { const n = await api('jobs', {tool: 'rescue_search', rescue: {source: {...a.src, offset_bytes: c.start_bytes, size_bytes: c.size_bytes}, mode: 'deleted'}}); go('rsearch', {id: n.job_id}); } catch (e) { toast(e.message, true); }
        }}, 'Dateien ansehen (nur lesend)') : null,
        c && c.state !== 'ok' && c.state !== 'leftover' ? h('button', {class: 'btn pri', onclick: async () => {
          const what = {repair_boot: 'Der Startbereich wird aus seiner Sicherung wiederhergestellt.', add_entry: 'Die Partition wird wieder in die Partitionstabelle eingetragen.', repair_both: 'Der Startbereich wird aus seiner Sicherung wiederhergestellt und die Partition wieder in die Partitionstabelle eingetragen.'}[c.state];
          if (!await confirmDlg('Partition reparieren?', what + ' Dateien werden dabei nicht verändert.', 'Reparieren')) return;
          try {
            const res = await api('rescue/recover', {source: a.src, start_bytes: c.start_bytes, fs: c.fs});
            toast(res.done.join(' · '));
            const n = await api('jobs', {tool: 'partition_scan', rescue: {source: a.src}});
            S.args = {id: n.job_id, src: a.src}; render();
          } catch (e) { toast(e.message, true); }
        }}, 'Partition reparieren') : null)); };
    draw();
  });
  return frame('Dateien retten', box);
};

// ---------- D3: search running ----------
views.rsearch = (a) => {
  const box = h('div', {class: 'main', style: 'gap:12px'});
  poller('rsearch', a, (j, err) => {
    if (!j) { put(box, h('div', {class: 'badt'}, err.message)); return; }
    const r = j.result || {};
    const eng = r.engines || {};
    const keys = ['1', '2', '3'].filter((k) => eng[k]);
    const sid = r.search_id;
    put(box, steps(2, RS),
      h('div', {class: 'card', style: 'gap:12px'},
        h('div', {class: 'row between'}, h('strong', {style: 'font-size:18px'}, j.title), h('span', {class: 'mute'}, j.state === 'running' ? 'läuft seit ' + Math.max(1, Math.round((Date.now() - new Date(j.started_at)) / 60000)) + ' Min.' : ({done: 'fertig', cancelled: 'abgebrochen', failed: 'Fehler'})[j.state])),
        keys.length > 1 ? h('span', {class: 'mute small'}, 'Alle lesen nur. Gleiche Funde werden zusammengeführt, die Datei mit Namen gewinnt.') : null,
        ...keys.map((k) => { const e = eng[k]; return h('div', {style: 'background:#16181F;border-radius:14px;padding:14px 18px;display:flex;flex-direction:column;gap:8px'},
          h('div', {class: 'row between'}, h('div', {}, h('strong', {style: 'font-size:17px'}, `${k} · ${engineInfo[k][0]}`), h('div', {class: 'mute small'}, engineInfo[k][1])), h('span', {class: 'soft'}, e.found ? e.found.toLocaleString('de-DE') + ' Dateien' : '')),
          h('div', {class: 'bar'}, h('div', {style: `width:${e.percent || 0}%;${e.state === 'done' ? 'background:#2D9B5A' : ''}`})),
          h('span', {class: e.state === 'failed' ? 'warn small' : 'mute small'}, ({waiting: 'wartet', running: 'läuft · ' + (e.percent || 0) + ' %', done: 'fertig', failed: 'nicht möglich', stopped: 'angehalten'})[e.state] + (e.text ? ' · ' + e.text : ''))); })),
      j.state === 'failed' ? h('div', {class: 'banner warn'}, 'Fehler: ' + j.error) : null,
      h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'},
        j.state === 'running' ? h('button', {class: 'btn', onclick: () => api(`jobs/${j.job_id}/cancel`, {})}, 'Abbrechen') : h('button', {class: 'btn', onclick: back}, 'Zurück'),
        sid ? h('button', {class: 'btn pri', onclick: () => go('rexplorer', {search: sid})}, j.state === 'running' ? 'Bisherige Funde ansehen' : 'Funde ansehen') : null));
  });
  return frame('Dateien retten', box);
};

// ---------- D4: rescue explorer ----------
views.rexplorer = (a) => {
  const st = a.st || (a.st = {view: 'named', part: null, path: '', type: null, filter: '', q: '', sel: new Map(), folders: []});
  const top = h('div', {class: 'row between'});
  const tree = h('div', {class: 'tree scroll', style: 'width:330px'});
  const table = h('div', {class: 'table grow'});
  const foot = h('div', {class: 'row between'});
  let data = null;
  const load = async () => {
    const qs = new URLSearchParams({search: a.search, view: st.view, part: st.part || '', path: st.path, type: st.type || '', filter: st.filter, q: st.q});
    try { data = await api('rescue/list?' + qs); } catch (e) { put(table, h('div', {class: 'badt', style: 'padding:12px'}, e.message)); return; }
    if (st.view === 'named' && !st.part && data.parts.length) { st.part = data.parts[0].key; return load(); }
    if (st.view === 'type' && !st.type && data.types.length) { st.type = data.types[0].key; return load(); }
    draw();
  };
  const chip = (label, on, fn) => h('button', {class: 'chip' + (on ? '' : ' off'), style: `cursor:pointer;${on ? 'background:#2A2117;color:#F5B66E;border:1px solid #F28C1B' : ''}`, onclick: fn}, label);
  const qInput = h('input', {placeholder: '🔍 Suchen …', value: st.q, style: 'width:220px'});
  qInput.addEventListener('change', () => { st.q = qInput.value.trim(); load(); });
  const selSize = () => [...st.sel.values()].reduce((s, f) => s + f.size_bytes, 0);
  const draw = () => {
    const d = data;
    put(top, h('div', {class: 'row', style: 'gap:8px'},
      chip(`Mit Namen (${d.named.toLocaleString('de-DE')})`, st.view === 'named' && !st.q, () => { st.view = 'named'; st.q = ''; qInput.value = ''; load(); }),
      chip(`Nach Dateityp (${(d.total).toLocaleString('de-DE')})`, st.view === 'type' && !st.q, () => { st.view = 'type'; st.q = ''; qInput.value = ''; load(); }),
      chip('Nur Datenbanken', st.filter === 'db', () => { st.filter = st.filter === 'db' ? '' : 'db'; load(); }),
      chip('Nur vollständige', st.filter === 'complete', () => { st.filter = st.filter === 'complete' ? '' : 'complete'; load(); }),
      d.search && !d.search.finished ? h('span', {class: 'warn small'}, 'Suche läuft noch, Liste ist vorläufig') : null), qInput);
    // left: partitions and folders, or file types
    const node = (label, count, on, fn, ind) => h('div', {class: 'node' + (on ? ' sel' : ''), style: `display:flex;justify-content:space-between;padding-left:${8 + (ind || 0) * 18}px`, onclick: fn},
      h('span', {class: 'ell'}, label), h('span', {class: 'mute small'}, count != null ? count.toLocaleString('de-DE') : ''));
    if (st.view === 'type' && !st.q) {
      put(tree, ...d.types.map((t) => node(t.label, t.count, st.type === t.key, () => { st.type = t.key; load(); })));
    } else {
      const parts = st.path ? st.path.split('/') : [];
      put(tree, ...d.parts.map((p) => [node('▾ ' + p.label, p.count, st.part === p.key && !st.path, () => { st.part = p.key; st.path = ''; load(); }),
        st.part === p.key && !st.q ? [
          ...parts.map((x, i) => node('▾ ' + x, null, i === parts.length - 1, () => { st.path = parts.slice(0, i + 1).join('/'); load(); }, i + 1)),
          ...(d.folders || []).map((f) => node('▸ ' + f.name, f.count, false, () => { st.path = (st.path ? st.path + '/' : '') + f.name; load(); }, parts.length + 1))] : null]));
    }
    const cols = 'grid-template-columns:28px 2.2fr .8fr 1fr 1fr .9fr';
    const files = d.files || [];
    const all = !!files.length && files.every((f) => st.sel.has(f.id));
    put(table, h('div', {class: 'tr head', style: cols},
      h('input', {type: 'checkbox', checked: all, onchange: (e) => { for (const f of files) { if (e.target.checked) st.sel.set(f.id, f); else st.sel.delete(f.id); } draw(); }}),
      h('span', {}, 'NAME'), h('span', {}, 'GRÖSSE'), h('span', {}, 'GEÄNDERT'), h('span', {}, 'ZUSTAND'), h('span', {}, 'GEFUNDEN DURCH')),
    files.length ? null : h('div', {class: 'mute', style: 'padding:14px'}, st.view === 'named' && !st.q ? 'In diesem Ordner keine Dateien. Links einen Unterordner wählen.' : 'Nichts gefunden.'),
    ...files.map((f) => h('div', {class: 'tr' + (st.sel.has(f.id) ? ' sel' : ''), style: cols, onclick: () => { if (st.sel.has(f.id)) st.sel.delete(f.id); else st.sel.set(f.id, f); draw(); }},
      h('input', {type: 'checkbox', checked: st.sel.has(f.id)}), h('span', {class: 'ell', title: f.dir ? f.dir + '/' + f.name : f.name}, (f.deleted ? '🗑 ' : '') + f.name),
      h('span', {}, gb(f.size_bytes)), h('span', {class: 'mute'}, f.modified_at ? dt(f.modified_at) : '–'),
      h('span', {class: stateCls[f.state], style: 'font-weight:600'}, stateText[f.state]), h('span', {class: 'mute small'}, f.engines.join(' + ')))),
    d.more ? h('div', {class: 'mute small', style: 'padding:10px'}, `… und ${d.more} weitere. Bitte die Suche oder einen Filter nutzen.`) : null,
    h('div', {class: 'mute small', style: 'padding:12px'}, '„teilweise“: Teile der Datei fehlen (defekte Bereiche oder Reste), fehlende Stellen sind leer. „überschrieben“: der Platz wurde neu belegt, der Inhalt ist wahrscheinlich falsch. 🗑 = war gelöscht.'));
    const nf = st.folders.length;
    put(foot, h('span', {class: 'soft'}, `Ausgewählt: ${st.sel.size} ${st.sel.size === 1 ? 'Datei' : 'Dateien'}${st.sel.size ? ' · ' + gb(selSize()) : ''}${nf ? ` · dazu ${nf} ganze${nf === 1 ? 'r Ordner' : ' Ordner'}` : ''}`),
      h('span', {class: 'row'},
        st.view === 'named' && st.part && !st.q ? h('button', {class: 'btn', onclick: () => {
          if (!st.folders.some((x) => x.part === st.part && x.path === st.path)) st.folders.push({part: st.part, path: st.path});
          toast('Ganzer Ordner vorgemerkt: ' + (st.path || 'ganze Partition')); draw();
        }}, st.path ? 'Ganzen Ordner auswählen' : 'Ganze Partition auswählen') : null,
        st.sel.size || nf ? h('button', {class: 'btn', onclick: () => { st.sel.clear(); st.folders = []; draw(); }}, 'Auswahl leeren') : null,
        h('button', {class: 'btn pri', disabled: !st.sel.size && !nf, onclick: () => {
          const src = d.search.source || {};
          pickVolume('Retten nach …', 'Die Dateien werden mit ihren Ordnern in einen neuen Ordner auf dem Ziel kopiert. Nicht auf die Platte, von der gerettet wird.', src.disk != null ? src.disk : null, null, async (vol, folder) => {
            try { const j = await api('jobs', {tool: 'rescue_copy', rescue_copy: {search: a.search, ids: [...st.sel.keys()], folders: st.folders, target_vol: vol, folder}}); go('job', {id: j.job_id}); } catch (e) { toast(e.message, true); }
          }, true);
        }}, 'Retten nach … (USB-Platte)')));
  };
  setTimeout(load, 10);
  return frame('Dateien retten', [steps(3, RS), top, h('div', {class: 'row', style: 'flex:1;min-height:0;align-items:stretch'}, tree, table), foot],
    'Nur gefundene Dateien, nichts wird auf der alten Platte verändert.');
};
