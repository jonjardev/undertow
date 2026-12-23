// Player owns the audio element, hls.js and everything measured about playback.
// It knows nothing about the page; it calls onchange when there is news.

const Hls = window.Hls;

export class Player {
  audio = new Audio();
  track = null;
  error = '';
  levels = [];
  quality = -1; // -1 lets hls.js choose
  #hls = null;
  #session = null; // reset for every track
  #volume = 0.8;
  #estimate = 100_000; // bits per second, replaced by a measurement after the first track

  constructor({ api, onchange, onplaycounted, onended }) {
    this.api = api;
    this.onchange = onchange;
    this.onplaycounted = onplaycounted;
    const a = this.audio;
    for (const e of ['play', 'pause', 'seeked', 'progress']) a.addEventListener(e, onchange);
    a.addEventListener('timeupdate', () => { this.#listen(); onchange(); });
    a.addEventListener('playing', () => {
      const s = this.#session;
      s.startup ??= performance.now() - s.clicked;
      onchange();
    });
    a.addEventListener('waiting', () => {
      // Waiting at the start or after a seek is expected; mid-track is a stall.
      if (this.#session.startup !== undefined && !a.seeking) this.#session.rebuffers++;
    });
    a.addEventListener('ended', () => { this.#report(); onended(); });
    a.addEventListener('error', () => { if (!this.#hls) this.#fail(); });
    addEventListener('pagehide', () => this.#report());
    navigator.mediaSession?.setActionHandler('previoustrack', () => this.seek(0));
    navigator.mediaSession?.setActionHandler('nexttrack', onended);
  }

  get time() { return this.#session?.pending ?? this.audio.currentTime; }
  get playing() { return !this.audio.paused; }

  async load(track, at = 0) {
    this.#report();
    if (this.#session?.bytes) this.#estimate = this.#hls?.bandwidthEstimate || this.#estimate;
    this.#hls?.destroy();
    this.#hls = null;
    this.audio.pause();
    this.track = track;
    this.error = '';
    const s = this.#session = { track, clicked: performance.now(), pending: at, heard: 0, last: null, rebuffers: 0, bytes: 0, renewals: 0, segments: [], gain: 0 };
    this.onchange();
    try {
      const stream = await this.api(`/tracks/${track.id}/streams`, {});
      if (s !== this.#session) return; // another track was chosen meanwhile
      s.stream = stream.id;
      this.#grant(s, stream);
    } catch (err) {
      if (s === this.#session) this.#fail(err.message);
      return;
    }
    s.gain = s.grant.gain_db;
    this.#applyVolume();
    if (navigator.mediaSession) navigator.mediaSession.metadata = new MediaMetadata({ title: track.title, artist: track.artist });
    if (Hls?.isSupported()) this.#attach(s, at);
    else { // iOS before ManagedMediaSource plays HLS itself
      this.audio.src = s.grant.hls_url;
      this.audio.currentTime = at;
      s.pending = null;
    }
    this.audio.play().catch((err) => { if (err.name === 'NotAllowedError') this.onchange(); });
  }

  #attach(s, at) {
    const original = s.prefix;
    const hls = this.#hls = new Hls({
      startPosition: at,
      // Enough to ride out a tunnel, little enough to waste on a skip. Both are
      // needed: on its own the first is a minimum, and whole tracks get fetched.
      maxBufferLength: 30,
      maxMaxBufferLength: 30,
      // hls.js normally downloads one segment only to time it, then discards it.
      // Instead, start at the lowest bitrate and play that very segment. From
      // the second track on, start from the speed already measured.
      testBandwidth: false,
      abrEwmaDefaultEstimate: this.#estimate,
      // Signed links expire. Playlists hold relative URLs under the first
      // prefix, so swap in the current one per request. Playback never stops.
      xhrSetup: async (xhr, url) => {
        if (performance.now() > s.renewAt) await this.#renew(s);
        xhr.open('GET', url.replace(original, s.prefix), true);
      },
    });
    const E = Hls.Events;
    hls.on(E.MANIFEST_PARSED, () => { this.levels = hls.levels; hls.nextLevel = this.quality; this.onchange(); });
    hls.on(E.LEVEL_LOADED, (_, d) => { s.segments.length = d.details.fragments.length; s.starts = d.details.fragments.map((f) => f.start); this.onchange(); });
    hls.on(E.FRAG_LOADED, (_, d) => { s.bytes += d.frag.stats.loaded; });
    hls.on(E.FRAG_BUFFERED, (_, d) => { if (d.frag.sn !== 'initSegment') s.segments[d.frag.sn] = d.frag.level; this.onchange(); });
    hls.on(E.ERROR, async (_, d) => {
      if (d.response?.code === 403 && !s.retried403) {
        s.retried403 = true;
        await this.#renew(s);
        if (hls === this.#hls) hls.startLoad(this.audio.currentTime);
      } else if (d.fatal) this.#fail();
    });
    this.audio.addEventListener('loadeddata', () => { if (s === this.#session) { s.pending = null; this.onchange(); } }, { once: true });
    hls.loadSource(s.grant.hls_url);
    hls.attachMedia(this.audio);
  }

  #grant(s, stream) {
    s.grant = stream;
    s.prefix = stream.hls_url.replace(/\/master\.m3u8$/, '');
    s.renewAt = performance.now() + stream.expires_in * 1000 * 0.8;
  }
  // Requests can overlap, so they share a single renewal.
  #renew(s) {
    return s.renewing ??= this.api(`/tracks/${s.track.id}/streams`, {})
      .then((stream) => { this.#grant(s, stream); s.renewals++; s.retried403 = false; }, () => {})
      .finally(() => { s.renewing = null; });
  }

  toggle() {
    if (this.error) this.load(this.track, this.time);
    else if (this.audio.paused) this.audio.play().catch(() => {});
    else this.audio.pause();
  }
  seek(t) {
    t = Math.max(0, Math.min(t, this.track.duration_ms / 1000 - 0.1));
    if (this.#session.pending !== null) { this.load(this.track, t); return; }
    this.audio.currentTime = t;
    if (this.audio.paused) this.audio.play().catch(() => {});
    this.onchange();
  }
  setVolume(v) { this.#volume = v; this.#applyVolume(); }
  #applyVolume() { this.audio.volume = this.#volume * 10 ** ((this.#session?.gain ?? 0) / 20); }
  setQuality(level) {
    this.quality = level;
    // nextLevel replaces audio already buffered, so the change is heard soon.
    if (this.#hls) this.#hls.nextLevel = level;
  }

  // Count real listening: skipping ahead does not add to it.
  #listen() {
    const s = this.#session, t = this.audio.currentTime;
    if (s.last !== null && t > s.last && t - s.last < 1.5) s.heard += t - s.last;
    s.last = t;
    s.countAt ??= Math.min(30, this.track.duration_ms / 2000) + 0.5;
    if (!s.counted && s.heard >= s.countAt) {
      s.counted = true;
      const track = this.track;
      this.api(`/streams/${s.stream}/play`, {}).then(() => this.onplaycounted(track), () => { s.counted = false; s.countAt = s.heard + 5; });
    }
  }
  #report() {
    const s = this.#session;
    if (!s?.startup || s.reported) return;
    s.reported = true;
    navigator.sendBeacon('/api/v1/qoe', new Blob([JSON.stringify({ startup_ms: Math.round(s.startup), rebuffers: s.rebuffers })], { type: 'application/json' }));
  }
  #fail(message = 'This track stopped loading. Press play to try again.') {
    this.audio.pause();
    this.error = message;
    this.onchange();
  }

  stats() {
    const s = this.#session, a = this.audio, h = this.#hls;
    let ahead = 0;
    for (let i = 0; i < a.buffered.length; i++) if (a.buffered.start(i) <= a.currentTime + 0.1 && a.currentTime < a.buffered.end(i)) ahead = a.buffered.end(i) - a.currentTime;
    const here = s.starts?.findLastIndex((t) => t <= this.time);
    return {
      ...s, ahead, here,
      segments: Array.from(s.segments),
      bandwidth: h?.bandwidthEstimate,
      playing: h?.levels[h.currentLevel]?.bitrate,
    };
  }
}
