'use strict';
// Hardware tests (sticktools hwtests.go): choose a test, watch it live,
// read the result; the PDF lands on the stick in "Berichte".

const HW = [
  {id: 'ram', ic: '▤', title: 'Arbeitsspeicher', text: 'Beschreibt den freien Speicher mit wechselnden Mustern und prüft jedes Bit.', mins: [5, 15, 60], d: 15},
  {id: 'cpu', ic: '⚙', title: 'Prozessor', text: 'Volllast auf allen Kernen mit Prüfung der Ergebnisse, Temperatur, Takt und Drosselung.', mins: [5, 10, 30], d: 10},
  {id: 'gpu', ic: '▣', title: 'Grafik', text: 'Leistungstest (Punkte) und Dauerlast der Grafik, Treiberfehler und Temperatur.', mins: [3, 5, 15], d: 5},
  {id: 'net', ic: '⇄', title: 'Netzwerk', text: 'Verbindung, Geschwindigkeit der Karte, Ping, Paketverlust, Download und Upload. Etwa 1 Minute.', mins: []},
  {id: 'board', ic: '⌗', title: 'Mainboard und Sensoren', text: 'Temperaturen, Lüfter, Spannungen, BIOS, TPM, Akku, Fehlerspeicher, Steckplätze. Wenige Sekunden.', mins: []},
  {id: 'stress', ic: '🔥', title: 'Stresstest', text: 'Alles gleichzeitig unter Volllast: Prozessor, Speicher und Grafik. Zeigt, ob der Computer stabil und kühl bleibt.', mins: [15, 30, 60], d: 30},
];
const VERD = {ok: ['✓', 'Bestanden', 'on'], warn: ['!', 'Mit Hinweisen', 'off'], fail: ['✕', 'Nicht bestanden', 'badc'], cancelled: ['–', 'Abgebrochen', '']};

views.hw = (a) => {
  const st = a.st || (a.st = {mins: {}});
  const box = h('div', {class: 'main', style: 'gap:14px'});
  (async () => {
    let reps = {session: [], on_stick: []};
    try { reps = await api('hw/reports'); } catch (e) { /* list is optional */ }
    const start = async (t) => {
      const minutes = t.mins.length ? (st.mins[t.id] || t.d) : 0;
      try { const j = await api('hw/start', {test: t.id, minutes}); go('hwrun', {id: j.job_id}); } catch (e) { toast(e.message, true); }
    };
    put(box,
      h('div', {class: 'grid3'}, ...HW.map((t) => h('div', {class: 'tcard', style: 'cursor:default;flex-direction:column;align-items:stretch;gap:10px'},
        h('div', {class: 'row', style: 'gap:12px'}, h('div', {class: 'ic'}, t.ic), h('strong', {style: 'font-size:17px'}, t.title)),
        h('div', {class: 'mute small', style: 'line-height:1.4;flex:1'}, t.text),
        h('div', {class: 'row', style: 'gap:6px;flex-wrap:wrap'},
          ...t.mins.map((m) => h('button', {class: 'btn' + ((st.mins[t.id] || t.d) === m ? ' pri' : ''), style: 'padding:6px 12px;font-size:14px', onclick: () => { st.mins[t.id] = m; render(); }}, m + ' min')),
          h('span', {class: 'grow'}),
          t.id === 'ram' ? h('button', {class: 'btn', title: 'Ganzer Speicher, nach Neustart', onclick: memtestDlg}, 'Memtest86+') : null,
          h('button', {class: 'btn pri', onclick: () => start(t)}, 'Starten'))))),
      h('div', {class: 'card'}, h('div', {class: 'row between'}, h('strong', {style: 'font-size:17px'}, 'Berichte'),
        h('span', {class: 'mute small'}, `Als PDF auf diesem Stick im Ordner „${reps.folder || 'Berichte'}“. Unter Windows: Laufwerk RCONFIG.` + (reps.free_bytes ? ` Frei: ${gb(reps.free_bytes)}` : ''))),
        reps.session.length ? h('div', {class: 'list'}, ...reps.session.map((r) => {
          const v = VERD[r.verdict] || VERD.cancelled;
          return h('button', {class: 'item', onclick: () => go('hwreport', {id: r.id, title: r.title})},
            h('span', {class: 'chip ' + v[2], style: 'padding:3px 10px;font-size:13px;min-width:34px;justify-content:center'}, v[0]),
            h('div', {class: 'grow'}, h('strong', {}, r.title + ' · ' + r.headline), h('div', {class: 'mute small'}, dt(r.started) + ' · ' + r.machine + (r.pdf ? ' · PDF gespeichert' : r.pdf_error ? ' · ' + r.pdf_error : ''))),
            h('span', {class: 'mute small'}, 'ansehen ›'));
        })) : h('div', {class: 'mute small'}, 'Seit dem Start des Sticks noch kein Test.'),
        reps.on_stick.length ? h('details', {}, h('summary', {class: 'small mute', style: 'cursor:pointer'}, `${reps.on_stick.length} PDF-Bericht(e) auf dem Stick`),
          ...reps.on_stick.map((f) => h('div', {class: 'small soft', style: 'padding:2px 0'}, f.name))) : null));
  })();
  return frame('Hardware testen', box, 'Tests laufen nur lesend: Auf den Platten wird nichts verändert · Esc = zurück');
};

