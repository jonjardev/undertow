import { Player } from './player.js';

const $ = (id) => document.getElementById(id);
const ICON = { play: 'M3 1.5v13l11-6.5z', pause: 'M3 2h3.5v12H3zM9.5 2H13v12H9.5z', prev: 'M2 2h2.5v12H2zM14 2v12L5 8z', next: 'M11.500 2H14v12h-2.500zM2 2v12l9-6z' };

function h(tag, props = {}, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k in el) el[k] = v;
    else el.setAttribute(k, v);
  }
  el.append(...kids);
  return el;
}
function setIcon(button, name, label) {
  if (button.dataset.icon === name && button.ariaLabel === label) return;
  button.dataset.icon = name;
  button.ariaLabel = label;
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg');
  svg.setAttribute('viewBox', '0 0 16 16');
  svg.setAttribute('aria-hidden', 'true');
  const p = document.createElementNS(ns, 'path');
  p.setAttribute('d', ICON[name]);
  svg.append(p);
  button.replaceChildren(svg);
}
export const clock = (s) => `${Math.floor(s / 60)}:${String(Math.floor(s % 60)).padStart(2, '0')}`;
// Measured rates sit a little above the nominal 64/128/256, so show the nominal one.
const rung = (bps) => `${Math.round(bps / 64000) * 64} kbps`;
const plural = (n, word) => `${n.toLocaleString()} ${word}${n === 1 ? '' : 's'}`;

