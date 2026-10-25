(function () {
  'use strict';

  const breakBtn = document.getElementById('break-btn');
  const connDot = document.getElementById('conn-dot');
  const connText = document.getElementById('conn-text');
  const serverUrlEl = document.getElementById('server-url');
  const statusTile = document.getElementById('status-tile');
  const statusValue = document.getElementById('status-value');
  const statusDetail = document.getElementById('status-detail');
  const atlasProposal = document.getElementById('atlas-proposal');
  const atlasSaid = document.getElementById('atlas-said');
  const eventsEl = document.getElementById('events');
  const eventCountEl = document.getElementById('event-count');
  const controlbarStatus = document.getElementById('controlbar-status');

  serverUrlEl.textContent = window.location.host;

  let eventCount = 0;
  const MAX_EVENTS = 500;

  function pad(n, w) {
    const s = String(n);
    return s.length >= w ? s : '0'.repeat(w - s.length) + s;
  }

  function formatTime(ts) {
    const d = ts ? new Date(ts) : new Date();
    return pad(d.getHours(), 2) + ':' +
      pad(d.getMinutes(), 2) + ':' +
      pad(d.getSeconds(), 2) + '.' +
      pad(d.getMilliseconds(), 3);
  }

  function pushEvent(opts) {
    const row = document.createElement('div');
    row.className = 'event';

    const t = document.createElement('span');
    t.className = 'event-time';
    t.textContent = formatTime(opts.ts);

    const src = document.createElement('span');
    src.className = 'event-source src-' + (opts.source || 'system');
    src.textContent = opts.source || 'system';

    const msg = document.createElement('span');
    msg.className = 'event-msg';
    if (opts.level) msg.classList.add('lvl-' + opts.level);
    msg.textContent = opts.message || '';

    row.append(t, src, msg);
    eventsEl.appendChild(row);

    while (eventsEl.children.length > MAX_EVENTS) {
      eventsEl.removeChild(eventsEl.firstChild);
    }

    eventsEl.scrollTop = eventsEl.scrollHeight;

    eventCount++;
    eventCountEl.textContent = '(' + eventCount + ')';
  }

  function setStatus(state, message) {
    statusTile.classList.remove(
      'healthy', 'degraded', 'self-healed',
      'live', 'standby', 'incident',
      'animate-pulse-subtle'
    );
    if (state) statusTile.classList.add(state);
    if (state === 'degraded') statusTile.classList.add('animate-pulse-subtle');
    statusValue.textContent = state || 'unknown';
    statusDetail.textContent = message || defaultDetail(state);
    controlbarStatus.textContent = 'stream status: ' + (state || 'unknown');
  }

  function defaultDetail(state) {
    if (state === 'healthy') return 'steady';
    if (state === 'degraded') return 'anomaly in flight; waiting on recovery';
    if (state === 'self-healed') return 'pipeline recovered; playback stable';
    return '';
  }

  function setProposal(tool, args) {
    atlasProposal.classList.remove('empty');
    const argStr = args && Object.keys(args).length
      ? '(' + JSON.stringify(args) + ')'
      : '()';
    atlasProposal.textContent = tool + argStr + ' | awaiting confirmation';
  }

  function clearProposal() {
    atlasProposal.classList.add('empty');
    atlasProposal.textContent = 'none';
  }

  function setAtlasSaid(text) {
    atlasSaid.textContent = text;
  }

  function handleEnvelope(data) {
    switch (data.kind) {
      case 'status': {
        setStatus(data.state, data.message);
        const level = data.state === 'degraded' ? 'warn'
          : data.state === 'self-healed' ? 'ok' : 'info';
        pushEvent({
          ts: data.ts,
          source: 'monitor',
          level: level,
          message: 'state=' + data.state + (data.message ? ' | ' + data.message : '')
        });
        break;
      }
      case 'event':
        pushEvent({
          ts: data.ts,
          source: data.source,
          level: data.level,
          message: data.message
        });
        break;
      case 'atlas-said':
        setAtlasSaid(data.text);
        pushEvent({
          ts: data.ts,
          source: 'atlas',
          message: 'said: ' + data.text
        });
        break;
      case 'atlas-proposed':
        setProposal(data.tool, data.args);
        pushEvent({
          ts: data.ts,
          source: 'atlas',
          message: 'proposed ' + data.tool
            + (data.args ? ' ' + JSON.stringify(data.args) : '')
        });
        break;
      case 'atlas-cleared':
        clearProposal();
        break;
      case 'mic-state':
        setMicChip(data.state);
        pushEvent({
          ts: data.ts,
          source: 'mic',
          level: 'info',
          message: 'mic ' + data.state + (data.message ? ' (' + data.message + ')' : '')
        });
        break;
    }
  }

  function connect() {
    const es = new EventSource('/events');
    es.addEventListener('open', function () {
      connDot.classList.remove('disconnected');
      connDot.classList.add('connected');
      connText.textContent = 'connected';
    });
    es.addEventListener('error', function () {
      connDot.classList.remove('connected');
      connDot.classList.add('disconnected');
      connText.textContent = 'reconnecting';
    });
    es.addEventListener('message', function (e) {
      let data;
      try { data = JSON.parse(e.data); }
      catch (err) { return; }
      handleEnvelope(data);
    });
  }
  connect();

  const micChip = document.getElementById('mic-chip');
  function setMicChip(state) {
    if (!micChip) return;
    const next = state === 'open' ? 'open' : 'closed';
    micChip.dataset.state = next;
    micChip.textContent = 'mic: ' + next;
  }

  function setupMic(pttEnabled) {
    const controls = document.getElementById('mic-controls');
    const btn = document.getElementById('talk-btn');
    if (!controls || !btn) return;

    if (!pttEnabled) {
      // Always-open mode: hide the hold-to-talk button but still
      // report mic state via the chip (half-duplex transitions are
      // silent server-side; chip shows the PTT view).
      controls.hidden = false;
      btn.hidden = true;
      setMicChip('open');
      return;
    }

    controls.hidden = false;
    btn.hidden = false;
    setMicChip('closed');

    let held = false;

    async function openMic() {
      if (held) return;
      held = true;
      btn.classList.add('held');
      btn.setAttribute('aria-pressed', 'true');
      try {
        await fetch('/mic/open', { method: 'POST' });
      } catch (err) {
        console.warn('/mic/open failed', err);
      }
    }
    async function closeMic() {
      if (!held) return;
      held = false;
      btn.classList.remove('held');
      btn.setAttribute('aria-pressed', 'false');
      try {
        await fetch('/mic/close', { method: 'POST' });
      } catch (err) {
        console.warn('/mic/close failed', err);
      }
    }

    btn.addEventListener('mousedown', function (e) {
      e.preventDefault();
      openMic();
    });
    btn.addEventListener('touchstart', function (e) {
      e.preventDefault();
      openMic();
    }, { passive: false });

    const releaseEvents = ['mouseup', 'mouseleave', 'touchend', 'touchcancel', 'blur'];
    releaseEvents.forEach(function (ev) {
      btn.addEventListener(ev, closeMic);
    });

    // Window-level failsafe: if the user drags off the button and
    // releases, the button's own mouseup never fires. Catch the
    // release on window instead.
    window.addEventListener('mouseup', closeMic);
    window.addEventListener('touchend', closeMic);
    // If the tab loses focus (switched apps mid-hold), release the mic.
    window.addEventListener('blur', closeMic);
  }

  function setupPlayer() {
    const section = document.getElementById('player-section');
    const video = document.getElementById('player');
    const statusChip = document.getElementById('player-status');
    if (!section || !video || !statusChip) return;

    const manifestURL = '/stream/index.m3u8';
    let hls = null;
    let pollTimer = null;

    function setPlayerStatus(label, variant) {
      statusChip.textContent = label;
      statusChip.classList.remove('live', 'warn');
      if (variant) statusChip.classList.add(variant);
    }

    function stopPolling() {
      if (pollTimer) {
        clearInterval(pollTimer);
        pollTimer = null;
      }
    }

    async function manifestReady() {
      try {
        const r = await fetch(manifestURL, { method: 'HEAD', cache: 'no-store' });
        return r.ok;
      } catch (err) {
        return false;
      }
    }

    function startPolling() {
      setPlayerStatus('waiting for publisher');
      if (pollTimer) return;
      pollTimer = setInterval(async function () {
        if (await manifestReady()) {
          stopPolling();
          attach();
        }
      }, 1500);
    }

    function attach() {
      if (window.Hls && window.Hls.isSupported()) {
        if (hls) { try { hls.destroy(); } catch (e) {} }
        hls = new window.Hls({
          lowLatencyMode: true,
          liveSyncDurationCount: 2,
          backBufferLength: 10,
          enableWorker: true,
        });
        hls.on(window.Hls.Events.MANIFEST_PARSED, function () {
          setPlayerStatus('live', 'live');
          video.play().catch(function () {});
        });
        hls.on(window.Hls.Events.ERROR, function (_event, data) {
          if (data && data.fatal) {
            setPlayerStatus('reconnecting', 'warn');
            try { hls.destroy(); } catch (e) {}
            hls = null;
            setTimeout(startPolling, 1000);
          }
        });
        hls.loadSource(manifestURL);
        hls.attachMedia(video);
      } else if (video.canPlayType('application/vnd.apple.mpegurl')) {
        video.src = manifestURL;
        video.addEventListener('loadedmetadata', function () {
          setPlayerStatus('live', 'live');
        });
        video.addEventListener('error', function () {
          setPlayerStatus('reconnecting', 'warn');
          setTimeout(startPolling, 1000);
        });
      } else {
        setPlayerStatus('browser cannot play HLS', 'warn');
      }
    }

    fetch('/config', { cache: 'no-store' })
      .then(function (r) { return r.json(); })
      .then(function (cfg) {
        if (!cfg || !cfg.ingest) {
          section.hidden = true;
          return;
        }
        section.hidden = false;
        (async function () {
          if (await manifestReady()) attach();
          else startPolling();
        })();
      })
      .catch(function () {
        section.hidden = true;
      });
  }
  setupPlayer();

  // Mic hold-to-talk setup, driven by /config.ptt.
  fetch('/config', { cache: 'no-store' })
    .then(function (r) { return r.json(); })
    .then(function (cfg) { setupMic(cfg && cfg.ptt === true); })
    .catch(function () { /* leave controls hidden */ });

  breakBtn.addEventListener('click', async function () {
    breakBtn.disabled = true;
    const original = breakBtn.textContent;
    breakBtn.textContent = 'Breaking...';
    try {
      const res = await fetch('/anomaly', { method: 'POST' });
      if (!res.ok && res.status !== 204) {
        console.warn('/anomaly returned', res.status);
      }
    } catch (err) {
      console.warn('/anomaly failed', err);
    } finally {
      setTimeout(function () {
        breakBtn.disabled = false;
        breakBtn.textContent = original;
      }, 2500);
    }
  });
})();