// a small live chart (SVG) of the last minutes
function liveChart(samples, key, color, unit, fixedMax) {
  const pts = samples.filter((s) => s[key] > 0);
  const W = 520, H = 120;
  if (pts.length < 2) return h('div', {class: 'mute small', style: `height:${H}px;display:flex;align-items:center`}, 'noch keine Werte');
  const t0 = pts[0].t, t1 = pts[pts.length - 1].t || 1;
  const mx = fixedMax || Math.max(10, ...pts.map((p) => p[key])) * 1.1;
  const d = pts.map((p) => `${((p.t - t0) / Math.max(1, t1 - t0) * W).toFixed(1)},${(H - p[key] / mx * H).toFixed(1)}`).join(' ');
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('viewBox', `0 0 ${W} ${H}`); svg.setAttribute('width', '100%'); svg.setAttribute('height', H);
  svg.innerHTML = `<polyline points="${d}" fill="none" stroke="${color}" stroke-width="2"/>`;
  return svg;
}

views.hwrun = (a) => {
  const box = h('div', {class: 'main', style: 'gap:14px'});
  const upd = async () => {
    if (S.view !== 'hwrun' || S.args.id !== a.id) return;
    let j;
    try { j = await api('jobs/' + a.id); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    const pr = j.progress || {};
    const live = (j.result && j.result.live) || [];
    const last = live[live.length - 1] || {};
    const rep = j.result && j.result.report;
    const tile = (k, v, sub) => h('div', {class: 'kv'}, h('div', {class: 'k'}, k), h('div', {class: 'v'}, v), sub ? h('div', {class: 'mute small'}, sub) : null);
    const maxOf = (k) => Math.max(0, ...live.map((s) => s[k] || 0));
    const tiles = h('div', {class: 'grid3', style: 'grid-template-columns:repeat(5,1fr)'},
      tile('Prozessor', last.cpu_temp ? Math.round(last.cpu_temp) + ' °C' : '–', maxOf('cpu_temp') ? 'max ' + Math.round(maxOf('cpu_temp')) + ' °C' : ''),
      tile('Takt', last.mhz ? Math.round(last.mhz) + ' MHz' : '–'),
      tile('Auslastung', last.load != null ? Math.round(last.load) + ' %' : '–'),
      tile('Leistung', last.watts ? Math.round(last.watts) + ' W' : '–'),
      tile(last.gpu_temp ? 'Grafik' : 'Lüfter', last.gpu_temp ? Math.round(last.gpu_temp) + ' °C' : (last.fan ? Math.round(last.fan) + ' U/min' : '–')));
    const charts = h('div', {class: 'grid2'},
      h('div', {class: 'card', style: 'gap:4px'}, h('strong', {}, 'Temperatur Prozessor'), liveChart(live, 'cpu_temp', '#F28C1B', '°C')),
      h('div', {class: 'card', style: 'gap:4px'}, h('strong', {}, 'Auslastung'), liveChart(live, 'load', '#2FA36B', '%', 100)));
    if (j.state === 'running') {
      put(box, h('div', {class: 'card'}, h('div', {class: 'row between'}, h('strong', {style: 'font-size:19px'}, j.title), h('span', {class: 'mute'}, pr.eta_seconds ? 'noch ' + fmtEta(pr.eta_seconds) : '')),
        h('div', {class: 'soft'}, pr.text || ''), h('div', {class: 'bar'}, h('div', {style: `width:${pr.percent || 0}%`}))), tiles, charts,
        h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'},
          h('button', {class: 'btn', onclick: async () => { await api(`jobs/${j.job_id}/cancel`, {}); toast('Test wird beendet, der Bericht kommt gleich'); }}, 'Abbrechen')));
      setTimeout(upd, 2000);
      return;
    }
    if (!rep) { put(box, h('div', {class: 'card'}, h('strong', {}, j.title), h('div', {class: 'badt'}, j.error || 'Der Test ist ohne Bericht beendet.'))); return; }
    const v = VERD[rep.verdict] || VERD.cancelled;
    put(box,
      h('div', {class: 'card', style: 'flex-direction:row;align-items:center;gap:18px'},
        h('span', {class: 'chip ' + v[2], style: 'font-size:28px;width:64px;height:64px;justify-content:center;padding:0'}, v[0]),
        h('div', {class: 'grow'}, h('div', {class: 'big', style: 'font-size:26px'}, rep.headline), h('div', {class: 'mute'}, j.title)),
        h('div', {class: 'small ' + (rep.pdf ? 'ok' : 'warn'), style: 'max-width:340px;text-align:right'}, rep.pdf ? `PDF auf dem Stick: ${rep.folder}\\${rep.pdf}` : (rep.pdf_error || ''))),
      (rep.facts || []).length ? h('div', {class: 'grid3', style: `grid-template-columns:repeat(${Math.min(4, rep.facts.length)},1fr)`},
        ...rep.facts.map((f) => h('div', {class: 'kv'}, h('div', {class: 'k'}, f.label), h('div', {class: 'v ' + ({ok: 'ok', warn: 'warn', fail: 'badt'}[f.level] || '')}, f.value), f.sub ? h('div', {class: 'mute small'}, f.sub) : null))) : null,
      h('div', {class: 'card scroll', style: 'gap:8px;min-height:0'}, ...(rep.findings || []).map((f) => h('div', {class: 'row', style: 'align-items:flex-start;gap:10px'},
        h('span', {class: {ok: 'ok', warn: 'warn', fail: 'badt', info: 'mute'}[f.level], style: 'font-weight:700;min-width:16px'}, {ok: '✓', warn: '!', fail: '✕', info: 'i'}[f.level]),
        h('span', {}, f.text)))),
      h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'},
        h('button', {class: 'btn', onclick: back}, 'Zur Übersicht'),
        h('button', {class: 'btn pri', onclick: () => go('hwreport', {id: rep.id, title: j.title})}, 'Bericht ansehen')));
  };
  setTimeout(upd, 30);
  return frame('Hardware testen', box, 'Der Test läuft auch weiter, wenn du zurückgehst · Esc = zurück');
};

