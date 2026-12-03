// WebRTC LAN-only live view player and Live Grid view.

function waitForIceGathering(pc, timeoutMs = 1500, signal = null) {
  if (pc.iceGatheringState === 'complete' || (signal && signal.aborted)) {
    return Promise.resolve();
  }
  return new Promise((resolve) => {
    let settled = false;
    const finish = () => {
      if (settled) return;
      settled = true;
      pc.removeEventListener('icegatheringstatechange', onState);
      if (signal) signal.removeEventListener('abort', finish);
      clearTimeout(timer);
      resolve();
    };
    const onState = () => {
      if (pc.iceGatheringState === 'complete') {
        finish();
      }
    };
    const timer = setTimeout(finish, timeoutMs);
    pc.addEventListener('icegatheringstatechange', onState);
    if (signal) signal.addEventListener('abort', finish, { once: true });
  });
}

function formatLiveError(err, hasB) {
  const status = err && err.status;
  const msg = (err && err.message) ? err.message : 'Live stream unavailable';
  if (status === 429) {
    return 'Viewer limit reached (429). Close another live viewer and retry.';
  }
  if (hasB) {
    return 'Stream uses B-frames (unsupported in browser WebRTC). Disable B-frames on camera or view recordings.';
  }
  if (status === 503) {
    return `Live stream unavailable (503): ${msg}`;
  }
  return msg;
}

export function createLiveSession(ctx, camera, videoEl, overlayEl, options = {}) {
  const { el, clearEl } = ctx;
  let pc = null;
  let closed = false;
  let stream = null;
  let attemptController = null;

  videoEl.autoplay = true;
  videoEl.playsInline = true;
  videoEl.muted = options.muted !== false;

  function hasBFrames() {
    const liveSt = typeof ctx.getCameraStatus === 'function' ? ctx.getCameraStatus(camera.id) : null;
    const st = liveSt || (camera && camera.status) || null;
    return !!(st && st.has_b_frames);
  }

  function showOverlay(text, allowRetry = false) {
    if (!overlayEl) return;
    clearEl(overlayEl);
    overlayEl.classList.remove('hidden');
    overlayEl.appendChild(el('div', { text }));
    if (allowRetry && !closed && !hasBFrames()) {
      overlayEl.appendChild(el('button', {
        type: 'button',
        className: 'small',
        text: 'Retry',
        onclick: () => start(),
      }));
    }
  }

  function hideOverlay() {
    if (!overlayEl) return;
    overlayEl.classList.add('hidden');
    clearEl(overlayEl);
  }

  function closePeer() {
    if (attemptController) {
      try {
        attemptController.abort();
      } catch (_) {}
      attemptController = null;
    }
    if (pc) {
      pc.ontrack = null;
      pc.onconnectionstatechange = null;
      pc.oniceconnectionstatechange = null;
      try {
        pc.close();
      } catch {
        // Ignore close errors during teardown.
      }
      pc = null;
    }
    try {
      videoEl.pause();
    } catch (_) {}
    if (videoEl.srcObject) {
      videoEl.srcObject = null;
    }
    stream = null;
  }

  async function start() {
    if (closed) return;
    closePeer();

    if (hasBFrames()) {
      showOverlay('B-frames detected on stream — WebRTC live view is unsupported by browsers.', false);
      return;
    }

    if (typeof RTCPeerConnection === 'undefined') {
      showOverlay('WebRTC is not supported in this browser.', false);
      return;
    }

    showOverlay('Connecting live stream...', false);

    const controller = typeof AbortController !== 'undefined' ? new AbortController() : null;
    attemptController = controller;
    let activePC = null;

    try {
      pc = new RTCPeerConnection({ iceServers: [] });
      activePC = pc;
      stream = new MediaStream();

      activePC.addTransceiver('video', { direction: 'recvonly' });
      activePC.addTransceiver('audio', { direction: 'recvonly' });

      activePC.ontrack = (event) => {
        if (closed || pc !== activePC) return;
        const incoming = (event.streams && event.streams[0]) ? event.streams[0] : null;
        if (incoming) {
          videoEl.srcObject = incoming;
        } else {
          stream.addTrack(event.track);
          videoEl.srcObject = stream;
        }
        hideOverlay();
        videoEl.play().catch(() => {});
      };

      activePC.onconnectionstatechange = () => {
        if (closed || pc !== activePC) return;
        const state = activePC.connectionState;
        if (state === 'connected') {
          hideOverlay();
        } else if (state === 'failed' || state === 'closed') {
          if (state === 'failed') {
            closePeer();
          }
          const hasB = hasBFrames();
          showOverlay(
            hasB
              ? 'Stream uses B-frames (unsupported in browser WebRTC). Disable B-frames on camera or view recordings.'
              : `WebRTC connection ${state}.`,
            !hasB,
          );
        } else if (state === 'disconnected') {
          const hasB = hasBFrames();
          showOverlay(
            hasB
              ? 'Stream uses B-frames (unsupported in browser WebRTC). Disable B-frames on camera or view recordings.'
              : 'WebRTC connection interrupted.',
            !hasB,
          );
        }
      };

      const offer = await activePC.createOffer();
      if (closed || pc !== activePC || (controller && controller.signal.aborted)) return;
      await activePC.setLocalDescription(offer);
      await waitForIceGathering(activePC, 1500, controller ? controller.signal : null);
      if (closed || pc !== activePC || (controller && controller.signal.aborted)) return;

      const localSDP = activePC.localDescription ? activePC.localDescription.sdp : offer.sdp;
      const ans = await ctx.apiFetch(
        `/api/v1/cameras/${encodeURIComponent(camera.id)}/live/offer`,
        {
          method: 'POST',
          body: { sdp: localSDP },
          signal: controller ? controller.signal : undefined,
        },
      );
      if (closed || pc !== activePC || (controller && controller.signal.aborted)) return;

      await activePC.setRemoteDescription({ type: 'answer', sdp: ans.sdp });
    } catch (err) {
      if (closed || (controller && controller.signal.aborted)) {
        return;
      }
      if (err && err.name === 'AbortError') {
        if (activePC && pc === activePC) {
          closePeer();
        }
        return;
      }
      closePeer();
      const hasB = hasBFrames();
      showOverlay(formatLiveError(err, hasB), !hasB);
    } finally {
      if (attemptController === controller) {
        attemptController = null;
      }
    }
  }

  start();

  return {
    setMuted(muted) {
      videoEl.muted = !!muted;
    },
    restart() {
      if (!closed) {
        start();
      }
    },
    close() {
      closed = true;
      closePeer();
    },
  };
}