async function api(path, body) {
  let res;
  try {
    res = await fetch('/api/v1' + path, body === undefined ? {} : { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
  } catch {
    throw new Error('Could not reach the server. Check your connection and try again.');
  }
  const data = res.status === 204 ? null : await res.json().catch(() => null);
  if (!res.ok) throw Object.assign(new Error(data?.error?.message ?? 'Something went wrong. Please try again.'), { code: data?.error?.code });
  return data;
}

/* ---------- drawing ---------- */

const colors = () => {
  const c = getComputedStyle(document.documentElement);
  return { wave: c.getPropertyValue('--wave'), accent: c.getPropertyValue('--accent') };
};
function fit(canvas) {
  const r = devicePixelRatio || 1, w = canvas.clientWidth, ht = canvas.clientHeight;
  if (canvas.width !== Math.round(w * r)) canvas.width = Math.round(w * r);
  if (canvas.height !== Math.round(ht * r)) canvas.height = Math.round(ht * r);
  const g = canvas.getContext('2d');
  g.setTransform(r, 0, 0, r, 0, 0);
  g.clearRect(0, 0, w, ht);
  return [g, w, ht];
}
function drawWave(canvas, peaks, played) {
  const [g, w, ht] = fit(canvas);
  if (!w) return;
  const c = colors(), bars = Math.floor(w / 3), base = ht * 0.7;
  for (let i = 0; i < bars; i++) {
    const lo = Math.floor(i * peaks.length / bars), hi = Math.max(lo + 1, Math.floor((i + 1) * peaks.length / bars));
    let p = 0;
    for (let j = lo; j < hi; j++) p = Math.max(p, peaks[j]);
    const up = Math.max(1, p / 100 * base);
    g.fillStyle = (i + 0.5) / bars < played ? c.accent : c.wave;
    g.globalAlpha = 1;
    g.fillRect(i * 3, base - up, 2, up);
    g.globalAlpha = 0.4;
    g.fillRect(i * 3, base + 1, 2, up * 0.4);
  }
}
// The cover is the track itself: its waveform wrapped around a circle.
function drawCover(canvas, track) {
  const [g, w, ht] = fit(canvas);
  let hash = 0;
  for (const ch of track.id) hash = (hash * 31 + ch.charCodeAt(0)) >>> 0;
  const hue = hash % 360, peaks = track.peaks.length ? track.peaks : [0];
  g.fillStyle = `hsl(${hue} 45% 22%)`;
  g.fillRect(0, 0, w, ht);
  g.translate(w / 2, ht / 2);
  g.strokeStyle = `hsl(${(hue + 40) % 360} 75% 72%)`;
  g.lineWidth = Math.max(1, w / 110);
  g.lineCap = 'round';
  const n = 90, r0 = w * 0.14;
  for (let i = 0; i < n; i++) {
    const p = peaks[Math.floor(i * peaks.length / n)] / 100, a = i / n * 2 * Math.PI - Math.PI / 2, r1 = r0 + 1 + p * w * 0.28;
    g.beginPath();
    g.moveTo(Math.cos(a) * r0, Math.sin(a) * r0);
    g.lineTo(Math.cos(a) * r1, Math.sin(a) * r1);
    g.stroke();
  }
}

/* ---------- track rows ---------- */

const rows = new Map(); // track id -> Row
const resized = new ResizeObserver((entries) => entries.forEach((e) => e.target.redraw?.()));

class Row {
  constructor(track) {
    this.el = h('li', { className: 'track' });
    this.comments = null;
    this.set(track);
  }
  set(track) {
    this.track = track;
    this.cover = h('canvas', { className: 'cover' });
    this.cover.redraw = () => drawCover(this.cover, track);
    resized.observe(this.cover);
    const names = h('div', {}, h('h2', {}, track.title), h('p', {}, track.artist));
    if (track.status !== 'ready') {
      const msg = track.status === 'failed' ? track.error : 'Preparing this track for streaming…';
      this.el.replaceChildren(this.cover, h('div', { className: 'body' }, h('div', { className: 'head' }, names), h('p', { className: `state ${track.status}` }, msg)));
      return;
    }
    this.button = h('button', { className: 'icon main', onclick: () => toggle(track) });
    this.canvas = h('canvas');
    this.canvas.redraw = () => this.draw();
    resized.observe(this.canvas);
    this.wave = h('div', {
      className: 'wave', tabIndex: 0, role: 'slider', 'aria-label': `Position in ${track.title}`, 'aria-valuemin': 0, 'aria-valuemax': Math.round(track.duration_ms / 1000),
      onclick: (e) => {
        const r = this.wave.getBoundingClientRect();
        seekTo(track, (e.clientX - r.left) / r.width * track.duration_ms / 1000);
      },
      onkeydown: (e) => {
        const step = { ArrowRight: 5, ArrowUp: 5, ArrowLeft: -5, ArrowDown: -5 }[e.key];
        if (step) { e.preventDefault(); seekTo(track, this.position() + step); }
        if (e.key === ' ' || e.key === 'Enter') { e.preventDefault(); toggle(track); }
      },
    }, this.canvas);
    this.marks = h('div', { className: 'marks', 'aria-hidden': 'true' });
    this.live = h('p', { className: 'live' });
    this.plays = h('span');
    this.commentsButton = h('button', { className: 'link', ariaExpanded: 'false', onclick: () => this.togglePanel() });
    this.panel = h('div', { className: 'comments', hidden: true });
    this.counts();
    this.el.replaceChildren(this.cover, h('div', { className: 'body' },
      h('div', { className: 'head' }, this.button, names), this.wave, this.marks, this.live,
      h('div', { className: 'meta' }, h('span', { className: 'time' }, clock(track.duration_ms / 1000)), this.plays, this.commentsButton), this.panel));
    this.draw();
    if (track.comments) this.loadComments();
  }
  counts() {
    this.plays.textContent = plural(this.track.plays, 'play');
    this.commentsButton.textContent = this.track.comments ? plural(this.track.comments, 'comment') : 'Add a comment';
  }
  position() { return player.track?.id === this.track.id ? player.time : 0; }
  draw() {
    if (this.track.status !== 'ready') return;
    const t = this.position(), current = player.track?.id === this.track.id;
    drawWave(this.canvas, this.track.peaks, t * 1000 / this.track.duration_ms);
    this.wave.setAttribute('aria-valuenow', Math.round(t));
    this.wave.setAttribute('aria-valuetext', `${clock(t)} of ${clock(this.track.duration_ms / 1000)}`);
    const playing = current && player.playing;
    setIcon(this.button, playing ? 'pause' : 'play', `${playing ? 'Pause' : 'Play'} ${this.track.title}`);
    // Show each comment for four seconds as playback passes it.
    const shown = current ? this.comments?.findLast((c) => c.at_ms / 1000 <= t && t < c.at_ms / 1000 + 4) : null;
    if (shown !== this.shown) {
      this.shown = shown;
      this.live.replaceChildren(...(shown ? [h('b', {}, shown.author), ' ' + shown.body] : []));
      [...this.marks.children].forEach((m, i) => m.classList.toggle('on', this.comments[i] === shown));
    }
  }
  async loadComments() {
    try {
      this.comments = (await api(`/tracks/${this.track.id}/comments`)).comments;
    } catch { return; } // the count still shows; opening the panel tries again
    this.marks.replaceChildren(...this.comments.map((c) => {
      const m = h('i', { title: `${c.author}: ${c.body}` });
      m.style.left = `${c.at_ms / this.track.duration_ms * 100}%`;
      return m;
    }));
    this.shown = undefined;
    this.list?.replaceChildren(...this.comments.map((c) => h('li', {},
      h('button', { className: 'link time', ariaLabel: `Play from ${clock(c.at_ms / 1000)}`, onclick: () => seekTo(this.track, c.at_ms / 1000) }, clock(c.at_ms / 1000)),
      h('span', {}, h('b', {}, c.author), ' ' + c.body))));
    this.draw();
  }
  togglePanel() {
    if (!this.list) {
      this.list = h('ul');
      const error = h('p', { className: 'error', role: 'alert' });
      const form = h('form', {
        onsubmit: async (e) => {
          e.preventDefault();
          const author = form.elements.author.value, body = form.elements.body.value;
          const send = form.querySelector('button');
          send.disabled = true;
          error.textContent = '';
          try {
            await api(`/tracks/${this.track.id}/comments`, { author, body, at_ms: Math.min(this.track.duration_ms, Math.floor(this.position() * 1000)) });
            form.elements.body.value = '';
            this.track.comments++;
            this.counts();
            await this.loadComments();
          } catch (err) { error.textContent = err.message; }
          send.disabled = false;
        },
      },
      h('input', { name: 'author', placeholder: 'Your name', ariaLabel: 'Your name', maxLength: 40, required: true }),
      h('input', { name: 'body', placeholder: 'Comment at the current moment', ariaLabel: 'Comment', maxLength: 280, required: true }),
      h('button', {}, 'Comment'));
      this.panel.append(this.list, form, error);
      this.loadComments();
    }
    this.panel.hidden = !this.panel.hidden;
    this.commentsButton.ariaExpanded = String(!this.panel.hidden);
  }
}

/* ---------- feed ---------- */

let cursor = '';
async function loadPage() {
  $('feed-note').textContent = rows.size ? '' : 'Loading tracks…';
  try {
    const page = await api(`/tracks?cursor=${encodeURIComponent(cursor)}`);
    for (const t of page.tracks) if (!rows.has(t.id)) addRow(t, false);
    cursor = page.next_cursor;
    $('more').hidden = !cursor;
    $('feed-note').textContent = rows.size ? '' : 'No tracks yet. Upload one to hear it here.';
  } catch (err) {
    $('feed-note').textContent = err.message;
    $('more').textContent = 'Try again';
    $('more').hidden = false;
    return;
  }
  $('more').textContent = 'Load more';
}
function addRow(track, first) {
  const row = new Row(track);
  rows.set(track.id, row);
  first ? $('feed').prepend(row.el) : $('feed').append(row.el);
  if (track.status === 'processing') watch(row);
}
async function watch(row) {
  let wait = 500;
  while (row.track.status === 'processing') {
    await new Promise((r) => setTimeout(r, wait));
    wait = Math.min(wait * 1.5, 5000);
    try {
      const t = await api(`/tracks/${row.track.id}`);
      if (t.status !== 'processing') row.set(t);
    } catch { /* keep trying, more slowly */ }
  }
}

/* ---------- player ---------- */

const player = new Player({ api, onchange: render, onplaycounted: (t) => { t.plays++; rows.get(t.id)?.counts(); }, onended: () => skip(1) });

const toggle = (track) => (player.track?.id === track.id ? player.toggle() : player.load(track));
const seekTo = (track, t) => (player.track?.id === track.id ? player.seek(t) : player.load(track, t));
function skip(step) {
  const order = [...$('feed').children].map((el) => [...rows.values()].find((r) => r.el === el).track).filter((t) => t.status === 'ready');
  const next = order[order.findIndex((t) => t.id === player.track?.id) + step];
  if (next) player.load(next);
}

let lastRow;
function render() {
  const t = player.track;
  if (!t) return;
  const row = rows.get(t.id);
  if (lastRow && lastRow !== row) lastRow.draw();
  lastRow = row;
  row?.draw();
  $('player').hidden = false;
  $('now-title').textContent = t.title;
  $('now-artist').textContent = t.artist;
  $('elapsed').textContent = clock(player.time);
  $('total').textContent = clock(t.duration_ms / 1000);
  $('seek').value = player.time * 1e6 / t.duration_ms;
  $('seek').setAttribute('aria-valuetext', clock(player.time));
  setIcon($('toggle'), player.playing ? 'pause' : 'play', player.playing ? 'Pause' : 'Play');
  $('player-note').textContent = player.error;
  $('player-note').hidden = !player.error;
  renderQuality();
  if (!$('details').hidden) renderDetails();
}
function renderQuality() {
  const names = player.levels.map((l) => rung(l.bitrate)), key = names.join();
  if ($('quality').dataset.key === key) return;
  $('quality').dataset.key = key;
  $('quality').replaceChildren(h('option', { value: -1 }, 'Auto'), ...names.map((n, i) => h('option', { value: i }, n)));
  $('quality').value = player.quality;
  $('quality').parentElement.hidden = !names.length;
}
function renderDetails() {
  const s = player.stats(), strip = $('segments');
  if (strip.children.length !== s.segments.length) strip.replaceChildren(...s.segments.map(() => h('i')));
  [...strip.children].forEach((el, i) => { el.className = (s.segments[i] === undefined ? '' : `q${s.segments[i]}`) + (i === s.here ? ' here' : ''); });
  const kbps = (b) => `${Math.round(b / 1000).toLocaleString()} kbps`;
  const show = {
    'Playing now': s.playing ? rung(s.playing) : '–',
    'Connection estimate': s.bandwidth ? (s.bandwidth > 1e6 ? `${(s.bandwidth / 1e6).toFixed(1)} Mbps` : kbps(s.bandwidth)) : '–',
    'Buffered ahead': `${s.ahead.toFixed(1)} s`,
    'Time to first sound': s.startup ? `${Math.round(s.startup)} ms` : '–',
    'Stalls': s.rebuffers,
    'Audio downloaded': `${(s.bytes / 1e6).toFixed(2)} MB`,
    'Track loudness': `${player.track.loudness_lufs.toFixed(1)} LUFS`,
    'Loudness adjustment': `${s.gain.toFixed(1)} dB`,
    'Links renewed': s.renewals,
  };
  if (!$('stats').children.length) $('stats').append(...Object.keys(show).map((k) => h('div', {}, h('dt', {}, k), h('dd'))));
  Object.values(show).forEach((v, i) => { $('stats').children[i].lastChild.textContent = v; });
}

setIcon($('prev'), 'prev', 'Previous track');
setIcon($('next'), 'next', 'Next track');
$('toggle').onclick = () => player.toggle();
$('prev').onclick = () => (player.time > 3 ? player.seek(0) : skip(-1));
$('next').onclick = () => skip(1);
$('seek').oninput = (e) => player.seek(e.target.value / 1e6 * player.track.duration_ms);
$('volume').oninput = (e) => player.setVolume(e.target.value / 100);
$('quality').onchange = (e) => player.setQuality(Number(e.target.value));
$('show-details').onclick = (e) => {
  $('details').hidden = !$('details').hidden;
  e.target.ariaExpanded = String(!$('details').hidden);
  render();
};
$('more').onclick = loadPage;
matchMedia('(prefers-color-scheme: dark)').addEventListener('change', () => rows.forEach((r) => r.draw()));

// Keep the last track reachable above the player, whatever its height.
new ResizeObserver(() => { document.body.style.paddingBottom = `${$('player').offsetHeight + 24}px`; }).observe($('player'));

/* ---------- upload ---------- */

const dialog = $('upload'), form = dialog.querySelector('form'), bar = form.querySelector('progress'), uploadError = form.querySelector('.error');
let request;
$('open-upload').onclick = () => { uploadError.textContent = ''; dialog.showModal(); };
form.querySelector('[value=cancel]').onclick = () => dialog.close();
dialog.addEventListener('close', () => request?.abort());
form.elements.file.onchange = (e) => {
  const name = e.target.files[0]?.name.replace(/\.[^.]+$/, '').replaceAll('_', ' ');
  if (name && !form.elements.title.value) form.elements.title.value = name;
};
form.onsubmit = (e) => {
  e.preventDefault();
  const submit = form.querySelector('.primary'), data = new FormData();
  for (const k of ['title', 'artist', 'file']) data.append(k, k === 'file' ? form.elements.file.files[0] : form.elements[k].value);
  // XMLHttpRequest, because fetch cannot report upload progress.
  const xhr = request = new XMLHttpRequest();
  xhr.open('POST', '/api/v1/tracks');
  xhr.responseType = 'json';
  xhr.upload.onprogress = (p) => { if (p.lengthComputable) bar.value = p.loaded / p.total; };
  xhr.onload = () => {
    if (xhr.status !== 202) { uploadError.textContent = xhr.response?.error?.message ?? 'The upload failed. Please try again.'; return; }
    addRow(xhr.response, true);
    $('feed-note').textContent = '';
    form.reset();
    dialog.close();
  };
  xhr.onerror = () => { uploadError.textContent = 'The upload was interrupted. Check your connection and try again.'; };
  xhr.onloadend = () => { submit.disabled = false; bar.hidden = true; request = null; };
  submit.disabled = true;
  uploadError.textContent = '';
  bar.value = 0;
  bar.hidden = false;
  xhr.send(data);
};

loadPage();