function fmtEta(s) {
  if (s < 90) return s + ' s';
  return Math.round(s / 60) + ' min';
}

views.hwreport = (a) => frame('Bericht · ' + (a.title || ''),
  h('iframe', {src: '/api/hw/report/' + a.id, style: 'flex:1;border:0;border-radius:14px;background:#fff;width:100%;min-height:0'}),
  'Das PDF liegt auf dem Stick im Ordner „Berichte“ · Esc = zurück');

// Memtest86+: restart once into the boot menu entry "memtest".
async function memtestDlg() {
  let sb = 'unbekannt';
  try { sb = (await api('hw/memtest')).secure_boot; } catch (e) { /* ask anyway */ }
  const on = sb === 'an';
  modal(h('h2', {}, 'Arbeitsspeicher mit Memtest86+ prüfen'),
    h('div', {class: 'soft', style: 'line-height:1.5'}, 'Der Computer startet neu in Memtest86+. Es prüft den ganzen Arbeitsspeicher, ohne dass ein System läuft, und ist damit gründlicher als der Test hier.'),
    h('div', {class: 'soft', style: 'line-height:1.5'}, 'Memtest86+ läuft so lange, bis du es mit Esc beendest. Ein Durchgang (Pass) dauert je nach Größe 20 Minuten bis einige Stunden. Das Ergebnis steht nur auf dem Bildschirm: am besten fotografieren. Danach startet der Computer normal; der Stick ist mit „IT DOCS Restore-Stick“ wieder da.'),
    on ? h('div', {class: 'banner warn'}, 'Secure Boot ist an. Memtest86+ ist nicht für Secure Boot signiert und startet dann nicht. Secure Boot im BIOS ausschalten, testen, danach wieder einschalten.')
      : h('div', {class: 'mute small'}, 'Secure Boot: ' + sb + '. Auch später im Startmenü des Sticks: „Arbeitsspeicher-Test (Memtest86+)“.'),
    h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
      h('button', {class: 'btn pri', disabled: on, onclick: async () => {
        try { await api('hw/memtest', {}); closeModal(); toast('Neustart in Memtest86+ …'); } catch (e) { toast(e.message, true); }
      }}, 'Jetzt neu starten')));
}