export async function mountLiveGrid(container, ctx) {
  const { el, clearEl } = ctx;
  let disposed = false;
  let sessions = [];
  let enlargedId = null;
  let cameras = [];
  let loadSeq = 0;
  const tileStatusEls = new Map();

  function closeAllSessions() {
    for (const s of sessions) {
      s.close();
    }
    sessions = [];
  }

  function updateTileStatus(camId, st) {
    const refs = tileStatusEls.get(camId);
    if (!refs) return;
    const connected = !!(st && st.connected);
    refs.connBadge.className = `badge ${connected ? 'ok' : 'danger'}`;
    refs.connBadge.textContent = connected ? 'Connected' : 'Offline';

    const parts = [];
    if (st && st.codec) parts.push(st.codec.toUpperCase());
    if (st && st.width && st.height) parts.push(`${st.width}x${st.height}`);
    if (st && st.bitrate_bps) parts.push(ctx.formatBitrate(st.bitrate_bps));
    if (st && st.recording_state) parts.push(`Rec: ${st.recording_state}`);
    if (st && st.motion_state) parts.push(`Motion: ${st.motion_state}`);
    refs.meta.textContent = parts.join(' | ') || 'Waiting for stream stats...';

    if (st && st.has_b_frames) {
      refs.bframeBadge.className = 'badge warn';
      refs.bframeBadge.textContent = 'B-frames';
      refs.bframeBadge.style.display = '';
    } else {
      refs.bframeBadge.className = 'badge';
      refs.bframeBadge.textContent = '';
      refs.bframeBadge.style.display = 'none';
    }
  }

  function render() {
    if (disposed) return;
    closeAllSessions();
    tileStatusEls.clear();
    clearEl(container);

    const active = cameras.filter((c) => !c.removed && c.enabled);
    const headerActions = [];
    if (enlargedId) {
      headerActions.push(el('button', {
        type: 'button',
        text: 'Back to grid',
        onclick: () => {
          enlargedId = null;
          render();
        },
      }));
    }
    headerActions.push(el('button', {
      type: 'button',
      text: 'Refresh',
      onclick: () => load(),
    }));

    container.appendChild(el('div', { className: 'page-header' },
      el('h1', { text: enlargedId ? 'Live View — Single Camera' : 'Live View' }),
      el('div', { className: 'action-row' }, ...headerActions),
    ));

    if (active.length === 0) {
      container.appendChild(el('div', { className: 'card' },
        el('p', { text: 'No enabled cameras configured yet.' }),
        el('button', {
          type: 'button',
          className: 'primary',
          text: 'Manage Cameras',
          onclick: () => ctx.navigate('/cameras'),
        }),
      ));
      return;
    }

    const list = enlargedId ? active.filter((c) => c.id === enlargedId) : active;
    if (enlargedId && list.length === 0) {
      enlargedId = null;
      render();
      return;
    }

    const grid = el('div', { className: enlargedId ? 'live-grid single' : 'live-grid' });
    for (const cam of list) {
      const liveStatus = ctx.getCameraStatus(cam.id) || cam.status;
      const camWithStatus = { ...cam, status: liveStatus };

      const connBadge = el('span', { className: 'badge' });
      const bframeBadge = el('span', { className: 'badge warn' });
      const meta = el('span', { className: 'mono' });

      const videoEl = el('video', {});
      const overlayEl = el('div', { className: 'video-overlay' });
      const stage = el('div', { className: 'video-stage' }, videoEl, overlayEl);

      const tileActions = [];
      if (!enlargedId && active.length > 1) {
        tileActions.push(el('button', {
          type: 'button',
          className: 'small',
          text: 'Enlarge',
          onclick: () => {
            enlargedId = cam.id;
            render();
          },
        }));
      }
      tileActions.push(el('button', {
        type: 'button',
        className: 'small',
        text: 'Recordings',
        onclick: () => ctx.navigate(`/cameras/${encodeURIComponent(cam.id)}`),
      }));

      const tile = el('div', { className: 'live-tile' },
        el('div', { className: 'live-tile-header' },
          el('div', { className: 'live-tile-title' },
            el('span', { text: cam.name || cam.id }),
            connBadge,
            bframeBadge,
          ),
          el('div', { className: 'live-tile-actions' }, ...tileActions),
        ),
        stage,
        el('div', { className: 'live-tile-footer' }, meta),
      );

      tileStatusEls.set(cam.id, { connBadge, bframeBadge, meta });
      updateTileStatus(cam.id, liveStatus);
      grid.appendChild(tile);

      const session = createLiveSession(ctx, camWithStatus, videoEl, overlayEl, { muted: true });
      sessions.push(session);
    }

    container.appendChild(grid);
  }

  async function load() {
    const myLoadSeq = ++loadSeq;
    closeAllSessions();
    tileStatusEls.clear();
    clearEl(container);
    container.appendChild(el('div', { className: 'muted', text: 'Loading live cameras...' }));
    try {
      const fetched = await ctx.apiFetch('/api/v1/cameras');
      if (disposed || myLoadSeq !== loadSeq) return;
      cameras = fetched;
      render();
    } catch (err) {
      if (disposed || myLoadSeq !== loadSeq) return;
      clearEl(container);
      container.appendChild(el('div', { className: 'alert error', text: err.message }));
    }
  }

  const unsub = ctx.subscribeStatus((ev) => {
    if (disposed) return;
    if (ev.type === 'camera_status' && ev.camera_id) {
      updateTileStatus(ev.camera_id, ev.status);
    } else if ((ev.type === 'status' || ev.type === 'system_status') && ev.cameras) {
      for (const id of tileStatusEls.keys()) {
        updateTileStatus(id, ev.cameras[id] || null);
      }
    }
  });

  const cleanup = () => {
    disposed = true;
    unsub();
    closeAllSessions();
  };
  if (typeof ctx.onDispose === 'function') {
    ctx.onDispose(cleanup);
  }

  await load();

  return cleanup;
}
