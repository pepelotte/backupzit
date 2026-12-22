'use strict';
// Partition editor with drag and drop: blocks on the disk bar can be moved
// (drag the block), resized (drag its left or right edge, NTFS and new
// partitions) and show how full they are. Moving to another place swaps the
// order; the stick works out the order of the moves itself (op "layout").
// Uses app.js helpers (h, put, api, gb, modal, ...).

const PMiB = 1 << 20;
const alUp = (v) => Math.ceil(v / PMiB) * PMiB;
const alDown = (v) => Math.floor(v / PMiB) * PMiB;

views.parts = (a) => {
  const st = a.st || (a.st = {disk: null, items: null, orig: null, sel: null, selFree: null, deletes: [], fmts: {}, labels: {}, mins: {}, hist: [], newSeq: 900});
  const box = h('div', {class: 'main', style: 'gap:12px'});
  (async () => {
    let disks;
    try { disks = (await api('disks' + (st.items ? '' : '?fresh=1'))).filter((d) => !d.stick); } catch (e) { put(box, h('div', {class: 'badt'}, e.message)); return; }
    if (st.disk == null && disks.length) st.disk = disks[0].number;
    const d = disks.find((x) => x.number === st.disk);
    if (!d) { put(box, h('div', {class: 'mute'}, 'Keine Platte gefunden')); return; }
    const limit = alDown(d.size_bytes - 2 * PMiB);
    if (!st.items) {
      st.items = d.partitions.map((p) => ({num: p.number, off: p.offset_bytes, size: p.size_bytes, p}));
      st.orig = Object.fromEntries(d.partitions.map((p) => [p.number, {off: p.offset_bytes, size: p.size_bytes}]));
      st.deletes = []; st.fmts = {}; st.labels = {}; st.hist = []; st.sel = null; st.selFree = null;
      api('minsize?disk=' + d.number).then((m) => { st.mins = m || {}; }).catch(() => {});
    }
    const sorted = () => [...st.items].sort((x, y) => x.off - y.off);
    const snapshot = () => { st.hist.push(JSON.stringify({items: st.items.map((i) => ({...i, p: undefined, pnum: i.p ? i.p.number : null})), deletes: st.deletes, fmts: st.fmts, labels: st.labels})); if (st.hist.length > 50) st.hist.shift(); };
    const byNum = Object.fromEntries(d.partitions.map((p) => [p.number, p]));
    const undo = () => {
      const s0 = st.hist.pop(); if (!s0) return;
      const o = JSON.parse(s0);
      st.items = o.items.map((i) => ({...i, p: i.pnum != null ? byNum[i.pnum] : null}));
      st.deletes = o.deletes; st.fmts = o.fmts; st.labels = o.labels; st.sel = null; st.selFree = null; render();
    };
    const name = (it) => it.isNew ? 'Neu: ' + (it.label || it.fs.toUpperCase()) : partName({...it.p, label: st.labels[it.num] != null ? st.labels[it.num] : it.p.label});
    const canResize = (it) => it.isNew || (it.p.fs === 'ntfs' && it.p.bitlocker !== 'locked');
    const minOf = (it) => it.isNew ? PMiB : (it.p.fs === 'ntfs' ? (st.mins[it.num] || it.p.size_bytes) : it.size);
    const neighbours = (it) => {
      const s = sorted().filter((x) => x !== it);
      let lo = PMiB, hi = limit;
      for (const x of s) { if (x.off + x.size <= it.off) lo = Math.max(lo, x.off + x.size); else if (x.off >= it.off + it.size) { hi = Math.min(hi, x.off); } }
      return {lo, hi};
    };
    // gaps of the layout (without one item, for moving it)
    const gaps = (skip) => {
      const out = []; let pos = PMiB;
      for (const x of sorted().filter((i) => i !== skip)) { if (x.off > pos) out.push({off: pos, size: x.off - pos}); pos = Math.max(pos, x.off + x.size); }
      if (limit > pos) out.push({off: pos, size: limit - pos});
      return out;
    };
    // Place it at about byte position "at": in the gap there; if the gap is
    // too small, push the following partitions to the right (or the earlier
    // ones to the left) as far as there is room.
    const placeAt = (it, at) => {
      const others = sorted().filter((x) => x !== it).map((x) => ({...x}));
      let off = alUp(Math.max(PMiB, Math.min(at - it.size / 2, limit - it.size)));
      const g = gaps(it).find((g0) => at >= g0.off && at < g0.off + g0.size) || gaps(it).find((g0) => off >= g0.off && off < g0.off + g0.size);
      if (g && g.size >= it.size) {
        off = Math.min(Math.max(off, alUp(g.off)), alDown(g.off + g.size - it.size));
        if (off >= g.off) return {[it.num]: {off, size: it.size}};
      }
      // insert before the partition under "at" and shift to the right
      const idx = others.findIndex((x) => x.off + x.size / 2 > at);
      const before = idx < 0 ? others : others.slice(0, idx), after = idx < 0 ? [] : others.slice(idx);
      off = alUp(before.length ? before[before.length - 1].off + before[before.length - 1].size : PMiB);
      const res = {[it.num]: {off, size: it.size}};
      let pos = off + it.size;
      for (const x of after) { const no = Math.max(x.off, alUp(pos)); res[x.num] = {off: no, size: x.size}; pos = no + x.size; }
      if (pos <= limit) return res;
      // no room to the right: shift the earlier ones to the left instead
      const r2 = {}; let end = idx < 0 ? limit : alDown(others[idx].off);
      const o2 = alDown(end - it.size); r2[it.num] = {off: o2, size: it.size}; end = o2;
      for (const x of [...before].reverse()) { const no = Math.min(x.off, alDown(end - x.size)); r2[x.num] = {off: no, size: x.size}; end = no; }
      if (end >= PMiB) return r2;
      return null;
    };
    const apply = (res) => { for (const it of st.items) if (res[it.num]) { it.off = res[it.num].off; it.size = res[it.num].size; } };
    const changed = (it) => it.isNew || !st.orig[it.num] || st.orig[it.num].off !== it.off || st.orig[it.num].size !== it.size;
    const pending = () => {
      const l = [];
      for (const n of st.deletes) l.push(`${partName(byNum[n])} löschen`);
      for (const it of sorted()) {
        if (it.isNew) { l.push(`Neue Partition ${gb(it.size)} ${it.fs.toUpperCase()} „${it.label}“ bei ${gb(it.off)}`); continue; }
        const o = st.orig[it.num];
        if (o.off !== it.off && o.size !== it.size) l.push(`${name(it)}: verschieben nach ${gb(it.off)}, Größe ${gb(o.size)} → ${gb(it.size)}`);
        else if (o.off !== it.off) l.push(`${name(it)}: verschieben nach ${gb(it.off)}`);
        else if (o.size !== it.size) l.push(`${name(it)}: Größe ${gb(o.size)} → ${gb(it.size)}`);
      }
      for (const [n, f] of Object.entries(st.fmts)) l.push(`${partName(byNum[n])} formatieren (${f.fs.toUpperCase()})`);
      for (const [n, lb] of Object.entries(st.labels)) l.push(`${partName(byNum[n])} umbenennen in „${lb}“`);
      return l;
    };
    const buildOps = () => {
      const ops = st.deletes.map((n) => ({op: 'delete', partition: n}));
      const lay = st.items.filter((i) => !i.isNew).map((i) => ({partition: i.num, offset_bytes: i.off, size_bytes: i.size}));
      if (st.items.some((i) => !i.isNew && changed(i))) ops.push({op: 'layout', layout: lay});
      for (const i of sorted()) if (i.isNew) ops.push({op: 'create', offset_bytes: i.off, size_bytes: i.size, fs: i.fs, label: i.label});
      for (const [n, f] of Object.entries(st.fmts)) ops.push({op: 'format', partition: Number(n), fs: f.fs, label: f.label});
      for (const [n, lb] of Object.entries(st.labels)) ops.push({op: 'label', partition: Number(n), label: lb});
      return ops;
    };

    // ---- the bar
    const barWrap = h('div', {style: 'position:relative;user-select:none'});
    const tip = h('div', {class: 'small', style: 'min-height:20px;color:#F28C1B'});
    const display = () => {
      // display widths: proportional, partitions at least 5 %, gaps under 8 MiB hidden
      const segs = []; let pos = PMiB;
      for (const it of sorted()) { if (it.off - pos >= 8 * PMiB) segs.push({free: true, off: pos, size: it.off - pos}); segs.push({it, off: it.off, size: it.size}); pos = it.off + it.size; }
      if (limit - pos >= 8 * PMiB) segs.push({free: true, off: pos, size: limit - pos});
      const raw = segs.map((s) => Math.max(s.size / limit * 100, s.free ? 4 : 8));
      const sum = raw.reduce((x, y) => x + y, 0);
      segs.forEach((s, i) => { s.pct = raw[i] / sum * 100; });
      return segs;
    };
    let segsNow = [];
    const drawBar = () => {
      segsNow = display();
      const bar = h('div', {style: 'display:flex;height:96px;border-radius:12px;overflow:hidden;gap:3px;background:#1B1E25'});
      for (const s of segsNow) {
        if (s.free) {
          const fsel = st.selFree && st.selFree.off === s.off;
          bar.appendChild(h('div', {'data-free': s.off, onclick: () => { st.selFree = {off: s.off, size: s.size}; st.sel = null; render(); },
            style: `flex:0 0 ${s.pct}%;background:repeating-linear-gradient(45deg,#2A2E38 0 8px,#232730 8px 16px);display:flex;flex-direction:column;justify-content:center;padding:0 10px;font-size:13px;color:#9AA0AC;overflow:hidden;white-space:nowrap;cursor:pointer;${fsel ? 'outline:3px solid #F28C1B;outline-offset:-3px' : ''}`},
            h('strong', {}, 'frei'), gb(s.size)));
          continue;
        }
        const it = s.it, p = it.p || {};
        const used = it.isNew || st.fmts[it.num] ? 0 : (p.used_bytes || 0);
        const fill = used && it.size ? Math.min(100, used / it.size * 100) : 0;
        const sel = st.sel === it.num;
        const color = changed(it) || st.fmts[it.num] || st.labels[it.num] != null ? '#7A5A12' : (kindColor[p.kind] || (it.isNew ? '#5B4A8F' : '#3A3F4B'));
        const block = h('div', {'data-num': it.num, style: `flex:0 0 ${s.pct}%;position:relative;background:${color};color:#fff;overflow:hidden;cursor:grab;${sel ? 'outline:3px solid #F28C1B;outline-offset:-3px' : ''}`});
        // fill level: darker part from the left = used
        if (fill) block.appendChild(h('div', {style: `position:absolute;left:0;top:0;bottom:0;width:${fill}%;background:rgba(255,255,255,.16);pointer-events:none`}));
        block.appendChild(h('div', {style: 'position:relative;padding:10px 14px;display:flex;flex-direction:column;gap:2px;font-size:13px;white-space:nowrap;pointer-events:none'},
          h('strong', {}, name(it)), `${gb(it.size)} · ${(st.fmts[it.num] ? st.fmts[it.num].fs : (it.fs || p.fs)) || '–'}`,
          used ? h('span', {style: 'opacity:.85'}, `${gb(used)} belegt (${Math.round(fill)} %)`) : (p.bitlocker === 'locked' ? h('span', {style: 'opacity:.85'}, 'BitLocker') : null)));
        if (canResize(it)) for (const side of ['l', 'r']) {
          block.appendChild(h('div', {'data-edge': side, title: 'Ziehen: Größe ändern',
            style: `position:absolute;top:22px;bottom:22px;${side === 'l' ? 'left' : 'right'}:2px;width:7px;border-radius:4px;cursor:ew-resize;background:rgba(255,255,255,.55)`}));
        }
        block.addEventListener('pointerdown', (e) => startDrag(e, it, e.target.dataset.edge));
        bar.appendChild(block);
      }
      put(barWrap, bar);
    };
    // ---- dragging
    const startDrag = (e, it, edge) => {
      e.preventDefault();
      const bar = barWrap.firstChild, rect = bar.getBoundingClientRect();
      const x0 = e.clientX, start = {off: it.off, size: it.size};
      const bpp = limit / rect.width; // bytes per pixel (true scale)
      const before = JSON.stringify(st.items.map((i) => [i.num, i.off, i.size]));
      let moved = false, ghost = null, target = null;
      const nb = neighbours(it), min = minOf(it);
      // byte position under the pointer, using the drawn (not linear) bar
      const byteAt = (cx) => {
        const x = cx - rect.left; let acc = 0;
        for (const s of segsNow) { const w = s.pct / 100 * rect.width; if (x < acc + w || s === segsNow[segsNow.length - 1]) return s.off + Math.max(0, Math.min(1, (x - acc) / w)) * s.size; acc += w; }
        return limit;
      };
      const move = (ev) => {
        const dx = ev.clientX - x0;
        if (!moved && Math.abs(dx) < 5) return;
        if (!moved) { snapshot(); moved = true; }
        if (edge === 'r') {
          it.size = Math.max(min, Math.min(alDown(start.size + dx * bpp), nb.hi - it.off));
          tip.textContent = `${name(it)}: ${gb(it.size)}` + (it.size === min && min > PMiB ? ' (kleiner geht nicht, belegt)' : '') + (it.size === nb.hi - it.off ? ' (bis zum Nachbarn)' : '');
          drawBar();
        } else if (edge === 'l') {
          const end = start.off + start.size;
          const off = Math.max(alUp(nb.lo), Math.min(alUp(start.off + dx * bpp), end - min));
          it.off = off; it.size = end - off;
          tip.textContent = `${name(it)}: Start ${gb(it.off)}, ${gb(it.size)}`;
          drawBar();
        } else {
          if (!ghost) {
            ghost = h('div', {style: `position:fixed;z-index:50;pointer-events:none;padding:10px 14px;border-radius:10px;background:#F28C1B;color:#111;font-weight:700;font-size:14px;box-shadow:0 8px 24px rgba(0,0,0,.4)`}, name(it) + ' · ' + gb(it.size));
            document.body.appendChild(ghost);
          }
          ghost.style.left = (ev.clientX + 12) + 'px'; ghost.style.top = (rect.top - 44) + 'px';
          const at = byteAt(ev.clientX);
          target = placeAt(it, at);
          tip.textContent = target ? `Ablegen bei ${gb(target[it.num].off)}` + (Object.keys(target).length > 1 ? ` · ${Object.keys(target).length - 1} andere Partition(en) rücken weiter` : '') : 'Hier ist kein Platz';
        }
      };
      const up = () => {
        window.removeEventListener('pointermove', move); window.removeEventListener('pointerup', up); window.removeEventListener('pointercancel', up);
        if (ghost) ghost.remove();
        if (!moved) { st.sel = it.num; st.selFree = null; render(); return; }
        if (!edge) { if (target) apply(target); else toast('Dort ist kein Platz', true); }
        if (JSON.stringify(st.items.map((i) => [i.num, i.off, i.size])) === before) st.hist.pop();
        tip.textContent = ''; st.sel = it.num; render();
      };
      window.addEventListener('pointermove', move); window.addEventListener('pointerup', up); window.addEventListener('pointercancel', up);
    };
    drawBar();

    const it = st.items.find((x) => x.num === st.sel);
    const gbIn = (v) => h('input', {type: 'number', step: '0.1', style: 'width:150px', value: (v / GB).toFixed(1)});
    const toBytes = (i) => Math.round(Number(i.value) * GB / PMiB) * PMiB;
    const exactDlg = () => {
      const nb = neighbours(it), min = minOf(it);
      const start = gbIn(it.off), size = gbIn(it.size);
      modal(h('h2', {}, name(it) + ': genau eingeben'),
        h('div', {class: 'soft small'}, `Platz zwischen den Nachbarn: ${gb(nb.lo)} bis ${gb(nb.hi)}. ` + (canResize(it) ? `Kleinste Größe: ${gb(min)}.` : 'Bei diesem Dateisystem geht nur Verschieben.')),
        h('div', {class: 'grid2'}, h('div', {}, h('div', {class: 'small mute'}, 'Start (GB ab Plattenanfang)'), start), h('div', {}, h('div', {class: 'small mute'}, 'Größe (GB)'), canResize(it) ? size : h('div', {class: 'v'}, gb(it.size)))),
        h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
          h('button', {class: 'btn pri', onclick: () => {
            const off = alUp(toBytes(start)), sz = canResize(it) ? toBytes(size) : it.size;
            if (off < nb.lo || off + sz > nb.hi) { toast('Passt nicht zwischen die Nachbarn', true); return; }
            if (sz < min) { toast('Kleiner als ' + gb(min) + ' geht nicht', true); return; }
            closeModal(); snapshot(); it.off = off; it.size = sz; render();
          }}, 'Übernehmen')));
    };
    const fsDlg = (title, onok, maxSize) => {
      const fs = h('select', {}, h('option', {value: 'ntfs'}, 'NTFS (Windows)'), h('option', {value: 'exfat'}, 'exFAT (USB, Austausch)'), h('option', {value: 'fat32'}, 'FAT32 (Startpartition, klein)'));
      const label = h('input', {placeholder: 'Bezeichnung', style: 'width:100%'});
      const size = maxSize ? gbIn(maxSize) : null;
      modal(h('h2', {}, title), maxSize ? h('div', {}, h('div', {class: 'small mute'}, `Größe (GB, höchstens ${gb(maxSize)})`), size) : null,
        h('div', {class: 'small mute'}, 'Dateisystem'), fs, h('div', {class: 'small mute'}, 'Bezeichnung'), label,
        h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
          h('button', {class: 'btn pri', onclick: () => { closeModal(); onok(fs.value, label.value.trim(), size ? Math.min(toBytes(size), alDown(maxSize)) : 0); }}, 'Übernehmen')));
    };
    const pend = pending();
    put(box,
      h('div', {class: 'row'}, ...disks.map((x) => h('button', {class: 'btn' + (x.number === st.disk ? ' pri' : ''), onclick: () => {
        if (pend.length && x.number !== st.disk) { toast('Erst die ausstehenden Änderungen ausführen oder verwerfen', true); return; }
        st.disk = x.number; st.items = null; render();
      }}, `Platte ${x.number} · ${x.model}`))),
      h('div', {class: 'card'}, h('div', {class: 'row between'}, h('div', {}, h('strong', {style: 'font-size:18px'}, diskTitle(d)), h('div', {class: 'mute small'}, diskSub(d))),
        h('div', {class: 'row'}, st.hist.length ? h('button', {class: 'btn', onclick: undo}, '↶ Rückgängig') : null, pend.length ? h('span', {class: 'chip off'}, pend.length + ' Änderung(en) ausstehend') : null)),
        barWrap, tip,
        h('div', {class: 'mute small'}, 'Block ziehen = verschieben (auch vor oder hinter eine andere Partition). Weiße Griffe am Rand ziehen = Größe ändern (NTFS und neue Partitionen). Heller Teil = belegt. Anklicken = weitere Aktionen.')),
      it ? h('div', {class: 'card'}, h('strong', {}, `${name(it)} · ${gb(it.size)} · ${(it.fs || (it.p && it.p.fs)) || '–'}` + (it.p && it.p.used_bytes ? ` · ${gb(it.p.used_bytes)} belegt` : '')),
        h('div', {class: 'row'},
          h('button', {class: 'btn', onclick: exactDlg}, 'Genau eingeben …'),
          it.isNew ? null : h('button', {class: 'btn', onclick: () => fsDlg('Formatieren: ' + name(it), (fs, label) => { snapshot(); st.fmts[it.num] = {fs, label}; render(); })}, 'Formatieren'),
          it.isNew || !['ntfs', 'fat32', 'exfat'].includes(it.p.fs) ? null : h('button', {class: 'btn', onclick: () => {
            const i = h('input', {value: it.p.label || '', style: 'width:100%'});
            modal(h('h2', {}, 'Umbenennen'), i, h('div', {class: 'row', style: 'justify-content:flex-end'}, h('button', {class: 'btn', onclick: closeModal}, 'Abbrechen'),
              h('button', {class: 'btn pri', onclick: () => { closeModal(); snapshot(); st.labels[it.num] = i.value.trim(); render(); }}, 'Übernehmen')));
          }}, 'Umbenennen'),
          h('button', {class: 'btn danger', onclick: () => { snapshot(); if (!it.isNew) { st.deletes.push(it.num); delete st.fmts[it.num]; delete st.labels[it.num]; } st.items = st.items.filter((x) => x !== it); st.sel = null; render(); }}, 'Löschen'))) : null,
      st.selFree ? h('div', {class: 'card'}, h('strong', {}, `Freier Bereich · ${gb(st.selFree.size)}`),
        h('div', {class: 'row'}, h('button', {class: 'btn pri', onclick: () => fsDlg('Neue Partition', (fs, label, size) => {
          if (size < PMiB) { toast('Zu klein', true); return; }
          snapshot();
          const n = ++st.newSeq;
          st.items.push({num: n, off: alUp(st.selFree.off), size: Math.min(size, alDown(st.selFree.off + st.selFree.size) - alUp(st.selFree.off)), isNew: true, fs, label, p: null});
          st.selFree = null; st.sel = n; render();
        }, st.selFree.size)}, 'Neue Partition anlegen'))) : null,
      pend.length ? h('div', {class: 'card scroll', style: 'max-height:150px'}, h('strong', {}, 'Ausstehend'), ...pend.map((x, i) => h('div', {class: 'soft small'}, `${i + 1}. ${x}`))) : null,
      h('div', {class: 'row', style: 'justify-content:flex-end;margin-top:auto'},
        h('button', {class: 'btn', disabled: !pend.length, onclick: () => { st.items = null; render(); }}, 'Alles verwerfen'),
        h('button', {class: 'btn pri', disabled: !pend.length, onclick: async () => {
          const r = {disk: d.number, serial: d.serial, ops: buildOps()};
          const c = await api('partitions/check', r).catch((e) => ({ok: false, error: e.message}));
          if (!c.ok) { toast(c.error, true); return; }
          const ok = await confirmDlg('Änderungen ausführen?', h('div', {}, h('div', {class: 'mute small'}, `${c.summary.length} Schritte, in dieser Reihenfolge:`), ...c.summary.map((x) => h('div', {}, '• ' + x)), ...c.warnings.map((w) => h('div', {class: 'warn', style: 'margin-top:8px'}, w)),
            h('div', {class: 'mute small', style: 'margin-top:8px'}, `${diskTitle(d)} · SN ${d.serial || 'unbekannt'}. Die alte Partitionstabelle wird gesichert.`)), 'Ausführen', c.warnings.length > 0);
          if (!ok) return;
          st.items = null;
          startJob({tool: 'partitions', parts: r});
        }}, 'Prüfen und ausführen')));
  })();
  return frame('Partitionen bearbeiten', box, 'Ziehen und ablegen · Änderungen werden erst mit „Prüfen und ausführen“ geschrieben · Esc = zurück');
};
